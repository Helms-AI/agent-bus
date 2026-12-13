package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"strings"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/nats-io/nkeys"
)

const (
	EnrollLabel    = "agent-bus enroll v1"
	GrantSignLabel = "agent-bus-enroll-grant-v2"
	GrantLifetimeS = 900
)

// X25519KeyPair holds a 32-byte public key and PKCS#8 PEM private key.
type X25519KeyPair struct {
	PublicKey  []byte
	PrivatePEM string
}

// SealedGrant holds the hex-encoded AES-256-GCM encrypted enrollment bundle fields.
type SealedGrant struct {
	EPK   string `json:"epk"`
	Nonce string `json:"nonce"`
	CT    string `json:"ct"`
	Tag   string `json:"tag"`
}

// GenerateX25519KeyPair creates a new X25519 keypair.
func GenerateX25519KeyPair() (*X25519KeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	return &X25519KeyPair{
		PublicKey:  priv.PublicKey().Bytes(),
		PrivatePEM: string(pemBytes),
	}, nil
}

// GenerateSigningKeyPair generates an Ed25519 approver signing keypair.
func GenerateSigningKeyPair() (*Ed25519Keypair, error) {
	return GenerateEd25519Keypair()
}

// PublicFromPrivatePEM extracts raw 32-byte public key from an X25519 or Ed25519 PKCS#8 PEM.
func PublicFromPrivatePEM(privatePEM string) ([]byte, error) {
	block, _ := pem.Decode([]byte(privatePEM))
	if block == nil {
		return nil, buserr.New("bad_key", "Invalid private PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, buserr.New("bad_key", "Invalid PKCS#8 private key")
	}
	switch k := parsed.(type) {
	case *ecdh.PrivateKey:
		return k.PublicKey().Bytes(), nil
	case ed25519.PrivateKey:
		return k.Public().(ed25519.PublicKey), nil
	default:
		return nil, buserr.New("bad_key", "Unsupported private key type")
	}
}

func parseX25519PrivatePEM(privatePEM string) (*ecdh.PrivateKey, error) {
	block, _ := pem.Decode([]byte(privatePEM))
	if block == nil {
		return nil, buserr.New("bad_key", "Invalid X25519 private PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, buserr.New("bad_key", "Invalid X25519 PKCS#8 private key")
	}
	k, ok := parsed.(*ecdh.PrivateKey)
	if !ok || k.Curve() != ecdh.X25519() {
		return nil, buserr.New("bad_key", "Expected X25519 private key")
	}
	return k, nil
}

// DeriveEnrollKey computes HKDF-SHA256(shared, SHA256(header), "agent-bus enroll v1\0" || epk || recipientPub).
func DeriveEnrollKey(shared []byte, header string, epkRaw, recipientPubRaw []byte) ([]byte, error) {
	allZero := true
	for _, b := range shared {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero || len(epkRaw) != 32 || len(recipientPubRaw) != 32 {
		return nil, buserr.New("grant_undecryptable", "the key agreement failed")
	}
	salt := sha256.Sum256([]byte(header))
	info := make([]byte, len(EnrollLabel)+1+len(epkRaw)+len(recipientPubRaw))
	copy(info, EnrollLabel)
	info[len(EnrollLabel)] = 0
	copy(info[len(EnrollLabel)+1:], epkRaw)
	copy(info[len(EnrollLabel)+1+len(epkRaw):], recipientPubRaw)
	return hkdf.Key(sha256.New, shared, salt[:], string(info), 32)
}

// SealEnrollKey computes the AES-256-GCM key for a recipient public key and ephemeral pair.
func SealEnrollKey(recipientPubRaw []byte, header string, ephemeral *X25519KeyPair) ([]byte, error) {
	if len(recipientPubRaw) != 32 {
		return nil, buserr.New("bad_key", "a public key is 32 bytes")
	}
	ephPriv, err := parseX25519PrivatePEM(ephemeral.PrivatePEM)
	if err != nil {
		return nil, err
	}
	recPub, err := ecdh.X25519().NewPublicKey(recipientPubRaw)
	if err != nil {
		return nil, buserr.New("bad_key", "invalid X25519 recipient public key")
	}
	shared, err := ephPriv.ECDH(recPub)
	if err != nil {
		return nil, buserr.New("grant_undecryptable", "the key agreement failed")
	}
	return DeriveEnrollKey(shared, header, ephemeral.PublicKey, recipientPubRaw)
}

// SealEnroll encrypts plaintext with X25519 + HKDF-SHA256 + AES-256-GCM.
func SealEnroll(recipientPubRaw []byte, header string, plaintext []byte, ephemeral *X25519KeyPair, fixedNonce ...[]byte) (SealedGrant, error) {
	if ephemeral == nil {
		var err error
		ephemeral, err = GenerateX25519KeyPair()
		if err != nil {
			return SealedGrant{}, err
		}
	}
	key, err := SealEnrollKey(recipientPubRaw, header, ephemeral)
	if err != nil {
		return SealedGrant{}, err
	}
	nonce := make([]byte, 12)
	if len(fixedNonce) > 0 && len(fixedNonce[0]) == 12 {
		copy(nonce, fixedNonce[0])
	} else {
		if _, err := rand.Read(nonce); err != nil {
			return SealedGrant{}, err
		}
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return SealedGrant{}, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return SealedGrant{}, err
	}
	sealed := gcm.Seal(nil, nonce, plaintext, []byte(header))
	tagStart := len(sealed) - gcm.Overhead()
	return SealedGrant{
		EPK:   hex.EncodeToString(ephemeral.PublicKey),
		Nonce: hex.EncodeToString(nonce),
		CT:    hex.EncodeToString(sealed[:tagStart]),
		Tag:   hex.EncodeToString(sealed[tagStart:]),
	}, nil
}

// OpenEnroll decrypts a SealedGrant using the requester's X25519 PKCS#8 private PEM.
func OpenEnroll(privatePEM, header string, s SealedGrant) ([]byte, error) {
	fail := func() error {
		return buserr.New("grant_undecryptable", "the grant cannot be decrypted with this key (wrong key, or it was changed)")
	}
	if len(s.EPK) != 64 || len(s.Nonce) != 24 || len(s.Tag) != 32 || len(s.CT)%2 != 0 {
		return nil, fail()
	}
	epk, err := hex.DecodeString(s.EPK)
	if err != nil || len(epk) != 32 || s.EPK != strings.ToLower(s.EPK) {
		return nil, fail()
	}
	nonce, err := hex.DecodeString(s.Nonce)
	if err != nil || len(nonce) != 12 || s.Nonce != strings.ToLower(s.Nonce) {
		return nil, fail()
	}
	tag, err := hex.DecodeString(s.Tag)
	if err != nil || len(tag) != 16 || s.Tag != strings.ToLower(s.Tag) {
		return nil, fail()
	}
	ct, err := hex.DecodeString(s.CT)
	if err != nil || s.CT != strings.ToLower(s.CT) {
		return nil, fail()
	}
	priv, err := parseX25519PrivatePEM(privatePEM)
	if err != nil {
		return nil, fail()
	}
	ephPub, err := ecdh.X25519().NewPublicKey(epk)
	if err != nil {
		return nil, fail()
	}
	shared, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, fail()
	}
	key, err := DeriveEnrollKey(shared, header, epk, priv.PublicKey().Bytes())
	if err != nil {
		return nil, fail()
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, fail()
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, fail()
	}
	combined := make([]byte, len(ct)+len(tag))
	copy(combined, ct)
	copy(combined[len(ct):], tag)
	pt, err := gcm.Open(nil, nonce, combined, []byte(header))
	if err != nil {
		return nil, fail()
	}
	return pt, nil
}

func grantSignPayload(header string, s SealedGrant) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode([]string{GrantSignLabel, header, s.EPK, s.Nonce, s.CT, s.Tag}); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// SignGrant signs the sealed enrollment grant payload with the approver's Ed25519 private key (128 hex).
func SignGrant(privateKey any, header string, s SealedGrant) (string, error) {
	priv, err := ParseEd25519PrivateKey(privateKey)
	if err != nil {
		return "", err
	}
	payload, err := grantSignPayload(header, s)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(ed25519.Sign(priv, payload)), nil
}

// VerifyGrant verifies the 128-hex Ed25519 enrollment grant signature against a 64-hex public key.
func VerifyGrant(publicHex, header string, s SealedGrant, sigHex string) bool {
	if len(publicHex) != 64 || !hex64RE.MatchString(publicHex) || publicHex != strings.ToLower(publicHex) {
		return false
	}
	if len(sigHex) != 128 || !hex128RE.MatchString(sigHex) || sigHex != strings.ToLower(sigHex) {
		return false
	}
	pub, err := ParseEd25519PublicKey(publicHex)
	if err != nil {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	payload, err := grantSignPayload(header, s)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, payload, sig)
}

// NKeys Curve (xkv1) helpers compatible with @nats-io/nkeys CurveKP.

const xKeyVersionV1 = "xkv1"

// NewCurveKeyPair creates a fresh NKeys Curve keypair (`X...` public key).
func NewCurveKeyPair() (nkeys.KeyPair, error) {
	return nkeys.CreateCurveKeys()
}

// CurveKeyPairFromSeed reconstructs a Curve KeyPair from an NKey Curve seed string.
func CurveKeyPairFromSeed(seed string) (nkeys.KeyPair, error) {
	return nkeys.FromSeed([]byte(seed))
}

// CurveSeal seals plaintext to a recipient `X...` public key using NKeys Curve (`xkv1`).
func CurveSeal(kp nkeys.KeyPair, plaintext []byte, recipientPub string) ([]byte, error) {
	return kp.Seal(plaintext, recipientPub)
}

// CurveSealWithNonce seals plaintext deterministically with an explicit 24-byte nonce (`xkv1` format).
func CurveSealWithNonce(kp nkeys.KeyPair, plaintext []byte, recipientPub string, nonce [24]byte) ([]byte, error) {
	return kp.SealWithRand(plaintext, recipientPub, bytes.NewReader(nonce[:]))
}

// CurveOpen decrypts an `xkv1` sealed message from senderPub (`X...`).
func CurveOpen(kp nkeys.KeyPair, sealed []byte, senderPub string) ([]byte, error) {
	return kp.Open(sealed, senderPub)
}

// ValidateCurvePublicKey validates a `X...` NKeys Curve public key.
func ValidateCurvePublicKey(pub string) error {
	if !nkeys.IsValidPublicCurveKey(pub) {
		return buserr.New("bad_response_key", "Invalid NATS session response key")
	}
	return nil
}
