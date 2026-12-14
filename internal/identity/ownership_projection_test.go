package identity

import (
	"path/filepath"
	"testing"
)

func TestOwnerProjectionUsesVerifiedDevicePinsAndRefreshesNewRegistrations(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	directory := NewFileDirectory(filepath.Join(base, "directory"))
	agentRegistry := map[string]any{"agents": map[string]any{}}
	observer, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "observer"), Directory: directory,
		Host: "codex", Session: "observer", Registry: agentRegistry,
	})
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "publisher"), Directory: directory,
		Host: "codex", Session: "publisher", Principal: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	agents := agentRegistry["agents"].(map[string]any)
	agents["fixture"] = map[string]any{"identity_devices": []any{publisher.Device}}
	if got := observer.OwnerOf(publisher.Address); got != "fixture" {
		t.Fatalf("a newly registered pinned device's owner did not resolve: %q", got)
	}
	if got := observer.OwnerOf(observer.Address); got != "" {
		t.Fatalf("anonymous session was mapped to principal %q", got)
	}
	agents["fixture"] = map[string]any{"identity_devices": []string{"other-device"}}
	if got := observer.OwnerOf(publisher.Address); got != "" {
		t.Fatalf("removed pin still authorized owner %q", got)
	}
	if got := observer.OwnerOf("missing"); got != "" {
		t.Fatalf("unknown endpoint was mapped to principal %q", got)
	}
}
