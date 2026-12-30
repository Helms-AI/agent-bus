package invitation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/spi"
)

type stubCredentialIssuer struct{}

func (stubCredentialIssuer) IssueOperatorCredential(_ context.Context, req CredentialGrantRequest) (CredentialGrantResult, error) {
	return CredentialGrantResult{
		ConnectionID:    "conn-" + req.Principal.Subject,
		OperatorAddress: "op-" + req.Principal.Subject,
		CredentialRef:   "keychain://agent-bus/" + req.Namespace + "/" + req.Principal.Subject,
	}, nil
}

func TestJWKSAttestationVerifierValidAndFailurePaths(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	verifier := NewJWKSAttestationVerifier(StaticJWKSFetcher{
		Document: JWKSDocument{Keys: []Ed25519JWK{Ed25519PublicKeyToJWK("kid-1", pub)}},
	}, time.Minute, func() time.Time { return now })

	broker := "tls://bus.example.test:4222"
	validJWT, err := SignAttestationJWT(priv, "kid-1", AttestationClaims{
		Issuer:          "HTTPS://GITHUB.COM/",
		Subject:         "4242",
		DisplayHandle:   "@ryanhelms",
		Audience:        broker,
		DevicePublicKey: "ed25519:mac-pub-1",
		Nonce:           "nonce-1",
		IssuedAt:        now.Unix(),
		ExpiresAt:       now.Add(60 * time.Second).Unix(),
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	claims, err := verifier.Verify(context.Background(), validJWT, broker)
	if err != nil {
		t.Fatalf("expected valid JWT, got error: %v", err)
	}
	if claims.Issuer != "https://github.com" || claims.Subject != "4242" {
		t.Fatalf("unexpected normalized claims: %+v", claims)
	}

	// Wrong audience must fail closed.
	if _, err := verifier.Verify(context.Background(), validJWT, "tls://evil.example:4222"); err == nil {
		t.Fatal("expected audience mismatch error")
	}

	// Expired token must fail closed.
	expiredJWT, _ := SignAttestationJWT(priv, "kid-1", AttestationClaims{
		Issuer:          "https://github.com",
		Subject:         "4242",
		Audience:        broker,
		DevicePublicKey: "ed25519:mac-pub-1",
		Nonce:           "nonce-2",
		IssuedAt:        now.Add(-5 * time.Minute).Unix(),
		ExpiresAt:       now.Add(-2 * time.Minute).Unix(),
	})
	if _, err := verifier.Verify(context.Background(), expiredJWT, broker); err == nil {
		t.Fatal("expected expired error")
	}

	// Unknown kid must fail closed.
	unknownKidJWT, _ := SignAttestationJWT(priv, "kid-unknown", AttestationClaims{
		Issuer:          "https://github.com",
		Subject:         "4242",
		Audience:        broker,
		DevicePublicKey: "ed25519:mac-pub-1",
		Nonce:           "nonce-3",
		IssuedAt:        now.Unix(),
		ExpiresAt:       now.Add(60 * time.Second).Unix(),
	})
	if _, err := verifier.Verify(context.Background(), unknownKidJWT, broker); err == nil {
		t.Fatal("expected unknown kid error")
	}

	// Tampered signature must fail closed.
	tampered := validJWT[:len(validJWT)-4] + "AAAA"
	if _, err := verifier.Verify(context.Background(), tampered, broker); err == nil {
		t.Fatal("expected signature verification failure")
	}
}

func TestTargetSPIProviderAndHTTPEndpointsEndToEnd(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	broker := "tls://bus.example.test:4222"
	ghUser := PrincipalRef{Issuer: "https://github.com", Subject: "777001", DisplayHandle: "@ryanhelms"}
	otherUser := PrincipalRef{Issuer: "https://gitlab.com", Subject: "999", DisplayHandle: "@other"}

	svc := NewTargetService(TargetServiceConfig{
		BrokerEndpoint:   broker,
		TLSFingerprint:   "sha256:broker-pin",
		SupportedIssuers: []string{"ade", "https://github.com", "https://gitlab.com"},
		Verifier: NewJWKSAttestationVerifier(StaticJWKSFetcher{
			Document: JWKSDocument{Keys: []Ed25519JWK{Ed25519PublicKeyToJWK("kid-1", pub)}},
		}, time.Minute, func() time.Time { return now }),
		Claims:       NewMemoryClaimStore(),
		Issuer:       stubCredentialIssuer{},
		DirectPolicy: NewAllowlistDirectConnectPolicy(ghUser),
		NowFn:        func() time.Time { return now },
	})

	// 1. SPI Provider: prepare-claim
	provider := NewTargetSPIProvider(svc, "agent-bus-target")
	prepParams, _ := json.Marshal(PrepareClaimParams{
		TargetContract: AgentMessagingTargetContract,
		Endpoint:       broker,
		Namespace:      "helms-team",
		Room:           "design-review",
		Recipient:      ghUser,
		TTLSeconds:     3600,
	})
	prepResp := provider.HandleEnvelope(context.Background(), spi.WireRequestEnvelope{
		SPI:      spi.SPIVersion,
		ID:       "req-1",
		Contract: InviteTargetContract,
		Op:       "prepare-claim",
		Params:   prepParams,
	})
	if !prepResp.OK {
		t.Fatalf("prepare-claim failed: %+v", prepResp.Error)
	}
	var claim TargetClaimDescriptor
	if err := json.Unmarshal(prepResp.Result, &claim); err != nil {
		t.Fatalf("unmarshal claim: %v", err)
	}
	if claim.ClaimID == "" || claim.Namespace != "helms-team" || claim.Room != "design-review" {
		t.Fatalf("unexpected claim: %+v", claim)
	}

	// 2. HTTP Discovery endpoint
	ts := httptest.NewServer(NewTargetHTTPHandler(svc))
	defer ts.Close()

	discResp, err := http.Get(ts.URL + "/.well-known/agent-bus.json")
	if err != nil || discResp.StatusCode != http.StatusOK {
		t.Fatalf("discovery failed: err=%v status=%v", err, discResp)
	}
	var disc BrokerDiscoveryDocument
	_ = json.NewDecoder(discResp.Body).Decode(&disc)
	discResp.Body.Close()
	if disc.Endpoint != broker || disc.RedeemPath != "/v1/invite/redeem" {
		t.Fatalf("unexpected discovery doc: %+v", disc)
	}

	// 3. Wrong recipient trying to redeem claim via HTTP -> 403 Forbidden
	altJWT, _ := SignAttestationJWT(priv, "kid-1", AttestationClaims{
		Issuer:          otherUser.Issuer,
		Subject:         otherUser.Subject,
		Audience:        broker,
		DevicePublicKey: "ed25519:other-pub",
		Nonce:           "n-other",
		IssuedAt:        now.Unix(),
		ExpiresAt:       now.Add(60 * time.Second).Unix(),
	})
	wrongBody, _ := json.Marshal(RedeemClaimParams{
		Claim:        claim,
		Attestation:  WireAttestation{Token: altJWT, Principal: otherUser, Audience: broker, DevicePublicKey: "ed25519:other-pub"},
		ProjectScope: "proj-1",
	})
	wrongResp, err := http.Post(ts.URL+"/v1/invite/redeem", "application/json", bytes.NewReader(wrongBody))
	if err != nil {
		t.Fatalf("post wrong redeem: %v", err)
	}
	wrongResp.Body.Close()
	if wrongResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong recipient, got %d", wrongResp.StatusCode)
	}

	// 4. Correct recipient redeems claim via HTTP -> 200 OK
	ghJWT, _ := SignAttestationJWT(priv, "kid-1", AttestationClaims{
		Issuer:          ghUser.Issuer,
		Subject:         ghUser.Subject,
		DisplayHandle:   ghUser.DisplayHandle,
		Audience:        broker,
		DevicePublicKey: "ed25519:mac-pub-1",
		Nonce:           "n-gh",
		IssuedAt:        now.Unix(),
		ExpiresAt:       now.Add(60 * time.Second).Unix(),
	})
	otherRoom := claim
	otherRoom.Room = "different"
	if _, failure := svc.RedeemClaim(t.Context(), RedeemClaimParams{
		Claim: otherRoom, Attestation: WireAttestation{Token: ghJWT}, ProjectScope: "proj-helms-ade",
	}); failure == nil || failure.Code != "DENIED" {
		t.Fatal("a mismatched room must leave the reviewed invitation unspent")
	}
	redeemBody, _ := json.Marshal(RedeemClaimParams{
		Claim:        claim,
		Attestation:  WireAttestation{Token: ghJWT, Principal: ghUser, Audience: broker, DevicePublicKey: "ed25519:mac-pub-1"},
		ProjectScope: "proj-helms-ade",
	})
	redeemResp, err := http.Post(ts.URL+"/v1/invite/redeem", "application/json", bytes.NewReader(redeemBody))
	if err != nil || redeemResp.StatusCode != http.StatusOK {
		t.Fatalf("redeem failed: err=%v status=%v", err, redeemResp)
	}
	var conn BoundInvitationConnection
	_ = json.NewDecoder(redeemResp.Body).Decode(&conn)
	redeemResp.Body.Close()
	if conn.OperatorAddress != "op-777001" || conn.CredentialRef != "keychain://agent-bus/helms-team/777001" {
		t.Fatalf("unexpected redeemed connection: %+v", conn)
	}

	// 5. Replaying the same one-use claim -> 409 Conflict
	replayResp, err := http.Post(ts.URL+"/v1/invite/redeem", "application/json", bytes.NewReader(redeemBody))
	if err != nil {
		t.Fatalf("post replay: %v", err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for replayed claim, got %d", replayResp.StatusCode)
	}

	// 6. Flow A: Direct Connect via HTTP (authorized GitHub user -> 200 OK; unauthorized user -> 403 Forbidden)
	directBody, _ := json.Marshal(DirectConnectParams{
		TargetContract: AgentMessagingTargetContract,
		Endpoint:       broker,
		Namespace:      "helms-team",
		Room:           "lobby",
		Attestation:    WireAttestation{Token: ghJWT, Principal: ghUser, Audience: broker, DevicePublicKey: "ed25519:mac-pub-1"},
		ProjectScope:   "proj-helms-ade",
	})
	directResp, err := http.Post(ts.URL+"/v1/invite/direct-connect", "application/json", bytes.NewReader(directBody))
	if err != nil || directResp.StatusCode != http.StatusOK {
		t.Fatalf("direct-connect failed: err=%v status=%v", err, directResp)
	}
	directResp.Body.Close()

	deniedDirectBody, _ := json.Marshal(DirectConnectParams{
		TargetContract: AgentMessagingTargetContract,
		Endpoint:       broker,
		Namespace:      "helms-team",
		Attestation:    WireAttestation{Token: altJWT, Principal: otherUser, Audience: broker, DevicePublicKey: "ed25519:other-pub"},
		ProjectScope:   "proj-1",
	})
	deniedDirectResp, err := http.Post(ts.URL+"/v1/invite/direct-connect", "application/json", bytes.NewReader(deniedDirectBody))
	if err != nil {
		t.Fatalf("post denied direct: %v", err)
	}
	deniedDirectResp.Body.Close()
	if deniedDirectResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized direct-connect, got %d", deniedDirectResp.StatusCode)
	}
}

func TestTargetServiceValidationExpiryAndSPIHandlers(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	broker := "tls://bus.example.test:4222"
	ghUser := PrincipalRef{Issuer: "https://github.com", Subject: "555", DisplayHandle: "@ryan"}

	// Cover NewJWKSAttestationVerifier defaults and malformed JWS / excessive TTL rejection.
	verifier := NewJWKSAttestationVerifier(StaticJWKSFetcher{
		Document: JWKSDocument{Keys: []Ed25519JWK{Ed25519PublicKeyToJWK("kid-1", pub)}},
	}, 0, nil)
	if _, err := verifier.Verify(context.Background(), "not-a-jwt", broker); err == nil {
		t.Fatal("expected malformed JWS error")
	}
	longTTL, _ := SignAttestationJWT(priv, "kid-1", AttestationClaims{
		Issuer:          ghUser.Issuer,
		Subject:         ghUser.Subject,
		Audience:        broker,
		DevicePublicKey: "ed25519:pk",
		Nonce:           "n-long",
		IssuedAt:        time.Now().Unix(),
		ExpiresAt:       time.Now().Add(2 * time.Hour).Unix(),
	})
	if _, err := verifier.Verify(context.Background(), longTTL, broker); err == nil {
		t.Fatal("expected excessive TTL error")
	}

	// Cover expired claim -> 410 Gone, unknown claim -> 404 Not Found, and SPI redeem/direct handlers.
	clock := now
	svc := NewTargetService(TargetServiceConfig{
		BrokerEndpoint: broker,
		Verifier: NewJWKSAttestationVerifier(StaticJWKSFetcher{
			Document: JWKSDocument{Keys: []Ed25519JWK{Ed25519PublicKeyToJWK("kid-1", pub)}},
		}, time.Minute, func() time.Time { return clock }),
		Claims:       NewMemoryClaimStore(),
		Issuer:       stubCredentialIssuer{},
		DirectPolicy: NewAllowlistDirectConnectPolicy(ghUser),
		NowFn:        func() time.Time { return clock },
	})

	if _, wErr := svc.PrepareClaim(context.Background(), PrepareClaimParams{Namespace: "ns"}); wErr == nil {
		t.Fatal("expected invalid params when recipient is empty")
	}
	if _, wErr := svc.PrepareClaim(context.Background(), PrepareClaimParams{Recipient: ghUser, TargetContract: "unknown@1", Namespace: "ns"}); wErr == nil {
		t.Fatal("expected invalid params for unsupported targetContract")
	}

	claim, wErr := svc.PrepareClaim(context.Background(), PrepareClaimParams{
		Recipient:  ghUser,
		Namespace:  "ns",
		TTLSeconds: 60,
	})
	if wErr != nil {
		t.Fatalf("prepare claim: %+v", wErr)
	}

	// Advance clock past claim expiry -> EXPIRED (410).
	clock = now.Add(2 * time.Minute)
	newJWT, _ := SignAttestationJWT(priv, "kid-1", AttestationClaims{
		Issuer:          ghUser.Issuer,
		Subject:         ghUser.Subject,
		Audience:        broker,
		DevicePublicKey: "ed25519:pk",
		Nonce:           "n-fresh",
		IssuedAt:        clock.Unix(),
		ExpiresAt:       clock.Add(60 * time.Second).Unix(),
	})
	provider := NewTargetSPIProvider(svc, "")
	redeemParams, _ := json.Marshal(RedeemClaimParams{
		Claim:        claim,
		Attestation:  WireAttestation{Token: newJWT, Principal: ghUser},
		ProjectScope: "proj-1",
	})
	expiredResp := provider.HandleEnvelope(context.Background(), spi.WireRequestEnvelope{
		SPI: spi.SPIVersion, ID: "r-exp", Contract: InviteTargetContract, Op: "redeem-claim", Params: redeemParams,
	})
	if expiredResp.OK || expiredResp.Error == nil || expiredResp.Error.Code != "EXPIRED" {
		t.Fatalf("expected EXPIRED error, got %+v", expiredResp)
	}

	// Direct connect via SPI provider succeeds.
	directParams, _ := json.Marshal(DirectConnectParams{
		Namespace:    "ns",
		Room:         "room-1",
		Attestation:  WireAttestation{Token: newJWT, Principal: ghUser},
		ProjectScope: "proj-1",
	})
	directResp := provider.HandleEnvelope(context.Background(), spi.WireRequestEnvelope{
		SPI: spi.SPIVersion, ID: "r-dir", Contract: InviteTargetContract, Op: "direct-connect", Params: directParams,
	})
	if !directResp.OK {
		t.Fatalf("expected SPI direct-connect OK, got %+v", directResp.Error)
	}

	// Verify HTTP status mappings for all WireErrorCodes.
	cases := map[spi.WireErrorCode]int{
		spi.ErrInvalidParams:              http.StatusBadRequest,
		spi.WireErrorCode("UNAUTHORIZED"): http.StatusUnauthorized,
		spi.WireErrorCode("DENIED"):       http.StatusForbidden,
		spi.WireErrorCode("NOT_FOUND"):    http.StatusNotFound,
		spi.WireErrorCode("CONFLICT"):     http.StatusConflict,
		spi.WireErrorCode("EXPIRED"):      http.StatusGone,
		spi.ErrUnavailable:                http.StatusServiceUnavailable,
		spi.ErrInternal:                   http.StatusInternalServerError,
	}
	for code, want := range cases {
		if got := httpStatusForWireError(code); got != want {
			t.Fatalf("httpStatusForWireError(%q) = %d, want %d", code, got, want)
		}
	}

	// Verify anonymous NATS grants are strictly read-only (zero publish permissions).
	anon := AnonymousInviteGrants("abcd1234")
	if !anon.Enabled || !anon.ReadOnly || len(anon.AllowPublish) != 0 {
		t.Fatalf("expected strict read-only anonymous grants with zero publish, got %+v", anon)
	}
	if len(anon.AllowSubscribe) != 1 || anon.AllowSubscribe[0] != "ade.invite.abcd1234" {
		t.Fatalf("expected subscribe strictly to ade.invite.abcd1234, got %+v", anon.AllowSubscribe)
	}
}

func TestWorkshopPrepareRequiresInviter(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	broker := "tls://second.test:4222"
	who := PrincipalRef{Issuer: "ade", Subject: "owner"}
	svc := NewTargetService(TargetServiceConfig{BrokerEndpoint: broker, Claims: NewMemoryClaimStore(), DirectPolicy: NewAllowlistDirectConnectPolicy(who), Verifier: NewJWKSAttestationVerifier(StaticJWKSFetcher{Document: JWKSDocument{Keys: []Ed25519JWK{Ed25519PublicKeyToJWK("test", pub)}}}, time.Minute, time.Now)})
	h := NewTargetHTTPHandler(svc)
	for _, tc := range []struct {
		subject, endpoint string
		status            int
	}{{"", broker, 401}, {"stranger", broker, 403}, {"owner", "tls://wrong.test:4222", 400}, {"owner", broker, 200}} {
		data, _ := json.Marshal(PrepareClaimParams{Endpoint: tc.endpoint, Namespace: "ops", Room: "one", Recipient: PrincipalRef{Issuer: "ade", Subject: "two"}})
		req := httptest.NewRequest(http.MethodPost, "/v1/invite/prepare", bytes.NewReader(data))
		if tc.subject != "" {
			tok, err := SignAttestationJWT(priv, "test", AttestationClaims{Issuer: "ade", Subject: tc.subject, Audience: broker, DevicePublicKey: "device", Nonce: "n", IssuedAt: time.Now().Unix(), ExpiresAt: time.Now().Unix() + 60})
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s: got %d want %d", tc.subject, w.Code, tc.status)
		}
	}
}

func TestWorkshopBoundsUnredeemedOffers(t *testing.T) {
	store := NewMemoryClaimStore()
	ctx := t.Context()
	for i := range 4096 {
		if err := store.Put(ctx, StoredClaim{Descriptor: TargetClaimDescriptor{ClaimID: strconv.Itoa(i)}, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Put(ctx, StoredClaim{Descriptor: TargetClaimDescriptor{ClaimID: "overflow"}}); err == nil {
		t.Fatal("accepted an unbounded claim")
	}
}
