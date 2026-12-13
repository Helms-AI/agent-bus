// Package updater implements fail-closed Ed25519 + SHA-256 GitHub Releases
// auto-update verification, ETag-cached checks, preflight gating, atomic binary
// swaps (with Windows rename semantics), graceful drain, and automatic rollback.
package updater

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// DefaultReleasePublicKeyPEM embeds the canonical release verification public key (SPKI PEM).
// Operators/CI sign checksums.txt externally with the matching offline private signing key.
const DefaultReleasePublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAt9sgr3jR63X+eQRyjKBRCo+WuJ00eKG3Ty1Tj1ZoE40=
-----END PUBLIC KEY-----
`

// ParseDefaultReleasePublicKey decodes DefaultReleasePublicKeyPEM cleanly.
func ParseDefaultReleasePublicKey() (ed25519.PublicKey, error) {
	return crypto.ParseEd25519PublicKey(DefaultReleasePublicKeyPEM)
}

func resolveVerifyKeys(overrides []ed25519.PublicKey) ([]ed25519.PublicKey, error) {
	if len(overrides) > 0 {
		return overrides, nil
	}
	pub, err := ParseDefaultReleasePublicKey()
	if err != nil {
		return nil, buserr.Wrap("update_signature", "invalid embedded release public key", err)
	}
	return []ed25519.PublicKey{pub}, nil
}

// VerifyDetachedEd25519 verifies sigData (raw 64B, base64, or hex) over msg against any key in pubs.
func VerifyDetachedEd25519(msg, sigData []byte, pubs []ed25519.PublicKey) error {
	if len(pubs) == 0 {
		return buserr.New("update_signature", "no trusted release verification public keys available")
	}
	var rawSig []byte
	trimmed := strings.TrimSpace(string(sigData))
	switch {
	case len(sigData) == ed25519.SignatureSize:
		rawSig = sigData
	case len(trimmed) == ed25519.SignatureSize*2:
		if b, err := hex.DecodeString(trimmed); err == nil && len(b) == ed25519.SignatureSize {
			rawSig = b
		}
	default:
		if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(b) == ed25519.SignatureSize {
			rawSig = b
		}
	}
	if len(rawSig) != ed25519.SignatureSize {
		return buserr.New("update_signature", "malformed or empty Ed25519 signature")
	}
	for _, k := range pubs {
		if len(k) == ed25519.PublicKeySize && ed25519.Verify(k, msg, rawSig) {
			return nil
		}
	}
	return buserr.New("update_signature", "Ed25519 release signature verification failed")
}
