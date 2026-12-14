package protocol

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProtocolKeyInitializationStopsAtInvalidDirectoryWithoutReplacingArtifacts(t *testing.T) {
	for _, blocked := range []string{"public_key_file", "signing_key_file"} {
		t.Run(blocked, func(t *testing.T) {
			root := t.TempDir()
			obstacle := filepath.Join(root, "existing")
			if err := os.WriteFile(obstacle, []byte("retain"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := map[string]any{blocked: filepath.Join(obstacle, "key.pem")}
			bundle, err := InitKeys(root, cfg)
			if bundle != nil || err == nil {
				t.Fatalf("key initialization accepted a blocked parent: %+v, %v", bundle, err)
			}
			if raw, err := os.ReadFile(obstacle); err != nil || string(raw) != "retain" {
				t.Fatalf("key initialization changed existing contents: %q, %v", raw, err)
			}
			pub, signing := KeyPaths(root, cfg)
			for _, filename := range []string{pub, signing} {
				if _, err := os.Stat(filename); err == nil {
					t.Fatalf("failed initialization left a key at %s", filename)
				}
			}
		})
	}
}

func TestProtocolKeyInitializationPreservesConfiguredVerifierOnlyInstall(t *testing.T) {
	source := t.TempDir()
	pair, err := InitKeys(source, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	opts := map[string]any{"public_key_file": pair.PublicKeyFile}
	verified, err := InitKeys(root, opts)
	if err != nil || verified.PublicKeyFile != pair.PublicKeyFile || verified.Fingerprint != pair.Fingerprint {
		t.Fatalf("verification-only installation identity changed: %+v, %v", verified, err)
	}
	if _, err := SigningKey(root, opts); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verification-only setup gained a signer: %v", err)
	}
}
