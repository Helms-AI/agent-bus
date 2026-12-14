package gateway

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPickupSecretValidationRejectsUnsafeOrAmbiguousRecords(t *testing.T) {
	root := privateRoot(t)
	const login = "guest"
	value := rand.Text()
	line := "NATS_PASS_GUEST=" + value + "\n"
	name := filepath.Join(root.Name(), "broker.env")
	for _, tc := range []struct {
		label, contents string
	}{
		{"only another login", "NATS_PASS_OTHER=" + value + "\n"},
		{"ops cannot be served", line + "NATS_PASS_OPS=" + value + "\n"},
		{"duplicate login", line + line},
		{"short", "NATS_PASS_GUEST=short\n"},
		{"whitespace", "NATS_PASS_GUEST=" + value + " extra\n"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if err := os.WriteFile(name, []byte(tc.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := passwordFor(root, login)
			if result != nil || !errors.Is(err, denied) {
				t.Fatalf("unsafe storage was not denied: %v", err)
			}
		})
	}
	if err := os.WriteFile(name, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(name, 0o644); err != nil {
			t.Fatal(err)
		}
		if result, err := passwordFor(root, login); result != nil || !errors.Is(err, denied) {
			t.Fatal("shared-readable credential file was accessible")
		}
		if err := os.Chmod(name, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	password, err := passwordFor(root, login)
	defer clear(password)
	if err != nil || string(password) != value {
		t.Fatalf("approved login could not read its private record: %v", err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(name, 0o700); err != nil {
		t.Fatal(err)
	}
	if result, err := passwordFor(root, login); result != nil || !errors.Is(err, denied) {
		t.Fatal("non-regular credential storage was accepted")
	}
}
