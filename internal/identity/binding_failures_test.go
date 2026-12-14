package identity

import (
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestBindingImportAndExportSurfaceStorageFailures(t *testing.T) {
	base := t.TempDir()
	ctx := t.Context()
	root := filepath.Join(base, "source")
	dir := NewFileDirectory(filepath.Join(base, "directory"))
	session, err := EnsureIdentity(ctx, EnsureOptions{Root: root, Directory: dir, Host: "codex", Session: "fixture", Principal: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	exported := filepath.Join(base, "export.json")
	if err := session.ExportBinding(exported); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(exported); err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("private export permissions: %v", err)
	}

	malformed := filepath.Join(base, "malformed.json")
	if err := os.WriteFile(malformed, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	for _, path := range []string{malformed, filepath.Join(base, "absent")} {
		if err := ImportBinding(target, "codex", "fixture", "fixture", path); err == nil {
			t.Fatal("invalid import source was accepted")
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("invalid source created device state: %v", err)
		}
	}
	if err := ImportBinding(malformed, "codex", "fixture", "fixture", exported); err == nil {
		t.Fatal("import accepted a regular file as its target root")
	}
	device := filepath.Join(target, "identity", "device")
	if err := os.MkdirAll(filepath.Join(device, "key.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ImportBinding(target, "codex", "fixture", "fixture", exported); err == nil {
		t.Fatal("a directory was overwritten with a private device key")
	}

	if err := session.ExportBinding(filepath.Join(malformed, "output.json")); err == nil {
		t.Fatal("export used a regular file as its parent directory")
	}
	if err := session.ExportBinding(base); err == nil {
		t.Fatal("export overwrote a directory")
	}
	bindings := filepath.Join(root, "identity", "device", "sessions")
	if err := os.RemoveAll(bindings); err != nil {
		t.Fatal(err)
	}
	if err := session.ExportBinding(filepath.Join(base, "missing-binding.json")); !buserr.HasCode(err, "not_found") {
		t.Fatalf("missing session binding returned %v", err)
	}
	key := filepath.Join(root, "identity", "device", "key.json")
	if err := os.WriteFile(key, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := session.ExportBinding(filepath.Join(base, "damaged-device.json")); err == nil {
		t.Fatal("export accepted a damaged device key")
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if err := session.ExportBinding(filepath.Join(base, "missing-device.json")); !os.IsNotExist(err) {
		t.Fatalf("missing device key: %v", err)
	}
}
