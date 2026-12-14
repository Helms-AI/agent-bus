package identity

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestExistingSessionReadsPersistedIdentityWithoutRenewingIt(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	opts := EnsureOptions{
		Root: root, Host: "codex", Session: "fixture-session", Principal: "fixture",
		Title: "Original Review", Metadata: map[string]string{"track": "review"}, ViewingRoom: "review",
		Now: func() int64 { return time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC).UnixMilli() },
	}
	readOnly := opts
	readOnly.ExistingOnly = true
	if opened, err := EnsureIdentity(ctx, readOnly); opened != nil || err == nil {
		t.Fatalf("lookup created an unregistered identity: %v, %v", opened != nil, err)
	}
	if _, err := os.Stat(filepath.Join(root, "identity")); !os.IsNotExist(err) {
		t.Fatalf("read-only lookup wrote to disk: %v", err)
	}
	published, err := EnsureIdentity(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	readOnly.Title = "New Title"
	readOnly.Metadata = map[string]string{"track": "other"}
	readOnly.ViewingRoom = "other"
	resumed, err := EnsureIdentity(ctx, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Session() != published.Session() || resumed.AddressString() != published.AddressString() ||
		resumed.Alias != "original-review" || resumed.ViewingRoom != "review" || resumed.Metadata["track"] != "review" {
		t.Fatal("read-only lookup changed persisted session state")
	}
	if err := resumed.RenewLease(ctx); !buserr.HasCode(err, "read_only") {
		t.Fatalf("read-only handle renewed the lease: %v", err)
	}
	if err := resumed.SetPresence(ctx, PresenceActive, ""); !buserr.HasCode(err, "read_only") {
		t.Fatalf("read-only handle changed presence: %v", err)
	}

	other := readOnly
	other.Session = "missing"
	if opened, err := EnsureIdentity(ctx, other); opened != nil || err == nil {
		t.Fatalf("lookup created a missing session on an enrolled device: %v, %v", opened != nil, err)
	}
	unrelated := NewFileDirectory(filepath.Join(t.TempDir(), "empty"))
	other = readOnly
	other.Directory = unrelated
	if opened, err := EnsureIdentity(ctx, other); opened != nil || !buserr.HasCode(err, "unknown_sender") {
		t.Fatalf("local binding resolved outside its published directory: %v, %v", opened != nil, err)
	}
}
