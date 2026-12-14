package state

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestMailboxFloorRetainsNewestCheckpointAcrossStaleReaders(t *testing.T) {
	for _, entry := range []struct {
		name  string
		store Store
	}{
		{"file", NewFileState(t.TempDir())},
		{"kv", NewKVState(NewMemoryKVRows(), "reader", nil)},
	} {
		t.Run(entry.name, func(t *testing.T) {
			ctx := t.Context()
			const reader, adapter = "reader", "local"
			if floor, err := entry.store.Floor(ctx, reader, adapter); err != nil || floor != "" {
				t.Fatalf("cold mailbox floor = %q (%v)", floor, err)
			}
			if err := entry.store.AdvanceFloor(ctx, reader, adapter, "", "9"); err != nil {
				t.Fatal(err)
			}
			// All readers observed the old floor before receiving their latest
			// observations. Numeric ordering must hold across cursor widths.
			var workers sync.WaitGroup
			for _, cursor := range []string{"8", "0010", "12", "00011", "11"} {
				workers.Go(func() {
					if err := entry.store.AdvanceFloor(ctx, reader, adapter, "9", cursor); err != nil {
						t.Errorf("advance floor to %s: %v", cursor, err)
					}
				})
			}
			workers.Wait()
			if floor, err := entry.store.Floor(ctx, reader, adapter); err != nil || floor != "12" {
				t.Fatalf("stale observation overwrote newest floor: %q (%v)", floor, err)
			}
			if err := entry.store.AdvanceFloor(ctx, reader, adapter, "12", "00012"); err != nil {
				t.Fatal(err)
			}
			if floor, err := entry.store.Floor(ctx, reader, adapter); err != nil || floor != "12" {
				t.Fatalf("equal numeric checkpoint rewrote durable floor: %q (%v)", floor, err)
			}
			if floor, err := entry.store.Floor(ctx, reader, "other"); err != nil || floor != "" {
				t.Fatalf("checkpoint was reused across transports: %q (%v)", floor, err)
			}
		})
	}
}

func TestFileFloorStorageFailureDoesNotAppearAsEmptyCheckpoint(t *testing.T) {
	root := t.TempDir()
	state := NewFileState(root)
	dir := filepath.Join(root, "floors", "local")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A non-file checkpoint is a storage error. Treating it as an empty
	// floor would cause a reader to overwrite state and replay old messages.
	if err := os.Mkdir(filepath.Join(dir, "reader"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := state.Floor(t.Context(), "reader", "local"); got != "" || err == nil {
		t.Fatalf("invalid checkpoint reported normal cursor %q (%v)", got, err)
	}
	if err := state.AdvanceFloor(t.Context(), "reader", "local", "9", "10"); err == nil {
		t.Fatal("advance overwrote a damaged checkpoint")
	}
}
