package identity

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestDirectoryReaderQuarantinesDamagedRegistrations(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	dir := NewFileDirectory(filepath.Join(base, "directory"))
	makeSession := func(name string) *Session {
		t.Helper()
		s, err := EnsureIdentity(ctx, EnsureOptions{
			Directory: dir, Root: filepath.Join(base, name), Host: "codex", Session: name,
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	healthy := makeSession("healthy")
	bad := makeSession("damaged")
	key := "sessions." + bad.ID
	raw, err := dir.Read(ctx, key)
	if err != nil || raw == nil {
		t.Fatalf("read published row: %v", err)
	}
	for _, field := range []string{"endorsement", "sig"} {
		copy := maps.Clone(raw)
		copy[field] = "damaged"
		if parsed, err := parseAndVerifyDirRow(copy); parsed != nil || !buserr.HasCode(err, "bad_signature") {
			t.Fatalf("damaged %s was trusted: %v", field, err)
		}
	}
	raw["sig"] = "damaged"
	if _, err := dir.Change(ctx, key, func(map[string]any) (map[string]any, any, error) { return raw, nil, nil }); err != nil {
		t.Fatal(err)
	}
	sessions, err := healthy.VisibleSessions(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].Address != healthy.Address {
		t.Fatalf("damaged registration affected healthy rows: %+v, %v", sessions, err)
	}
	readOnly := EnsureOptions{Directory: dir, Root: filepath.Join(base, "damaged"), Host: "codex", Session: "damaged", ExistingOnly: true}
	if _, err := EnsureIdentity(ctx, readOnly); !buserr.HasCode(err, "unknown_sender") {
		t.Fatalf("local binding bypassed corrupted directory row: %v", err)
	}
}

func TestReadOnlyIdentityDoesNotRepairCorruptLocalBindings(t *testing.T) {
	for _, location := range []string{"device", "session"} {
		t.Run(location, func(t *testing.T) {
			root := t.TempDir()
			opts := EnsureOptions{Root: root, Host: "codex", Session: "fixture"}
			if _, err := EnsureIdentity(t.Context(), opts); err != nil {
				t.Fatal(err)
			}
			device := filepath.Join(root, "identity", "device")
			file := filepath.Join(device, "key.json")
			if location == "session" {
				entries, err := os.ReadDir(filepath.Join(device, "sessions"))
				if err != nil || len(entries) != 1 {
					t.Fatalf("expected one binding: %v, %v", entries, err)
				}
				file = filepath.Join(device, "sessions", entries[0].Name())
			}
			const invalid = "{ damaged }"
			if err := os.WriteFile(file, []byte(invalid), 0o600); err != nil {
				t.Fatal(err)
			}
			opts.ExistingOnly = true
			if s, err := EnsureIdentity(t.Context(), opts); s != nil || !buserr.HasCode(err, "bad_signature") {
				t.Fatalf("read-only session accepted corrupt %s: %v", location, err)
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != invalid {
				t.Fatalf("read-only operation repaired corrupt %s without authorization: %v", location, err)
			}
		})
	}
}
