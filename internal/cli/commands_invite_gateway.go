package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/invitation"
)

type localGatewayCredentialIssuer struct{}

func (localGatewayCredentialIssuer) IssueOperatorCredential(_ context.Context, req invitation.CredentialGrantRequest) (invitation.CredentialGrantResult, error) {
	safeSub := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, req.Principal.Subject)
	if safeSub == "" {
		safeSub = "operator"
	}
	return invitation.CredentialGrantResult{
		ConnectionID:    "conn-" + safeSub,
		OperatorAddress: "op-" + safeSub,
		CredentialRef:   fmt.Sprintf("keychain://agent-bus/%s/%s", req.Namespace, safeSub),
	}, nil
}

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

	svc := invitation.NewTargetService(invitation.TargetServiceConfig{
		BrokerEndpoint:   broker,
		NATSWebSocketURL: flags.Str("nats-ws-url"),
		AllowAnonymousWS: true,
		TLSFingerprint:   flags.Str("tls-fingerprint"),
		SupportedIssuers: []string{"ade", "https://github.com", "https://gitlab.com", "https://bitbucket.org"},
		Verifier:         invitation.NewJWKSAttestationVerifier(fetcher, 5*time.Minute, nil),
		Claims:           invitation.NewMemoryClaimStore(),
		Issuer:           localGatewayCredentialIssuer{},
		DirectPolicy:     invitation.NewAllowlistDirectConnectPolicy(allowed...),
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
