package state

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLegacyAttentionCacheRecovery(t *testing.T) {
	ctx := t.Context()
	const agent, adapter, cursor = "reader", "local", "0000000000000042"
	for _, backend := range []string{"file", "kv"} {
		t.Run(backend, func(t *testing.T) {
			var store Store
			if backend == "file" {
				files := NewFileState(t.TempDir())
				dir := filepath.Join(files.Root(), "floors", adapter)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, agent), []byte(cursor+"\nepoch=2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				store = files
			} else {
				rows := NewMemoryKVRows()
				type priorFloor struct {
					Cursor string `json:"cursor"`
					Epoch  int    `json:"epoch"`
				}
				if err := rows.Set(ctx, "floors."+adapter, priorFloor{cursor, 2}); err != nil {
					t.Fatal(err)
				}
				store = NewKVState(rows, agent, nil)
			}
			if floor, err := store.Floor(ctx, agent, adapter); err != nil || floor != "" {
				t.Fatalf("stale floor hid unverified posts: %s, %v", floor, err)
			}
			if _, err := store.Rejection(ctx, agent, adapter, cursor, "invalid_attention"); err != nil {
				t.Fatal(err)
			}
			if prior, err := store.Rejection(ctx, agent, adapter, cursor); err != nil || prior != nil {
				t.Fatalf("legacy rejection could still advance cursor: %v %v", prior, err)
			}
			for i, prior := range []string{"ack", "rejected", "rejected:bad_signature", "rejected:invalid_attention"} {
				id := "msg-" + strconv.Itoa(i)
				if ok, err := store.MarkHandled(ctx, agent, id, prior); err != nil || !ok {
					t.Fatal("could not seed disposition")
				}
				retry := prior == "rejected:invalid_attention"
				if handled, err := store.IsHandled(ctx, agent, id); err != nil || handled == retry {
					t.Fatalf("incorrect prior disposition for %s: %t, %v", prior, handled, err)
				}
				var wins atomic.Int32
				var group sync.WaitGroup
				for range 4 {
					group.Go(func() {
						if ok, err := store.MarkHandled(ctx, agent, id, "accepted"); err != nil {
							t.Error(err)
						} else if ok {
							wins.Add(1)
						}
					})
				}
				group.Wait()
				want := prior
				if retry {
					want = "accepted"
				}
				if how, err := store.HandledHow(ctx, agent, id); err != nil || how != want || wins.Load() > 1 || (wins.Load() == 1) != retry {
					t.Fatalf("%s became %q with %d winners: %v", prior, how, wins.Load(), err)
				}
			}
		})
	}
}
