package invitation

import (
	"crypto/rand"
	"crypto/tls"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsPickup(t *testing.T) {
	pw := rand.Text()
	f := setupPickup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, pw) }, tls.VersionTLS13)
	path := filepath.Join(f.env["HOME"], "credentials")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil || f.requests.Load() != 0 {
		t.Fatal("accepted inherited ACL")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	result, err := Pickup(t.Context(), f.env, f.opts)
	if err != nil || !result.Stored {
		t.Fatalf("pickup failed: %v", err)
	}
	other := f.opts
	other.Profile = "worker"
	again, err := Pickup(t.Context(), f.env, other)
	if err != nil || !again.Reused || f.requests.Load() != 1 {
		t.Fatalf("unexpected repeat pickup: %v", err)
	}
	env, err := WithGuestCredential(f.env, other)
	if err != nil || env[other.PasswordEnv] != pw {
		t.Fatal("credential unavailable")
	}
	if err := os.Link(filepath.Join(f.env["HOME"], result.CredentialFile), filepath.Join(f.env["HOME"], "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := WithGuestCredential(f.env, other); err == nil {
		t.Fatal("accepted hardlink")
	}
}
