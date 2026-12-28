package invitation

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testCAPEM(t *testing.T) (string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	sum := sha256.Sum256(pemBytes)
	return string(pemBytes), hex.EncodeToString(sum[:])
}

func TestRoutingKeyMatchesSPIKernel(t *testing.T) {
	p := PrincipalRef{
		Issuer:        "https://github.com/",
		Subject:       "424242",
		DisplayHandle: "example-operator",
	}
	got := RoutingKey(p)
	if len(got) != 64 {
		t.Fatalf("expected 64-char hex routingKey, got %q", got)
	}
	// Deterministic for normalized issuer without trailing slash.
	p2 := PrincipalRef{Issuer: "https://github.com", Subject: "424242"}
	if RoutingKey(p2) != got {
		t.Fatalf("routingKey mismatch across issuer normalization: %q vs %q", got, RoutingKey(p2))
	}
}

func TestSignVerifyAndDeepLinkRoundTrip(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
	env := SignedInviteEnvelope{
		Version:       SignedInviteVersion,
		InviteID:      "inv-123",
		CorrelationID: "corr-456",
		CreatedAt:     now.Format(time.RFC3339),
		ExpiresAt:     now.Add(24 * time.Hour).Format(time.RFC3339),
		Inviter: SignedInviteActor{
			Principal:   PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
			DisplayName: "example-operator (example-hq)",
		},
		Recipient: PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
		Target: TargetClaimDescriptor{
			TargetContract: AgentMessagingTargetContract,
			Endpoint:       "tls://example-hq.tail.internal:4422",
			TLSFingerprint: "sha256:654edbd0af76030c8f63393a6cee0c10c26ec5e6a02865fd41f320fb0e138742",
			Namespace:      "example-hq",
			Room:           "lobby",
			ClaimID:        "claim-abc",
			ScopeMetadata: map[string]string{
				"login":      "operator",
				"agent":      "operator-mac",
				"pickup_url": "https://example-hq.tail.internal:4443/pickup",
			},
			ExpiresAt: now.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}

	signed := SignEnvelope(priv, env)
	if !strings.HasPrefix(signed.SignerKeyID, "ed25519:") {
		t.Fatalf("expected ed25519: signerKeyId, got %q", signed.SignerKeyID)
	}
	if !VerifyEnvelope(signed) {
		t.Fatal("expected signed envelope to verify")
	}

	// Tampering invalidates signature.
	tampered := signed
	tampered.Target.Room = "other"
	if VerifyEnvelope(tampered) {
		t.Fatal("expected tampered envelope to fail verification")
	}

	link, err := EncodeDeepLink(signed)
	if err != nil {
		t.Fatalf("EncodeDeepLink: %v", err)
	}
	if !strings.HasPrefix(link, "workshop://invite?payload=") {
		t.Fatalf("unexpected deep link prefix: %q", link)
	}
	decoded, err := DecodeDeepLink(link)
	if err != nil {
		t.Fatalf("DecodeDeepLink: %v", err)
	}
	if !VerifyEnvelope(decoded) || decoded.InviteID != signed.InviteID || decoded.Target.Namespace != "example-hq" {
		t.Fatalf("decoded envelope mismatch: %+v", decoded)
	}
}

func TestPushInvitePublishesSignedEnvelopeToRelay(t *testing.T) {
	var received struct {
		RoutingKey string               `json:"routingKey"`
		Recipient  PrincipalRef         `json:"recipient"`
		Envelope   SignedInviteEnvelope `json:"envelope"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/hooks/publish" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"inviteId":      received.Envelope.InviteID,
			"delivered":     true,
			"channel":       "relay",
			"queuedOffline": false,
		})
	}))
	defer srv.Close()

	caPEM, caSHA := testCAPEM(t)
	res, err := PushInvite(context.Background(), PushOptions{
		RelayURL:       srv.URL,
		Endpoint:       "tls://example-hq.tail.internal:4422",
		Namespace:      "example-hq",
		Room:           "lobby",
		TLSFingerprint: "sha256:" + caSHA,
		Inviter: SignedInviteActor{
			Principal:   PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
			DisplayName: "example-operator",
		},
		Recipient: PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
		ScopeMetadata: map[string]string{
			"login":      "operator",
			"agent":      "operator-mac",
			"pickup_url": "https://example-hq.tail.internal:4443/pickup",
			"ca_pem":     caPEM,
			"ca_sha256":  caSHA,
		},
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("PushInvite: %v", err)
	}
	if !res.PreflightVerified || !res.Delivered || res.Channel != "relay" {
		t.Fatalf("unexpected delivery result: %+v", res)
	}
	if received.RoutingKey != res.RoutingKey || !VerifyEnvelope(received.Envelope) {
		t.Fatalf("relay did not receive valid signed envelope: %+v", received)
	}
	if !strings.HasPrefix(res.DeepLink, "workshop://invite?payload=") {
		t.Fatalf("expected workshop:// deep link, got %q", res.DeepLink)
	}
}

func TestPushInviteDryRunAndPreflightRejection(t *testing.T) {
	caPEM, caSHA := testCAPEM(t)
	// Dry-run verifies without contacting any relay.
	dry, err := PushInvite(context.Background(), PushOptions{
		RelayURL:       "https://unreachable.invalid",
		Endpoint:       "tls://example-hq.tail.internal:4422",
		Namespace:      "example-hq",
		Room:           "lobby",
		TLSFingerprint: "sha256:" + caSHA,
		DryRun:         true,
		Inviter: SignedInviteActor{
			Principal:   PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
			DisplayName: "example-operator",
		},
		Recipient: PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
		ScopeMetadata: map[string]string{
			"login":      "operator",
			"pickup_url": "https://example-hq.tail.internal:4443/pickup",
			"ca_pem":     caPEM,
			"ca_sha256":  caSHA,
		},
	})
	if err != nil {
		t.Fatalf("DryRun PushInvite: %v", err)
	}
	if !dry.PreflightVerified || !dry.DryRun || dry.Delivered {
		t.Fatalf("unexpected dry-run result: %+v", dry)
	}

	// Missing ca_pem when pickup_url is set must fail pre-flight before publish.
	if _, err := PushInvite(context.Background(), PushOptions{
		RelayURL:  "https://unreachable.invalid",
		Endpoint:  "tls://example-hq.tail.internal:4422",
		Namespace: "example-hq",
		Room:      "lobby",
		DryRun:    true,
		Inviter: SignedInviteActor{
			Principal:   PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
			DisplayName: "example-operator",
		},
		Recipient: PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
		ScopeMetadata: map[string]string{
			"login":      "operator",
			"pickup_url": "https://example-hq.tail.internal:4443/pickup",
		},
	}); err == nil {
		t.Fatal("expected pre-flight failure when pickup_url lacks ca_pem")
	}
}
