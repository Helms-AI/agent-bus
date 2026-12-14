package protocol

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type pollingOnlyProtocolFixture struct {
	Store
	fail atomic.Bool
	err  error
}

func (s *pollingOnlyProtocolFixture) Read(ctx context.Context, key string) (map[string]any, error) {
	if s.fail.Load() {
		return nil, s.err
	}
	return s.Store.Read(ctx, key)
}

func (s *pollingOnlyProtocolFixture) Subscribe(context.Context, func()) (func(), error) {
	return nil, s.err
}

func TestProtocolWatchRecoversByPollingAfterSubscriptionAndReadFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("fixture connection lost")
	store := &pollingOnlyProtocolFixture{Store: NewMemoryProtocolStore(nil), err: failure}
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: store})
	store.fail.Store(true)
	if stop, err := r.Watch(ctx, nil); stop != nil || !errors.Is(err, failure) {
		t.Fatalf("watch with unavailable initial revision start failure = %v", err)
	}
	store.fail.Store(false)
	heads, faults := make(chan *ActivationRecord, 4), make(chan error, 4)
	stop, err := r.Watch(ctx, func(head *ActivationRecord) { heads <- head }, WatchOptions{
		PollInterval: 5 * time.Millisecond,
		OnError: func(err error) {
			select {
			case faults <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case initial := <-heads:
		if initial.Sequence != 0 {
			t.Fatalf("unexpected initial sequence: %+v", initial)
		}
	default:
		t.Fatal("watch did not immediately publish its verified head")
	}
	store.fail.Store(true)
	select {
	case err := <-faults:
		if !errors.Is(err, failure) {
			t.Fatalf("unexpected polling failure: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed poll did not notify caller")
	}
	store.fail.Store(false)
	bundle := BuiltinProtocol()
	bundle.Title = "Recovered watch"
	recovered, err := r.Publish(ctx, bundle, PublishOptions{Actor: "publisher"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case head := <-heads:
		if head.Revision != recovered.Revision || head.Sequence != 1 {
			t.Fatalf("watch resumed with wrong revision: %+v", head)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not recover through polling")
	}
	cancel()
	stop()
}
