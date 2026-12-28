package invitation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	// SignedInviteVersion matches Workshop SPIKernel SignedInviteEnvelope.currentVersion.
	SignedInviteVersion = "1.0"
	// DefaultInviteRelayURL is the default HTTPS relay subscribed to by Workshop clients.
	DefaultInviteRelayURL = "https://helms-ade-invite-relay.killacoda.workers.dev"
	// DefaultInviteTTL is the default lifetime for pushed signed invitations.
	DefaultInviteTTL = 24 * time.Hour
)

// SignedInviteActor mirrors SPIKernel InvitationActor.
type SignedInviteActor struct {
	Principal    PrincipalRef `json:"principal"`
	DisplayName  string       `json:"displayName"`
	Organization string       `json:"organization,omitempty"`
}

// SignedInviteEnvelope mirrors SPIKernel SignedInviteEnvelope wire format.
type SignedInviteEnvelope struct {
	Version       string                `json:"version"`
	InviteID      string                `json:"inviteId"`
	CorrelationID string                `json:"correlationId"`
	CreatedAt     string                `json:"createdAt"`
	ExpiresAt     string                `json:"expiresAt"`
	Inviter       SignedInviteActor     `json:"inviter"`
	Recipient     PrincipalRef          `json:"recipient"`
	Target        TargetClaimDescriptor `json:"target"`
	Signature     string                `json:"signature"`
	SignerKeyID   string                `json:"signerKeyId,omitempty"`
}

// PushOptions configures PushInvite for cross-OS relay invitation publishing.
type PushOptions struct {
	RelayURL       string
	Endpoint       string
	Namespace      string
	Room           string
	TLSFingerprint string
	ClaimID        string
	ScopeMetadata  map[string]string
	Inviter        SignedInviteActor
	Recipient      PrincipalRef
	TTL            time.Duration
	DryRun         bool
	PrivateKey     ed25519.PrivateKey
	HTTPClient     *http.Client
	Now            func() time.Time
}

// PushResult is the typed output returned by PushInvite, CLI `invite push`, and MCP `invite_push`.
type PushResult struct {
	Envelope          SignedInviteEnvelope `json:"envelope"`
	RoutingKey        string               `json:"routing_key"`
	DeepLink          string               `json:"deep_link"`
	PreflightVerified bool                 `json:"preflight_verified"`
	DryRun            bool                 `json:"dry_run,omitempty"`
	Delivered         bool                 `json:"delivered"`
	QueuedOffline     bool                 `json:"queued_offline"`
	Channel           string               `json:"channel"`
	RelayURL          string               `json:"relay_url"`
}

type relayPublishRequest struct {
	RoutingKey string               `json:"routingKey"`
	Recipient  PrincipalRef         `json:"recipient"`
	Envelope   SignedInviteEnvelope `json:"envelope"`
}

type relayPublishResponse struct {
	InviteID      string `json:"inviteId"`
	Delivered     bool   `json:"delivered"`
	Channel       string `json:"channel"`
	QueuedOffline bool   `json:"queuedOffline"`
	Error         string `json:"error,omitempty"`
	Message       string `json:"message,omitempty"`
}

// RoutingKey computes the deterministic SHA-256 hex shard key matching SPIKernel.
func RoutingKey(p PrincipalRef) string {
	sum := sha256.Sum256([]byte(p.CanonicalKey()))
	return hex.EncodeToString(sum[:])
}

// CanonicalSigningPayload returns the exact 15-line UTF-8 payload covered by Signature.
func CanonicalSigningPayload(e SignedInviteEnvelope) string {
	parts := []string{
		e.Version,
		e.InviteID,
		e.CorrelationID,
		e.CreatedAt,
		e.ExpiresAt,
		NormalizeIssuer(e.Inviter.Principal.Issuer),
		strings.TrimSpace(e.Inviter.Principal.Subject),
		NormalizeIssuer(e.Recipient.Issuer),
		strings.TrimSpace(e.Recipient.Subject),
		e.Target.TargetContract,
		e.Target.Endpoint,
		e.Target.TLSFingerprint,
		e.Target.Namespace,
		e.Target.Room,
		e.Target.ClaimID,
	}
	return strings.Join(parts, "\n")
}

