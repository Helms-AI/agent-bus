package protocol

import (
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestRegistryConfigHonorsPublisherListAndMemoryTransitionNotifications(t *testing.T) {
	ctx := t.Context()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	opts := RegistryOptions{
		Verification: pub, Signing: priv,
		ProtoConfig: map[string]any{
			"registry":   map[string]any{"type": "memory", "namespace": "fixture-memory"},
			"publishers": []any{"allowed", 42},
		},
	}
	r, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if store := r.Store(); store.Type() != "memory" || store.Namespace() != "fixture-memory" || store.Location() != "memory://fixture-memory" {
		t.Fatalf("registry did not use configured store: %s %s %s", store.Type(), store.Namespace(), store.Location())
	}
	lines := make(chan *ActivationRecord, 8)
	stop, err := r.Watch(ctx, func(rec *ActivationRecord) {
		select {
		case lines <- rec:
		default:
		}
	}, WatchOptions{PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case initial := <-lines:
		if initial.Sequence != 0 {
			t.Fatalf("initial revision = %+v", initial)
		}
	default:
		t.Fatal("initial watch revision missing")
	}
	if _, err := r.Publish(ctx, BuiltinProtocol(), PublishOptions{Actor: "unlisted"}); !buserr.HasCode(err, "protocol_forbidden") {
		t.Fatalf("registry ignored publisher configuration: %v", err)
	}
	head, err := r.Publish(ctx, BuiltinProtocol(), PublishOptions{Actor: "allowed"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case change := <-lines:
		if change.Revision != head.Revision || change.Sequence != 1 {
			t.Fatalf("memory store observed unrelated transition: %+v", change)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("memory store subscription did not report activation")
	}

	opts.Signing = nil
	readOnly, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	if _, err := readOnly.Publish(ctx, BuiltinProtocol(), PublishOptions{Actor: "allowed"}); !buserr.HasCode(err, "protocol_forbidden") {
		t.Fatalf("registry without signing key published a revision: %v", err)
	}
}

func TestRegistryConfigSupportsSharedDirectoryAndRejectsUnknownStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	opts := RegistryOptions{Root: t.TempDir(), ProtoConfig: map[string]any{
		"registry": map[string]any{"type": "filesystem", "directory": dir},
	}}
	reg, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	store, ok := reg.Store().(*FileProtocolStore)
	if !ok || store.Location() != dir || !store.shared || store.dirMode() != 0o750 {
		t.Fatalf("explicit registry directory did not use shared permissions: %+v", reg.Store())
	}
	opts.ProtoConfig["registry"] = map[string]any{"type": "unsupported"}
	if invalid, err := OpenRegistry(opts); invalid != nil || !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unknown registry type = %+v, %v", invalid, err)
	}
}
