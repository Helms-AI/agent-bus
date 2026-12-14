package state

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrefetchDispositionsOverlapsReadsAndPreservesRowErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store := NewKVState(NewMemoryKVRows(), "reader", nil)
	const count = 5
	var started atomic.Int32
	ready := make(chan struct{})
	missing := errors.New("unavailable")
	read := PrefetchDispositions(ctx, store, count, func(i int) (string, error) {
		// All five reads must be in flight before the first one completes.
		if started.Add(1) == count {
			close(ready)
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if i == 2 {
			return "", missing
		}
		return strconv.Itoa(i), nil
	})
	for i := range count {
		value, err := read(i)
		if i == 2 {
			if !errors.Is(err, missing) {
				t.Fatalf("missing row error: %v", err)
			}
		} else if err != nil || value != strconv.Itoa(i) {
			t.Fatalf("row %d: %q, %v", i, value, err)
		}
	}
	if started.Load() != count {
		t.Fatalf("got %d reads, expected %d", started.Load(), count)
	}
}

func TestDispositionRevisionReflectsCommittedMailboxChanges(t *testing.T) {
	type revisionStore interface {
		Store
		DispositionRevisionSource
	}
	stores := map[string]revisionStore{
		"file": NewFileState(t.TempDir()),
		"kv":   NewKVState(NewMemoryKVRows(), "reader", nil),
	}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			revision := func() string {
				t.Helper()
				version, err := store.DispositionRevision(ctx, "reader")
				if err != nil || version == "" {
					t.Fatalf("revision %q: %v", version, err)
				}
				return version
			}
			before := revision()
			if ok, err := store.MarkDeferred(ctx, "reader", "test-message"); !ok || err != nil {
				t.Fatalf("defer: %t, %v", ok, err)
			}
			deferred := revision()
			if deferred == before {
				t.Fatal("deferral did not change revision")
			}
			if ok, err := store.MarkHandled(ctx, "reader", "test-message", "ack"); !ok || err != nil {
				t.Fatalf("ack: %t, %v", ok, err)
			}
			handled := revision()
			if handled == deferred {
				t.Fatal("handling did not change revision")
			}
			if ok, err := store.MarkHandled(ctx, "reader", "test-message", "ack"); ok || err != nil {
				t.Fatalf("repeat ack: %t, %v", ok, err)
			}
			if revision() != handled {
				t.Fatal("repeat ack changed revision")
			}
		})
	}
}
