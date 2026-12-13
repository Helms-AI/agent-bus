// Package protocol implements bundle schema validation and enforcement,
// Markdown/YAML/Confluence compilation, signed append-only protocol registries
// with anti-rewind anchors, and session-scoped protocol runtimes.
package protocol

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

const (
	ActivationSignDomain = "agent-bus-protocol-activation-v1"
	AbortSignDomain      = "agent-bus-protocol-abort-v1"
	ReceiptSignDomain    = "agent-bus-protocol-receipt-v1"
)

// InitKeysResult describes initialized protocol signing/verification keypaths.
type InitKeysResult struct {
	PublicKeyFile  string `json:"public_key_file"`
	SigningKeyFile string `json:"signing_key_file"`
	Fingerprint    string `json:"fingerprint"`
}

// Canonical serializes value into strict deterministic JSON without HTML escaping.
func Canonical(value any) (string, error) {
	return canonical.Encode(value, true)
}

// Hash computes SHA-256 hex digest over string/bytes or canonical JSON.
func Hash(data any) (string, error) {
	switch tv := data.(type) {
	case string:
		return crypto.SHA256Hex([]byte(tv)), nil
	case []byte:
		return crypto.SHA256Hex(tv), nil
	default:
		s, err := Canonical(tv)
		if err != nil {
			return "", err
		}
		return crypto.SHA256Hex([]byte(s)), nil
	}
}

// KeyPaths resolves public and signing key paths from config.
func KeyPaths(root string, protoCfg map[string]any) (pubFile, signFile string) {
	pubFile = filepath.Join(root, "protocol-keys", "public.pem")
	signFile = filepath.Join(root, "protocol-keys", "signing.pem")
	if protoCfg == nil {
		return
	}
	if s, ok := protoCfg["public_key_file"].(string); ok && s != "" {
		pubFile = s
	}
	if s, ok := protoCfg["signing_key_file"].(string); ok && s != "" {
		signFile = s
	}
	return
}

// PublicKeyFingerprint returns the SHA-256 hex digest of the SPKI DER public key.
func PublicKeyFingerprint(pub ed25519.PublicKey) (string, error) {
	return crypto.PublicKeySPKIFingerprint(pub)
}

// InitKeys creates Ed25519 protocol publisher keys idempotently on disk.
func InitKeys(root string, protoCfg map[string]any) (*InitKeysResult, error) {
	pubFile, signFile := KeyPaths(root, protoCfg)
	if _, err := os.Stat(pubFile); err == nil {
		pub, errPub := VerificationKey(root, protoCfg)
		if errPub != nil {
			return nil, errPub
		}
		fp, errFP := PublicKeyFingerprint(pub)
		if errFP != nil {
			return nil, errFP
		}
		return &InitKeysResult{
			PublicKeyFile:  pubFile,
			SigningKeyFile: signFile,
			Fingerprint:    fp,
		}, nil
	}

	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		return nil, errors.Wrap("protocol_invalid", "generate protocol keys", err)
	}
	if err := os.MkdirAll(filepath.Dir(pubFile), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(signFile), 0o700); err != nil {
		return nil, err
	}

	if err := os.WriteFile(pubFile, []byte(kp.PublicPEM), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(signFile, []byte(kp.PrivatePEM), 0o600); err != nil {
		return nil, err
	}
	pub, err := crypto.ParseEd25519PublicKey(kp.PublicHex)
	if err != nil {
		return nil, err
	}
	fp, err := PublicKeyFingerprint(pub)
	if err != nil {
		return nil, err
	}
	return &InitKeysResult{
		PublicKeyFile:  pubFile,
		SigningKeyFile: signFile,
		Fingerprint:    fp,
	}, nil
}

// VerificationKey loads the configured Ed25519 verification public key (if present).
func VerificationKey(root string, protoCfg map[string]any) (ed25519.PublicKey, error) {
	pubFile, _ := KeyPaths(root, protoCfg)
	data, err := os.ReadFile(pubFile)
	if err != nil {
		return nil, err
	}
	pub, err := crypto.ParseEd25519PublicKey(string(data))
	if err != nil {
		return nil, errors.Wrap("protocol_invalid", fmt.Sprintf("invalid public key %s", pubFile), err)
	}
	return pub, nil
}

// SigningKey loads the configured Ed25519 private signing key.
func SigningKey(root string, protoCfg map[string]any) (ed25519.PrivateKey, error) {
	_, signFile := KeyPaths(root, protoCfg)
	data, err := os.ReadFile(signFile)
	if err != nil {
		return nil, err
	}
	priv, err := crypto.ParseEd25519PrivateKey(string(data))
	if err != nil {
		return nil, errors.Wrap("protocol_invalid", fmt.Sprintf("invalid signing key %s", signFile), err)
	}
	return priv, nil
}

// ParseSPKIBase64 decodes base64 SPKI DER into an Ed25519 public key.
func ParseSPKIBase64(b64 string) (ed25519.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return crypto.ParseEd25519PublicKey(string(block))
}
