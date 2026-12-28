package invitation

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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

	res, err := PushInvite(context.Background(), PushOptions{
		RelayURL:       srv.URL,
		Endpoint:       "tls://example-hq.tail.internal:4422",
		Namespace:      "example-hq",
		Room:           "lobby",
		TLSFingerprint: "sha256:654edbd0af76030c8f63393a6cee0c10c26ec5e6a02865fd41f320fb0e138742",
		Inviter: SignedInviteActor{
			Principal:   PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
			DisplayName: "example-operator",
		},
		Recipient: PrincipalRef{Issuer: "https://github.com", Subject: "424242", DisplayHandle: "example-operator"},
		ScopeMetadata: map[string]string{
			"login":      "operator",
			"agent":      "operator-mac",
			"pickup_url": "https://example-hq.tail.internal:4443/pickup",
		},
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("PushInvite: %v", err)
	}
	if !res.Delivered || res.Channel != "relay" {
		t.Fatalf("unexpected delivery result: %+v", res)
	}
	if received.RoutingKey != res.RoutingKey || !VerifyEnvelope(received.Envelope) {
		t.Fatalf("relay did not receive valid signed envelope: %+v", received)
	}
	if !strings.HasPrefix(res.DeepLink, "workshop://invite?payload=") {
		t.Fatalf("expected workshop:// deep link, got %q", res.DeepLink)
	}
}
