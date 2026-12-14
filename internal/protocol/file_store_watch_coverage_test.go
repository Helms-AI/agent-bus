package protocol

import (
	"context"
	"testing"
	"time"
)

func TestFilesystemProtocolSubscriptionObservesDurableVersions(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := NewFileProtocolStore(t.TempDir(), false)
	type observedVersion struct {
		revision map[string]any
		err      error
	}
	changes := make(chan observedVersion, 2)
	key := "versions." + SeqStr(1)
	stop, err := store.Subscribe(ctx, func() {
		revision, err := store.Read(ctx, key)
		select {
		case changes <- observedVersion{revision: revision, err: err}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if created, err := store.Create(ctx, stageKey(1, 0), map[string]any{"pending": true}); err != nil || !created {
		t.Fatalf("create stage: %v, %v", created, err)
	}
	if created, err := store.Create(ctx, key, map[string]any{"active": true}); err != nil || !created {
		t.Fatalf("create version: %v, %v", created, err)
	}
	select {
	case change := <-changes:
		if change.err != nil || change.revision["active"] != true {
			t.Fatalf("store emitted notification for unpublished revision: %+v", change)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("filesystem watcher did not observe durable version")
	}
	cancel()
	stop()
}