// SignEnvelope signs e using Ed25519 and sets SignerKeyID ("ed25519:<base64url(pub)>") and Signature.
func SignEnvelope(priv ed25519.PrivateKey, e SignedInviteEnvelope) SignedInviteEnvelope {
	pub, _ := priv.Public().(ed25519.PublicKey)
	e.Inviter.Principal.Issuer = NormalizeIssuer(e.Inviter.Principal.Issuer)
	e.Recipient.Issuer = NormalizeIssuer(e.Recipient.Issuer)
	e.SignerKeyID = "ed25519:" + base64.RawURLEncoding.EncodeToString(pub)
	sig := ed25519.Sign(priv, []byte(CanonicalSigningPayload(e)))
	e.Signature = base64.RawURLEncoding.EncodeToString(sig)
	return e
}

// VerifyEnvelope checks the Ed25519 signature embedded in e.
func VerifyEnvelope(e SignedInviteEnvelope) bool {
	if !strings.HasPrefix(e.SignerKeyID, "ed25519:") || strings.TrimSpace(e.Signature) == "" {
		return false
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(e.SignerKeyID, "ed25519:"))
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return false
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(e.Signature)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pubBytes), []byte(CanonicalSigningPayload(e)), sigBytes)
}

// EncodeDeepLink encodes e as a portable `workshop://invite?payload=<base64url>` URI.
func EncodeDeepLink(e SignedInviteEnvelope) (string, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return "", buserr.New("internal", fmt.Sprintf("marshal invite envelope: %v", err))
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	return "workshop://invite?payload=" + encoded, nil
}

// DecodeDeepLink parses a `workshop://invite?payload=...` or `helms-ade://invite?payload=...` URI.
func DecodeDeepLink(rawURL string) (SignedInviteEnvelope, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return SignedInviteEnvelope{}, buserr.New("usage", "invalid invite deep link URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "workshop" && scheme != "helms-ade") || strings.ToLower(u.Host) != "invite" {
		return SignedInviteEnvelope{}, buserr.New("usage", "expected workshop://invite?payload=...")
	}
	payload := u.Query().Get("payload")
	if payload == "" {
		return SignedInviteEnvelope{}, buserr.New("usage", "missing payload in invite deep link")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return SignedInviteEnvelope{}, buserr.New("usage", "malformed base64url invite payload")
	}
	var env SignedInviteEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return SignedInviteEnvelope{}, buserr.New("usage", "unable to decode signed invite envelope")
	}
	return env, nil
}

// ReadPublicCA reads and validates a public CA PEM file (rejecting private keys) and returns PEM + sha256 hex.
func ReadPublicCA(path string) (string, string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return "", "", buserr.New("usage", "ca-file must be a regular PEM certificate file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", buserr.New("io_error", fmt.Sprintf("read ca-file: %v", err))
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", "", buserr.New("usage", "ca-file must contain a public X.509 CERTIFICATE block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !cert.IsCA {
		return "", "", buserr.New("usage", "ca-file is not a valid CA certificate")
	}
	cleanPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	sum := sha256.Sum256(cleanPEM)
	return string(cleanPEM), hex.EncodeToString(sum[:]), nil
}

// ResolvePrincipalSpec parses "github:<id>:<handle>", "github:<handle>", or "<issuer>|<subject>|<handle>".
func ResolvePrincipalSpec(ctx context.Context, client *http.Client, spec string) (PrincipalRef, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return PrincipalRef{}, buserr.New("usage", "principal specification is required (e.g. github:ryanhelms)")
	}
	if strings.Contains(trimmed, "|") {
		parts := strings.Split(trimmed, "|")
		if len(parts) < 2 || len(parts) > 3 {
			return PrincipalRef{}, buserr.New("usage", "expected issuer|subject[|handle]")
		}
		p := PrincipalRef{Issuer: NormalizeIssuer(parts[0]), Subject: strings.TrimSpace(parts[1])}
		if len(parts) == 3 {
			p.DisplayHandle = strings.TrimSpace(parts[2])
		}
		if !p.Valid() {
			return PrincipalRef{}, buserr.New("usage", "invalid issuer or subject")
		}
		return p, nil
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "github:") {
		rest := trimmed[len("github:"):]
		parts := strings.Split(rest, ":")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			if _, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
				return PrincipalRef{
					Issuer:        "https://github.com",
					Subject:       parts[0],
					DisplayHandle: parts[1],
				}, nil
			}
		}
		if len(parts) == 1 && parts[0] != "" {
			if _, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
				return PrincipalRef{Issuer: "https://github.com", Subject: parts[0]}, nil
			}
			return lookupGitHubUser(ctx, client, parts[0])
		}
	}
	return PrincipalRef{}, buserr.New("usage", "use github:<handle>, github:<numeric-id>:<handle>, or <issuer>|<subject>[|<handle>]")
}

