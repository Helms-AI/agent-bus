// Package crypto provides Ed25519 domain-separated signing/verification,
// X25519+HKDF-SHA256+AES-256-GCM enrollment sealing, 8-word fingerprints,
// and NKeys Curve (xkv1) sealing compatible with Node.js v1.4.0.
package crypto

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"regexp"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

var (
	hex64RE  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	hex128RE = regexp.MustCompile(`^[0-9a-fA-F]{128}$`)
)

// SHA256Hex computes SHA-256 lowercase hex digest.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256Base64 computes SHA-256 standard base64 digest.
func SHA256Base64(data []byte) string {
	sum := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Ed25519Keypair holds generated Ed25519 key material in all representations used by agent-bus.
type Ed25519Keypair struct {
	PublicKey       ed25519.PublicKey
	PrivateKey      ed25519.PrivateKey
	PublicPEM       string
	PrivatePEM      string
	PublicHex       string
	PublicDerBase64 string
	PrivateDerB64   string
}

// GenerateEd25519Keypair generates a fresh Ed25519 keypair.
func GenerateEd25519Keypair() (*Ed25519Keypair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return FormatEd25519Keypair(priv, pub)
}

// FormatEd25519Keypair exports an existing Ed25519 private/public keypair.
func FormatEd25519Keypair(priv ed25519.PrivateKey, pub ed25519.PublicKey) (*Ed25519Keypair, error) {
	spkiDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spkiDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER}))
	return &Ed25519Keypair{
		PublicKey:       pub,
		PrivateKey:      priv,
		PublicPEM:       pubPEM,
		PrivatePEM:      privPEM,
		PublicHex:       hex.EncodeToString(pub),
		PublicDerBase64: base64.StdEncoding.EncodeToString(spkiDER),
		PrivateDerB64:   base64.StdEncoding.EncodeToString(pkcs8DER),
	}, nil
}

// ParseEd25519PrivateKey parses ed25519.PrivateKey from Key, PKCS#8 PEM, PKCS#8 DER base64, or raw DER/PEM bytes.
func ParseEd25519PrivateKey(key any) (ed25519.PrivateKey, error) {
	switch k := key.(type) {
	case ed25519.PrivateKey:
		if len(k) != ed25519.PrivateKeySize {
			return nil, buserr.New("bad_key", "Expected an Ed25519 private key")
		}
		return k, nil
	case string:
		if strings.HasPrefix(k, "-----BEGIN ") {
			return parseEd25519PrivatePEM([]byte(k))
		}
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
		if err != nil {
			return nil, buserr.New("bad_key", "Unsupported Ed25519 private key format")
		}
		return parseEd25519PrivatePKCS8(der)
	case []byte:
		if len(k) >= 11 && string(k[:11]) == "-----BEGIN " {
			return parseEd25519PrivatePEM(k)
		}
		return parseEd25519PrivatePKCS8(k)
	default:
		return nil, buserr.New("bad_key", "Unsupported Ed25519 private key format")
	}
}

func parseEd25519PrivatePEM(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, buserr.New("bad_key", "Invalid PEM private key")
	}
	return parseEd25519PrivatePKCS8(block.Bytes)
}

func parseEd25519PrivatePKCS8(der []byte) (ed25519.PrivateKey, error) {
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, buserr.New("bad_key", "Expected an Ed25519 private key")
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, buserr.New("bad_key", "Expected an Ed25519 private key")
	}
	return priv, nil
}

// ParseEd25519PublicKey parses ed25519.PublicKey from PublicKey, SPKI PEM, 64-hex raw, SPKI DER base64, or raw 32-byte/DER/PEM bytes.
func ParseEd25519PublicKey(key any) (ed25519.PublicKey, error) {
	switch k := key.(type) {
	case ed25519.PublicKey:
		if len(k) != ed25519.PublicKeySize {
			return nil, buserr.New("bad_key", "Expected an Ed25519 public key")
		}
		return k, nil
	case string:
		if strings.HasPrefix(k, "-----BEGIN ") {
			return parseEd25519PublicPEM([]byte(k))
		}
		if hex64RE.MatchString(k) {
			raw, err := hex.DecodeString(k)
			if err != nil || len(raw) != ed25519.PublicKeySize {
				return nil, buserr.New("bad_key", "Expected an Ed25519 public key")
			}
			return ed25519.PublicKey(raw), nil
		}
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
		if err != nil {
			return nil, buserr.New("bad_key", "Unsupported Ed25519 public key format")
		}
		return parseEd25519PublicSPKI(der)
	case []byte:
		if len(k) == ed25519.PublicKeySize {
			return ed25519.PublicKey(k), nil
		}
		if len(k) >= 11 && string(k[:11]) == "-----BEGIN " {
			return parseEd25519PublicPEM(k)
		}
		return parseEd25519PublicSPKI(k)
	default:
		return nil, buserr.New("bad_key", "Unsupported Ed25519 public key format")
	}
}

