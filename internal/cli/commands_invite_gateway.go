package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"

	"strings"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/invitation"
)

func cmdInviteGateway(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	listen := flags.Str("listen")
	if listen == "" {
		listen = "127.0.0.1:4443"
	}
	broker := flags.Str("broker")
	if broker == "" {
		broker = "tls://127.0.0.1:4222"
	}
	jwksFile := flags.Str("jwks-file")
	jwksURL := flags.Str("jwks-url")
	var fetcher invitation.JWKSFetcher
	if jwksFile != "" {
		raw, err := os.ReadFile(invitePath(rt.CWD, jwksFile))
		if err != nil {
			return buserr.New("io_error", fmt.Sprintf("unable to read jwks-file: %v", err))
		}
		var doc invitation.JWKSDocument
		if err := json.Unmarshal(raw, &doc); err != nil {
			return buserr.New("usage", fmt.Sprintf("invalid JWKS JSON: %v", err))
		}
		fetcher = invitation.StaticJWKSFetcher{Document: doc}
		jwksURL = fmt.Sprintf("local:%x", sha256.Sum256(raw))
	} else {
		if jwksURL == "" {
			jwksURL = invitation.DefaultAttestorJWKSURL
		}
		fetcher = invitation.HTTPJWKSFetcher{URL: jwksURL}
	}

	var allowed []invitation.PrincipalRef
	for _, spec := range flags.Strs("allow-principal") {
		parts := strings.SplitN(spec, "|", 2)
		if len(parts) == 2 {
			allowed = append(allowed, invitation.PrincipalRef{Issuer: parts[0], Subject: parts[1]})
		}
	}

	issuer, err := workshopIssuer(broker, rt.Env["AGENT_BUS_WORKSHOP_CA_PEM"], rt.Env["AGENT_BUS_WORKSHOP_GRANTS"])
	if err != nil {
		return buserr.New("bad_config", "configure scoped Workshop grants on the broker")
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return buserr.New("bad_config", "bind the gateway to loopback behind HTTPS")
	}

	// Bind only the sender, room and recipient grant involved in this claim.
	// Unrelated grants and routine credential rotation do not invalidate it.
	direct := invitation.NewAllowlistDirectConnectPolicy(allowed...)
	scope := func(ctx context.Context, offer invitation.StoredClaim) string {
		target := offer.Descriptor
		grant, ok := issuer.grants[grantScope{offer.Recipient.CanonicalKey(), target.Namespace, target.Room}]
		if !ok || !direct.AuthorizeDirectConnect(ctx, offer.Inviter, target.Namespace, target.Room) {
			return ""
		}
		policy, _ := json.Marshal([4]string{jwksURL, issuer.ca, flags.Str("tls-fingerprint"), grant.Login})
		return fmt.Sprintf("%x", sha256.Sum256(policy))
	}
	claims, err := invitation.OpenGatewayClaims(rt.Env, broker, scope)
	if err != nil {
		return buserr.New("bad_config", "could not open the private invitation store for this broker")
	}
	defer claims.Close()
	svc := invitation.NewTargetService(invitation.TargetServiceConfig{
		BrokerEndpoint:   broker,
		NATSWebSocketURL: flags.Str("nats-ws-url"),
		AllowAnonymousWS: true,
		TLSFingerprint:   flags.Str("tls-fingerprint"),
		SupportedIssuers: []string{"ade", "https://github.com", "https://gitlab.com", "https://bitbucket.org"},
		Verifier:         invitation.NewJWKSAttestationVerifier(fetcher, 5*time.Minute, nil),
		Claims:           claims,
		Issuer:           issuer,
		DirectPolicy:     direct,
	})

	server := &http.Server{
		Addr:              listen,
		Handler:           invitation.NewTargetHTTPHandler(svc),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	fmt.Fprintf(rt.Stdout, "agent-bus invite gateway listening on http://%s for broker %s\n", listen, broker)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return buserr.New("network", err.Error())
	}
	return nil
}
