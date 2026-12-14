package protocol

import (
	"context"
	"errors"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type protocolFaultStore struct {
	Store
	readKey        string
	createKey      string
	failure        error
	conflict       bool
	receiptKeysErr error
}

func (s *protocolFaultStore) Read(ctx context.Context, key string) (map[string]any, error) {
	if key == s.readKey {
		return nil, s.failure
	}
	return s.Store.Read(ctx, key)
}

func (s *protocolFaultStore) Create(ctx context.Context, key string, value map[string]any) (bool, error) {
	if key == s.createKey {
		if s.conflict {
			return false, nil
		}
		return false, s.failure
	}
	return s.Store.Create(ctx, key, value)
}

func (s *protocolFaultStore) ReceiptKeys(ctx context.Context) ([]string, error) {
	if s.receiptKeysErr != nil {
		return nil, s.receiptKeysErr
	}
	return s.Store.ReceiptKeys(ctx)
}

func openProtocolFaultRegistry(t *testing.T, opts RegistryOptions) *Registry {
	t.Helper()
	opts.Root = t.TempDir()
	opts.Publishers = []string{"publisher"}
	if _, err := InitKeys(opts.Root, nil); err != nil {
		t.Fatal(err)
	}
	registry, err := OpenRegistry(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registry.Close() })
	return registry
}

func TestProtocolPublishFailuresPreserveStagedRecoveryBoundaries(t *testing.T) {
	ctx := t.Context()
	failure := errors.New("fixture storage failure")
	for _, test := range []struct {
		name       string
		key        string
		read       bool
		conflict   bool
		inBarrier  bool
		wantStaged bool
	}{
		{"stage read", stageKey(1, 0), true, false, false, false},
		{"abort read", abortKey(1, 0), true, false, false, false},
		{"stage creation", stageKey(1, 0), false, false, false, false},
		{"stage CAS conflict", stageKey(1, 0), false, true, false, false},
		{"abort check", abortKey(1, 0), true, false, true, true},
		{"active check", "versions." + SeqStr(1), true, false, true, true},
		{"activation creation", "versions." + SeqStr(1), false, false, false, true},
		{"activation CAS conflict", "versions." + SeqStr(1), false, true, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &protocolFaultStore{Store: NewMemoryProtocolStore(nil, "fixture"), failure: failure}
			setFault := func() {
				if test.read {
					store.readKey = test.key
				} else {
					store.createKey, store.conflict = test.key, test.conflict
				}
			}
			var persistFault bool
			r := openProtocolFaultRegistry(t, RegistryOptions{
				Store: store,
				BeforeActivate: func(_ context.Context, old, next *ActivationRecord, _ map[string]any) error {
					if old.Sequence != 0 || next.Sequence != 1 || next.Previous == nil || *next.Previous != old.Revision {
						t.Fatalf("barrier observed unrelated transition: %+v, %+v", old, next)
					}
					if persistFault && test.inBarrier {
						setFault()
					}
					return nil
				},
			})
			if !test.inBarrier {
				setFault()
			}
			persistFault = true
			bundle := BuiltinProtocol()
			bundle.Title = "Fixture activation"
			publish := PublishOptions{Actor: "publisher"}
			got, err := r.Publish(ctx, bundle, publish)
			if got != nil || (test.conflict && !buserr.HasCode(err, "protocol_conflict")) || (!test.conflict && !errors.Is(err, failure)) {
				t.Fatalf("Publish = %+v, %v", got, err)
			}
			persistFault = false
			store.readKey, store.createKey = "", ""
			head, err := r.Current(ctx)
			if err != nil || head.Sequence != 0 {
				t.Fatalf("failed activation advanced head: %+v, %v", head, err)
			}
			staged, err := r.Staged(ctx)
			if err != nil || (staged != nil) != test.wantStaged {
				t.Fatalf("staged after failed transition = %+v, %v; want staged %v", staged, err, test.wantStaged)
			}
			if test.wantStaged {
				got, err = r.Resume(ctx, publish)
			} else {
				got, err = r.Publish(ctx, bundle, publish)
			}
			if err != nil || got.Sequence != 1 || got.Bundle.Title != bundle.Title {
				t.Fatalf("transition could not recover: %+v, %v", got, err)
			}
		})
	}
}

func TestProtocolBarrierRequiresAuthorizedPublisherAndExactRevision(t *testing.T) {
	ctx := t.Context()
	blocked := errors.New("fixture barrier waiting")
	store := NewMemoryProtocolStore(nil, "fixture")
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: store,
		BeforeActivate: func(context.Context, *ActivationRecord, *ActivationRecord, map[string]any) error { return blocked },
	})
	for _, actor := range []string{"outsider", "publisher"} {
		want := "protocol_forbidden"
		if actor == "publisher" {
			want = "protocol_staged"
		}
		if _, err := r.Resume(ctx, PublishOptions{Actor: actor}); !buserr.HasCode(err, want) {
			t.Fatalf("resume as %q = %v, want %s", actor, err, want)
		}
		if _, err := r.AbortStage(ctx, PublishOptions{Actor: actor}); !buserr.HasCode(err, want) {
			t.Fatalf("abort as %q = %v, want %s", actor, err, want)
		}
	}
	opts := PublishOptions{Actor: "publisher"}
	if _, err := r.Publish(ctx, BuiltinProtocol(), opts); !errors.Is(err, blocked) {
		t.Fatalf("expected a staged barrier, got %v", err)
	}
	stale := PublishOptions{Actor: opts.Actor, ExpectedRevision: "older"}
	if _, err := r.Resume(ctx, stale); !buserr.HasCode(err, "protocol_conflict") {
		t.Fatalf("resume ignored stale CAS: %v", err)
	}
	if _, err := r.AbortStage(ctx, stale); !buserr.HasCode(err, "protocol_conflict") {
		t.Fatalf("abort ignored stale CAS: %v", err)
	}
	if _, err := r.SwitchWireCodec(ctx, WireCodecJSONV1, false, stale); !buserr.HasCode(err, "protocol_conflict") {
		t.Fatalf("codec switch ignored stale CAS: %v", err)
	}
	if _, err := r.Resume(ctx, opts); !errors.Is(err, blocked) {
		t.Fatalf("resume ignored still-active barrier: %v", err)
	}
	aborted, err := r.AbortStage(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	abortDoc, ok := aborted["abort"].(map[string]any)
	if !ok || abortDoc["reason"] != "aborted" {
		t.Fatalf("default abort reason = %+v", aborted)
	}
}