func parseEd25519PublicPEM(data []byte) (ed25519.PublicKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, buserr.New("bad_key", "Invalid PEM public key")
	}
	return parseEd25519PublicSPKI(block.Bytes)
}

func parseEd25519PublicSPKI(der []byte) (ed25519.PublicKey, error) {
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, buserr.New("bad_key", "Expected an Ed25519 public key")
	}
	pub, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, buserr.New("bad_key", "Expected an Ed25519 public key")
	}
	return pub, nil
}

// PublicKeySPKIFingerprint returns the lowercase SHA-256 hex digest of SPKI DER bytes (matching lib/protocol-keys.mjs).
func PublicKeySPKIFingerprint(pub ed25519.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	return SHA256Hex(der), nil
}

// DomainPayloadBytes produces canonical domain-separated bytes matching lib/crypto.mjs:
//   - raw []byte payload: domainTag || 0x00 || payload
//   - any other payload:  canonicalBytes([domainTag, payload])
func DomainPayloadBytes(domainTag string, payload any, strict bool) ([]byte, error) {
	if domainTag == "" {
		return nil, buserr.New("bad_signature_domain", "Domain separation tag must be a non-empty string")
	}
	if b, ok := payload.([]byte); ok {
		out := make([]byte, len(domainTag)+1+len(b))
		copy(out, domainTag)
		out[len(domainTag)] = 0
		copy(out[len(domainTag)+1:], b)
		return out, nil
	}
	return canonical.Bytes([]any{domainTag, payload}, strict)
}

// SignDomain signs payload under domainTag using Ed25519 private key. Encoding is "base64" (default) or "hex".
func SignDomain(domainTag string, payload any, privateKey any, encoding string, strict bool) (string, error) {
	if encoding == "" {
		encoding = "base64"
	}
	if encoding != "base64" && encoding != "hex" {
		return "", buserr.New("bad_config", "Unsupported signature encoding")
	}
	priv, err := ParseEd25519PrivateKey(privateKey)
	if err != nil {
		return "", err
	}
	msg, err := DomainPayloadBytes(domainTag, payload, strict)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(priv, msg)
	if encoding == "hex" {
		return hex.EncodeToString(sig), nil
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyDomain verifies an Ed25519 domain-separated signature.
func VerifyDomain(domainTag string, payload any, sigStr string, publicKey any, encoding string, strictBase64 bool, strict bool) bool {
	if encoding == "" {
		encoding = "base64"
	}
	if domainTag == "" {
		return false
	}
	var sigBytes []byte
	switch encoding {
	case "base64":
		if strictBase64 && len(sigStr) != 88 {
			return false
		}
		b, err := base64.StdEncoding.DecodeString(sigStr)
		if err != nil {
			return false
		}
		if strictBase64 && base64.StdEncoding.EncodeToString(b) != sigStr {
			return false
		}
		sigBytes = b
	case "hex":
		if !hex128RE.MatchString(sigStr) {
			return false
		}
		b, err := hex.DecodeString(sigStr)
		if err != nil {
			return false
		}
		sigBytes = b
	default:
		return false
	}
	if len(sigBytes) != ed25519.SignatureSize {
		return false
	}
	pub, err := ParseEd25519PublicKey(publicKey)
	if err != nil {
		return false
	}
	msg, err := DomainPayloadBytes(domainTag, payload, strict)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, msg, sigBytes)
}

// SignTuple signs a canonical JSON array tuple (e.g. ["agent-bus-envelope-v1", ...]) in base64.
func SignTuple(tuple []any, privateKey any) (string, error) {
	priv, err := ParseEd25519PrivateKey(privateKey)
	if err != nil {
		return "", err
	}
	msg, err := canonical.Bytes(tuple, true)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)), nil
}

// VerifyTuple verifies a base64 Ed25519 signature over a canonical JSON array tuple.
func VerifyTuple(tuple []any, sigBase64 string, publicKey any) bool {
	if len(sigBase64) != 88 {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(sigBase64)
	if err != nil || len(sig) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(sig) != sigBase64 {
		return false
	}
	pub, err := ParseEd25519PublicKey(publicKey)
	if err != nil {
		return false
	}
	msg, err := canonical.Bytes(tuple, true)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, msg, sig)
}
