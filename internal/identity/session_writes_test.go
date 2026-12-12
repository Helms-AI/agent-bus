package identity

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/ryanhelms/agent-bus/internal/state"
)

func TestSessionWritesAcrossDirectoryHandles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Separate handles model per-request opens. Separate memory stores ensure
		// a store mutex cannot accidentally serialize our test.
		first := NewNatsDirectory(state.NewMemoryKVRows())
		second := NewNatsDirectory(state.NewMemoryKVRows())
		const key = "sessions.burst"
		entered := make(chan struct{})
		resume := make(chan struct{})
		defer func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
		}()
		done := make(chan error, 1)
		go func() {
			_, err := first.Change(t.Context(), key, func(cur map[string]any) (map[string]any, any, error) {
				close(entered)
				<-resume
				return nil, nil, nil
			})
			done <- err
		}()
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiting := make(chan error, 1)
		go func() {
			_, err := second.Change(ctx, key, func(cur map[string]any) (map[string]any, any, error) {
				return nil, nil, errors.New("second writer entered while first still active")
			})
			waiting <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-waiting; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting write: %v", err)
		}
		check := func(other string) {
			t.Helper()
			called := false
			_, err := second.Change(t.Context(), other, func(cur map[string]any) (map[string]any, any, error) {
				called = true
				return nil, nil, nil
			})
			if err != nil || !called {
				t.Fatalf("write %s: %v", other, err)
			}
		}
		check("sessions.independent")
		close(resume)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		check(key)
	})
}