func lookupGitHubUser(ctx context.Context, client *http.Client, handle string) (PrincipalRef, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	endpointURL, err := url.JoinPath("https://api.github.com", "users", url.PathEscape(handle))
	if err != nil {
		return PrincipalRef{}, buserr.New("usage", "invalid GitHub handle")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return PrincipalRef{}, buserr.New("usage", "invalid GitHub handle")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "agent-bus")
	resp, err := client.Do(req)
	if err != nil {
		return PrincipalRef{}, buserr.New("network", fmt.Sprintf("lookup GitHub user %q: %v", handle, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PrincipalRef{}, buserr.New("not_found", fmt.Sprintf("GitHub user %q not found (HTTP %d)", handle, resp.StatusCode))
	}
	var payload struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil || payload.ID <= 0 {
		return PrincipalRef{}, buserr.New("network", "invalid GitHub user response")
	}
	return PrincipalRef{
		Issuer:        "https://github.com",
		Subject:       strconv.FormatInt(payload.ID, 10),
		DisplayHandle: payload.Login,
	}, nil
}

// PushInvite signs a canonical SignedInviteEnvelope and publishes it to the HTTPS invite relay.
func PushInvite(ctx context.Context, opts PushOptions) (PushResult, error) {
	if _, err := Create(CreateOptions{Server: opts.Endpoint, Namespace: opts.Namespace, Room: opts.Room}); err != nil {
		return PushResult{}, err
	}
	if !opts.Recipient.Valid() {
		return PushResult{}, buserr.New("usage", "valid recipient principal (issuer + subject) is required")
	}
	if !opts.Inviter.Principal.Valid() {
		return PushResult{}, buserr.New("usage", "valid inviter principal (issuer + subject) is required")
	}
	relayURL := strings.TrimRight(strings.TrimSpace(opts.RelayURL), "/")
	if relayURL == "" {
		relayURL = DefaultInviteRelayURL
	}
	parsedRelay, err := url.Parse(relayURL)
	if err != nil || (parsedRelay.Scheme != "https" && parsedRelay.Scheme != "http") || parsedRelay.Host == "" {
		return PushResult{}, buserr.New("usage", "invalid invite relay URL")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Truncate(time.Second)
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultInviteTTL
	}
	priv := opts.PrivateKey
	if len(priv) == 0 {
		_, genPriv, genErr := ed25519.GenerateKey(rand.Reader)
		if genErr != nil {
			return PushResult{}, buserr.New("internal", fmt.Sprintf("generate signing key: %v", genErr))
		}
		priv = genPriv
	}
	inviteID := relayRandomHex(16)
	corrID := relayRandomHex(16)
	claimID := strings.TrimSpace(opts.ClaimID)
	if claimID == "" {
		claimID = "claim-" + relayRandomHex(12)
	}
	displayName := strings.TrimSpace(opts.Inviter.DisplayName)
	if displayName == "" {
		displayName = opts.Inviter.Principal.DisplayHandle
		if displayName == "" {
			displayName = opts.Inviter.Principal.Subject
		}
	}
	env := SignedInviteEnvelope{
		Version:       SignedInviteVersion,
		InviteID:      inviteID,
		CorrelationID: corrID,
		CreatedAt:     now.Format(time.RFC3339),
		ExpiresAt:     now.Add(ttl).Format(time.RFC3339),
		Inviter: SignedInviteActor{
			Principal:    opts.Inviter.Principal,
			DisplayName:  displayName,
			Organization: opts.Inviter.Organization,
		},
		Recipient: opts.Recipient,
		Target: TargetClaimDescriptor{
			TargetContract: AgentMessagingTargetContract,
			Endpoint:       opts.Endpoint,
			TLSFingerprint: strings.TrimSpace(opts.TLSFingerprint),
			Namespace:      opts.Namespace,
			Room:           opts.Room,
			ClaimID:        claimID,
			ScopeMetadata:  opts.ScopeMetadata,
			ExpiresAt:      now.Add(ttl).Format(time.RFC3339),
		},
	}
	// Guard against accidentally leaking credentials into user-supplied invite metadata.
	for k, v := range opts.ScopeMetadata {
		if k == "ca_pem" || k == "ca_sha256" {
			continue
		}
		if len(secrets.Scan(v)) != 0 {
			return PushResult{}, buserr.New("secret_detected", fmt.Sprintf("invitation scope_metadata[%q] contains sensitive data", k))
		}
	}
	if len(secrets.Scan(displayName)) != 0 || len(secrets.Scan(opts.Inviter.Organization)) != 0 {
		return PushResult{}, buserr.New("secret_detected", "invitation actor metadata contains sensitive data")
	}

	signed := SignEnvelope(priv, env)

	deepLink, err := EncodeDeepLink(signed)
	if err != nil {
		return PushResult{}, err
	}
	if err := VerifyPushCandidate(signed, deepLink); err != nil {
		return PushResult{}, err
	}
	routingKey := RoutingKey(signed.Recipient)
	if opts.DryRun {
		return PushResult{
			Envelope:          signed,
			RoutingKey:        routingKey,
			DeepLink:          deepLink,
			PreflightVerified: true,
			DryRun:            true,
			Delivered:         false,
			Channel:           "dry-run",
			RelayURL:          relayURL,
		}, nil
	}
	body, err := json.Marshal(relayPublishRequest{
		RoutingKey: routingKey,
		Recipient:  signed.Recipient,
		Envelope:   signed,
	})
	if err != nil {
		return PushResult{}, buserr.New("internal", fmt.Sprintf("marshal relay publish request: %v", err))
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, relayURL+"/v1/hooks/publish", bytes.NewReader(body))
	if err != nil {
		return PushResult{}, buserr.New("network", fmt.Sprintf("build relay request: %v", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-bus")

	resp, err := client.Do(req)
	if err != nil {
		return PushResult{}, buserr.New("network", fmt.Sprintf("publish invite to relay: %v", err))
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return PushResult{}, buserr.New("network", fmt.Sprintf("read relay response: %v", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PushResult{}, buserr.New("network", fmt.Sprintf("relay returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes))))
	}
	var pubResp relayPublishResponse
	_ = json.Unmarshal(respBytes, &pubResp)
	channel := pubResp.Channel
	if channel == "" {
		channel = "relay"
	}
	delivered := pubResp.Delivered
	if !delivered && !pubResp.QueuedOffline {
		delivered = true
	}
	return PushResult{
		Envelope:          signed,
		RoutingKey:        routingKey,
		DeepLink:          deepLink,
		PreflightVerified: true,
		Delivered:         delivered,
		QueuedOffline:     pubResp.QueuedOffline,
		Channel:           channel,
		RelayURL:          relayURL,
	}, nil
}

// VerifyPushCandidate runs mandatory non-consuming pre-flight checks on a signed
// invitation before it is published to any relay: signature + deep-link round-trip,
// public CA + fingerprint integrity, pickup URL shape, and synthetic profile parity
// against checkedProfile/validForProbe (without spending any one-time claim).
func VerifyPushCandidate(signed SignedInviteEnvelope, deepLink string) error {
	if !VerifyEnvelope(signed) {
		return buserr.New("internal", "pre-flight failed: signed invite envelope failed Ed25519 verification")
	}
	decoded, err := DecodeDeepLink(deepLink)
	if err != nil || !VerifyEnvelope(decoded) || decoded.InviteID != signed.InviteID {
		return buserr.New("internal", "pre-flight failed: deep link round-trip verification failed")
	}
	meta := signed.Target.ScopeMetadata
	if caPEM := meta["ca_pem"]; caPEM != "" {
		block, _ := pem.Decode([]byte(caPEM))
		if block == nil || block.Type != "CERTIFICATE" {
			return buserr.New("usage", "pre-flight failed: scope_metadata.ca_pem is not a public CERTIFICATE block")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA {
			return buserr.New("usage", "pre-flight failed: scope_metadata.ca_pem is not a valid CA certificate")
		}
		cleanPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		sum := sha256.Sum256(cleanPEM)
		hexSum := hex.EncodeToString(sum[:])
		if want := meta["ca_sha256"]; want != "" && want != hexSum {
			return buserr.New("usage", "pre-flight failed: scope_metadata.ca_sha256 does not match ca_pem")
		}
		if signed.Target.TLSFingerprint != "" && signed.Target.TLSFingerprint != "sha256:"+hexSum {
			return buserr.New("usage", "pre-flight failed: tlsFingerprint does not match ca_pem")
		}
	}
	if pickupRaw := meta["pickup_url"]; pickupRaw != "" {
		pu, err := url.Parse(pickupRaw)
		if err != nil || pu.Scheme != "https" || pu.Host == "" || pu.Path != "/pickup" || pu.RawQuery != "" {
			return buserr.New("usage", "pre-flight failed: pickup_url must be https://<host>:<port>/pickup")
		}
		login := meta["login"]
		if !personalLogin(login) {
			return buserr.New("usage", "pre-flight failed: pickup_url requires a valid guest login in scope_metadata.login")
		}
		if meta["ca_pem"] == "" {
			return buserr.New("usage", "pre-flight failed: pickup_url requires public ca_pem in scope_metadata")
		}
		caName := "hq-" + signed.Target.Namespace + "-ca.pem"
		if !CAName.MatchString(caName) {
			return buserr.New("usage", "pre-flight failed: derived CA filename is invalid for invitation profile")
		}
		conn := Connection{
			Type:        "nats",
			Servers:     []string{signed.Target.Endpoint},
			Namespace:   signed.Target.Namespace,
			User:        login,
			PasswordEnv: "AGENT_BUS_INVITE_PASSWORD",
			InboxPrefix: "_INBOX." + login,
			Provision:   false,
			TLS:         natsutil.TLSClientConfig{CAFile: caName},
		}
		synthetic := Profile{
			Isolated:     true,
			ProjectScope: "global",
			Agent:        login,
			Routes:       []string{"nats"},
			Adapters:     map[string]Connection{"nats": conn},
			Directory:    conn,
			Mailbox:      conn,
		}
		synthetic.Identity.CollisionPolicy = "name"
		synthetic.Protocol.Registry = conn
		if !synthetic.validForProbe(CheckOptions{
			Profile:     "hq-" + signed.Target.Namespace,
			TrustServer: signed.Target.Endpoint,
			PasswordEnv: "AGENT_BUS_INVITE_PASSWORD",
		}) {
			return buserr.New("bad_config", "pre-flight failed: synthesized invitation profile failed validForProbe")
		}
	}
	return nil
}

func relayRandomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
