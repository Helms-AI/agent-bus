package invitation

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultAttestorJWKSURL is the default hosted Helms ADE Ed25519 JWKS endpoint.
const DefaultAttestorJWKSURL = "https://helms-ade-attestor.killacoda.workers.dev/.well-known/jwks.json"

// AttestationClaims represents the verified payload of a short-lived, audience-scoped
// IdentityAttestation JWT minted by an `ade/identity-attestor@1` provider.
type AttestationClaims struct {
	Issuer          string `json:"iss"`
	Subject         string `json:"sub"`
	DisplayHandle   string `json:"handle,omitempty"`
	Audience        string `json:"aud"`
	DevicePublicKey string `json:"device_pubkey"`
	Nonce           string `json:"nonce"`
	IssuedAt        int64  `json:"iat"`
	ExpiresAt       int64  `json:"exp"`
}

// Ed25519JWK models an RFC 8037 OKP Ed25519 public key inside a JWKS document.
type Ed25519JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	Use string `json:"use,omitempty"`
	Alg string `json:"alg,omitempty"`
	X   string `json:"x"`
}

// JWKSDocument is a JSON Web Key Set containing Ed25519 verification keys.
type JWKSDocument struct {
	Keys []Ed25519JWK `json:"keys"`
}

// JWKSFetcher loads a JWKSDocument from a local file, memory fixture, or remote HTTPS endpoint.
type JWKSFetcher interface {
	FetchJWKS(ctx context.Context) (JWKSDocument, error)
}

// StaticJWKSFetcher serves an immutable in-memory JWKSDocument (zero network I/O).
type StaticJWKSFetcher struct {
	Document JWKSDocument
}

func (f StaticJWKSFetcher) FetchJWKS(_ context.Context) (JWKSDocument, error) {
	return f.Document, nil
}

// HTTPJWKSFetcher loads a JWKSDocument from an HTTPS/HTTP JWKS endpoint with bounded size and timeout.
type HTTPJWKSFetcher struct {
	URL    string
	Client *http.Client
}

func (f HTTPJWKSFetcher) FetchJWKS(ctx context.Context) (JWKSDocument, error) {
	target := strings.TrimSpace(f.URL)
	if target == "" {
		target = DefaultAttestorJWKSURL
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return JWKSDocument{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return JWKSDocument{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return JWKSDocument{}, fmt.Errorf("JWKS endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return JWKSDocument{}, err
	}
	var doc JWKSDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return JWKSDocument{}, fmt.Errorf("invalid JWKS JSON: %w", err)
	}
	return doc, nil
}

// AttestationVerifier verifies short-lived audience-scoped identity attestation JWTs.
type AttestationVerifier interface {
	Verify(ctx context.Context, token, expectedAudience string) (AttestationClaims, error)
}

// JWKSAttestationVerifier verifies EdDSA (Ed25519) compact JWS attestations using cached JWKS keys.
// Fails closed on unsupported algorithms, unknown kids, expired tokens, excessive TTLs, or audience mismatches.
type JWKSAttestationVerifier struct {
	fetcher     JWKSFetcher
	cacheTTL    time.Duration
	maxTokenTTL time.Duration
	clockSkew   time.Duration
	nowFn       func() time.Time

	mu        sync.RWMutex
	keys      map[string]ed25519.PublicKey
	fetchedAt time.Time
}

// NewJWKSAttestationVerifier constructs a strict fail-closed EdDSA JWKS verifier.
func NewJWKSAttestationVerifier(fetcher JWKSFetcher, cacheTTL time.Duration, nowFn func() time.Time) *JWKSAttestationVerifier {
	if cacheTTL <= 0 {
		cacheTTL = 5 * time.Minute
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &JWKSAttestationVerifier{
		fetcher:     fetcher,
		cacheTTL:    cacheTTL,
		maxTokenTTL: 5 * time.Minute,
		clockSkew:   30 * time.Second,
		nowFn:       nowFn,
		keys:        make(map[string]ed25519.PublicKey),
	}
}

type jwsHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid"`
}

// Verify checks the EdDSA signature, kid, expiry, max TTL, and audience of a compact JWS token.
func (v *JWKSAttestationVerifier) Verify(ctx context.Context, token, expectedAudience string) (AttestationClaims, error) {
	if v == nil || v.fetcher == nil {
		return AttestationClaims{}, errors.New("attestation verifier is not configured")
	}
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return AttestationClaims{}, errors.New("malformed compact JWS attestation")
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return AttestationClaims{}, fmt.Errorf("invalid JWS header encoding: %w", err)
	}
	var hdr jwsHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return AttestationClaims{}, fmt.Errorf("invalid JWS header JSON: %w", err)
	}
	if hdr.Alg != "EdDSA" || strings.TrimSpace(hdr.Kid) == "" {
		return AttestationClaims{}, errors.New("unsupported JWS algorithm or missing kid")
	}

	pubKey, err := v.lookupKey(ctx, hdr.Kid)
	if err != nil {
		return AttestationClaims{}, err
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return AttestationClaims{}, errors.New("invalid EdDSA signature encoding")
	}
	signingInput := parts[0] + "." + parts[1]
	if !ed25519.Verify(pubKey, []byte(signingInput), sigBytes) {
		return AttestationClaims{}, errors.New("attestation signature verification failed")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return AttestationClaims{}, fmt.Errorf("invalid JWS payload encoding: %w", err)
	}
	var claims AttestationClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return AttestationClaims{}, fmt.Errorf("invalid attestation claims JSON: %w", err)
	}

	claims.Issuer = NormalizeIssuer(claims.Issuer)
	claims.Subject = strings.TrimSpace(claims.Subject)
	claims.Audience = strings.TrimSpace(claims.Audience)
	claims.DevicePublicKey = strings.TrimSpace(claims.DevicePublicKey)
	claims.Nonce = strings.TrimSpace(claims.Nonce)

	if claims.Issuer == "" || claims.Subject == "" || claims.DevicePublicKey == "" || claims.Nonce == "" {
		return AttestationClaims{}, errors.New("attestation missing required identity, device_pubkey, or nonce claims")
	}
	if expectedAudience != "" && claims.Audience != expectedAudience {
		return AttestationClaims{}, fmt.Errorf("attestation audience %q does not match expected broker %q", claims.Audience, expectedAudience)
	}

	now := v.nowFn().Unix()
	skew := int64(v.clockSkew.Seconds())
	if claims.ExpiresAt <= 0 || now >= claims.ExpiresAt+skew {
		return AttestationClaims{}, errors.New("attestation has expired")
	}
	if claims.IssuedAt > now+skew {
		return AttestationClaims{}, errors.New("attestation issued in the future")
	}
	if claims.IssuedAt > 0 && time.Duration(claims.ExpiresAt-claims.IssuedAt)*time.Second > v.maxTokenTTL {
		return AttestationClaims{}, errors.New("attestation lifetime exceeds maximum allowed TTL")
	}

	return claims, nil
}

