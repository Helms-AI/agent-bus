package protocol

import (
	"context"
	"errors"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestResumeAndAbortKeepStageWhenDurableStoreFails(t *testing.T) {
	ctx := t.Context()
	storageFailure := errors.New("fixture read/write failure")
	barrierPending := errors.New("fixture barrier pending")
	for _, tc := range []struct {
		name, read, create string
		abort              bool
		duringBarrier      bool
		conflict           bool
	}{
		{"resume cannot validate head", "versions." + SeqStr(1), "", false, false, false},
		{"resume cannot inspect stage", stageKey(1, 0), "", false, false, false},
		{"resume cannot verify abort after barrier", abortKey(1, 0), "", false, true, false},
		{"resume cannot verify head after barrier", "versions." + SeqStr(1), "", false, true, false},
		{"resume activation write fails", "", "versions." + SeqStr(1), false, false, false},
		{"resume activation CAS loses", "", "versions." + SeqStr(1), false, false, true},
		{"abort cannot validate head", "versions." + SeqStr(1), "", true, false, false},
		{"abort cannot inspect stage", stageKey(1, 0), "", true, false, false},
		{"abort write fails", "", abortKey(1, 0), true, false, false},
		{"abort CAS loses", "", abortKey(1, 0), true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &protocolFaultStore{Store: NewMemoryProtocolStore(nil), failure: storageFailure}
			pending, inject := true, false
			r := openProtocolFaultRegistry(t, RegistryOptions{
				Store: store,
				BeforeActivate: func(context.Context, *ActivationRecord, *ActivationRecord, map[string]any) error {
					if pending {
						return barrierPending
					}
					if inject && tc.duringBarrier {
						store.readKey = tc.read
					}
					return nil
				},
			})
			opts := PublishOptions{Actor: "publisher"}
			if _, err := r.Publish(ctx, BuiltinProtocol(), opts); !errors.Is(err, barrierPending) {
				t.Fatalf("failed to stage initial activation: %v", err)
			}
			initial, err := r.Staged(ctx)
			if err != nil || initial == nil {
				t.Fatalf("initial staged activation = %+v, %v", initial, err)
			}
			pending, inject = false, true
			store.createKey, store.conflict = tc.create, tc.conflict
			if !tc.duringBarrier {
				store.readKey = tc.read
			}
			if tc.abort {
				_, err = r.AbortStage(ctx, opts)
			} else {
				_, err = r.Resume(ctx, opts)
			}
			if tc.conflict && !buserr.HasCode(err, "protocol_conflict") || !tc.conflict && !errors.Is(err, storageFailure) {
				t.Fatalf("fault surfaced incorrectly: %v", err)
			}
			inject = false
			store.readKey, store.createKey = "", ""
			stillStaged, err := r.Staged(ctx)
			if err != nil || stillStaged == nil || stillStaged.Revision != initial.Revision {
				t.Fatalf("failed operation lost retryable stage: %+v, %v", stillStaged, err)
			}
			if tc.abort {
				if _, err := r.AbortStage(ctx, opts); err != nil {
					t.Fatal(err)
				}
				if staged, err := r.Staged(ctx); err != nil || staged != nil {
					t.Fatalf("abort recovery still exposes stage: %+v, %v", staged, err)
				}
			} else if head, err := r.Resume(ctx, opts); err != nil || head.Revision != initial.Revision {
				t.Fatalf("resume recovery changed staged revision: %+v, %v", head, err)
			}
		})
	}
}
