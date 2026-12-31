package state

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"
)

type pauseBucket struct {
	nats.KeyValue
	failed string
}

func (b pauseBucket) Get(key string) (nats.KeyValueEntry, error) {
	time.Sleep(time.Second)
	if key == b.failed {
		return nil, context.DeadlineExceeded
	}
	return nil, nats.ErrKeyNotFound
}

func TestPauseKeysShareOneRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, failed := range []string{"", "pause.all", "pause.nats"} {
			rows := &NatsKVRows{kv: pauseBucket{failed: failed}}
			store := NewKVState(rows, "reader", nil)
			started := time.Now()
			paused, err := store.IsPaused(t.Context(), "nats")
			if failed == "" && (paused || err != nil) {
				t.Errorf("active adapter was blocked: %v", err)
			}
			if failed != "" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("lost failure reading %s: %v", failed, err)
			}
			if elapsed := time.Since(started); elapsed != time.Second {
				t.Errorf("pause lookup took %s with one second per read", elapsed)
			}
		}
	})
}

func TestPauseReadsSeeChangesToEitherKey(t *testing.T) {
	store := NewKVState(NewMemoryKVRows(), "reader", nil)
	for _, key := range []string{"ALL", "nats"} {
		for _, want := range []bool{true, false} {
			if err := store.SetPaused(t.Context(), key, want); err != nil {
				t.Fatal(err)
			}
			if got, err := store.IsPaused(t.Context(), "nats"); err != nil || got != want {
				t.Fatalf("after setting %s to %t, got %t: %v", key, want, got, err)
			}
		}
	}
}