func (v *JWKSAttestationVerifier) lookupKey(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	v.mu.RLock()
	if time.Since(v.fetchedAt) < v.cacheTTL {
		if key, ok := v.keys[kid]; ok {
			v.mu.RUnlock()
			return key, nil
		}
	}
	v.mu.RUnlock()

	doc, err := v.fetcher.FetchJWKS(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch JWKS: %w", err)
	}
	parsed := make(map[string]ed25519.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" || strings.TrimSpace(k.Kid) == "" {
			continue
		}
		raw, decErr := base64.RawURLEncoding.DecodeString(k.X)
		if decErr != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		parsed[k.Kid] = ed25519.PublicKey(raw)
	}

	v.mu.Lock()
	v.keys = parsed
	v.fetchedAt = v.nowFn()
	v.mu.Unlock()

	key, ok := parsed[kid]
	if !ok {
		return nil, fmt.Errorf("unknown JWKS key id %q", kid)
	}
	return key, nil
}

// SignAttestationJWT signs AttestationClaims as an EdDSA compact JWS for tests and local tooling.
func SignAttestationJWT(privateKey ed25519.PrivateKey, keyID string, claims AttestationClaims) (string, error) {
	if len(privateKey) != ed25519.PrivateKeySize || strings.TrimSpace(keyID) == "" {
		return "", errors.New("invalid Ed25519 private key or keyID")
	}
	headerJSON, err := json.Marshal(jwsHeader{Alg: "EdDSA", Typ: "JWT", Kid: keyID})
	if err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	hEnc := base64.RawURLEncoding.EncodeToString(headerJSON)
	pEnc := base64.RawURLEncoding.EncodeToString(payloadJSON)
	signingInput := hEnc + "." + pEnc
	sig := ed25519.Sign(privateKey, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Ed25519PublicKeyToJWK converts an Ed25519 public key into an RFC 8037 JWK entry.
func Ed25519PublicKeyToJWK(kid string, pub ed25519.PublicKey) Ed25519JWK {
	return Ed25519JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Kid: kid,
		Use: "sig",
		Alg: "EdDSA",
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}
