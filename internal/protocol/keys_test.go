package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestProtocolPublisherKeyPersistenceAndValidation(t *testing.T) {
	root := t.TempDir()
	publicPath := filepath.Join(root, "verify", "team.pem")
	signingPath := filepath.Join(root, "sign", "publisher.pem")
	config := map[string]any{"public_key_file": publicPath, "signing_key_file": signingPath}

	if _, err := VerificationKey(root, config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing verification key: %v", err)
	}
	if _, err := SigningKey(root, config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing signing key: %v", err)
	}
	keys, err := InitKeys(root, config)
	if err != nil {
		t.Fatal(err)
	}
	if keys.PublicKeyFile != publicPath || keys.SigningKeyFile != signingPath || keys.Fingerprint == "" {
		t.Fatalf("unexpected key locations or fingerprint: %+v", keys)
	}
	reopened, err := InitKeys(root, config)
	if err != nil || *reopened != *keys {
		t.Fatalf("reinitializing replaced publisher keys: %+v (%v)", reopened, err)
	}
	public, err := VerificationKey(root, config)
	if err != nil {
		t.Fatal(err)
	}
	signing, err := SigningKey(root, config)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Stat(signingPath)
	if err != nil {
		t.Fatal(err)
	}
	message := []byte("fixture protocol data")
	if file.Mode().Perm()&0o077 != 0 || !ed25519.Verify(public, message, ed25519.Sign(signing, message)) {
		t.Fatal("publisher signing key has unsafe permissions or does not match the verifier")
	}
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseSPKIBase64(base64.StdEncoding.EncodeToString(der))
	if err != nil || !bytes.Equal(parsed, public) {
		t.Fatalf("SPKI verifier import disagrees with the stored key: %v", err)
	}
	if _, err := ParseSPKIBase64("%"); err == nil {
		t.Fatal("malformed base64 was accepted")
	}

	for _, path := range []string{publicPath, signingPath} {
		if err := os.WriteFile(path, []byte("invalid key"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := InitKeys(root, config); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("initialization with invalid stored key: %v", err)
	}
	if _, err := SigningKey(root, config); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("loading invalid signing key: %v", err)
	}
}
