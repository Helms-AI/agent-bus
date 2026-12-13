package protocol

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/markers"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

func natsutilClientCfg(url, bucket string) natsutil.ClientConfig {
	return natsutil.ClientConfig{
		Servers:   []string{url},
		Bucket:    bucket,
		Provision: true,
	}
}

func TestAbortStageAllowsSubsequentPublishResumeRollbackAndWireSwitch(t *testing.T) {
	ctx := context.Background()

	runSuite := func(t *testing.T, newStore func(t *testing.T, root string) Store) {
		t.Helper()
		root := t.TempDir()
		if _, err := InitKeys(root, nil); err != nil {
			t.Fatalf("InitKeys: %v", err)
		}
		store := newStore(t, root)
		t.Cleanup(func() { _ = store.Close() })

		var failBarrier atomic.Bool
		failBarrier.Store(true)

		reg, err := OpenRegistry(RegistryOptions{
			Root:       root,
			Store:      store,
			Publishers: []string{"admin"},
			BeforeActivate: func(_ context.Context, _, _ *ActivationRecord, _ map[string]any) error {
				if failBarrier.Load() {
					return buserr.New("protocol_barrier_failed", "simulated barrier failure")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("OpenRegistry: %v", err)
		}

		gen, err := reg.Current(ctx)
		if err != nil || gen.Sequence != 0 {
			t.Fatalf("genesis: %+v err=%v", gen, err)
		}

		// Attempt 0 fails BeforeActivate -> remains staged at stages.000000000001.
		b0 := BuiltinProtocol()
		b0.Title = "Attempt 0"
		if _, err := reg.Publish(ctx, b0, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision}); !buserr.HasCode(err, "protocol_barrier_failed") {
			t.Fatalf("expected protocol_barrier_failed on attempt 0, got %v", err)
		}

		staged0, err := reg.Staged(ctx)
		if err != nil || staged0 == nil {
			t.Fatalf("expected staged attempt 0, got %+v err=%v", staged0, err)
		}
		if staged0.Sequence != 1 || staged0.Attempt != 0 || staged0.StageKey != "stages.000000000001" {
			t.Fatalf("unexpected staged0 metadata: seq=%d attempt=%d key=%q", staged0.Sequence, staged0.Attempt, staged0.StageKey)
		}
		proof0, err := reg.StagedProof(ctx)
		if err != nil || proof0 == nil {
			t.Fatalf("expected non-nil StagedProof for attempt 0, got %v err=%v", proof0, err)
		}

		// Publishing while attempt 0 is still active must fail with protocol_staged.
		b1 := BuiltinProtocol()
		b1.Title = "Attempt 1"
		if _, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision}); !buserr.HasCode(err, "protocol_staged") {
			t.Fatalf("expected protocol_staged while attempt 0 active, got %v", err)
		}

		// Abort attempt 0 -> writes aborts.000000000001 with attempt=0.
		abort0, err := reg.AbortStage(ctx, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision, Reason: "bad barrier 0"})
		if err != nil {
			t.Fatalf("AbortStage attempt 0: %v", err)
		}
		abortDoc0 := abort0["abort"].(map[string]any)
		if att, ok := asSafeInt(abortDoc0["attempt"]); !ok || att != 0 {
			t.Fatalf("expected abort attempt=0, got %v", abortDoc0["attempt"])
		}
		if st, err := reg.Staged(ctx); err != nil || st != nil {
			t.Fatalf("expected nil Staged after abort 0, got %+v err=%v", st, err)
		}
		if pr, err := reg.StagedProof(ctx); err != nil || pr != nil {
			t.Fatalf("expected nil StagedProof after abort 0, got %+v err=%v", pr, err)
		}
		if _, err := reg.Resume(ctx, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision}); !buserr.HasCode(err, "protocol_staged") {
			t.Fatalf("expected protocol_staged on Resume after abort, got %v", err)
		}

		// Attempt 1 stages at stages.000000000001-1 and fails barrier again.
		if _, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision}); !buserr.HasCode(err, "protocol_barrier_failed") {
			t.Fatalf("expected protocol_barrier_failed on attempt 1, got %v", err)
		}
		staged1, err := reg.Staged(ctx)
		if err != nil || staged1 == nil {
			t.Fatalf("expected staged attempt 1, got %+v err=%v", staged1, err)
		}
		if staged1.Sequence != 1 || staged1.Attempt != 1 || staged1.StageKey != "stages.000000000001-1" {
			t.Fatalf("unexpected staged1 metadata: seq=%d attempt=%d key=%q", staged1.Sequence, staged1.Attempt, staged1.StageKey)
		}
		if pr1, err := reg.StagedProof(ctx); err != nil || pr1 == nil {
			t.Fatalf("expected non-nil StagedProof for attempt 1, got %v err=%v", pr1, err)
		}

		// Abort attempt 1 -> writes aborts.000000000001-1 with attempt=1.
		abort1, err := reg.AbortStage(ctx, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision, Reason: "bad barrier 1"})
		if err != nil {
			t.Fatalf("AbortStage attempt 1: %v", err)
		}
		abortDoc1 := abort1["abort"].(map[string]any)
		if att, ok := asSafeInt(abortDoc1["attempt"]); !ok || att != 1 {
			t.Fatalf("expected abort attempt=1, got %v", abortDoc1["attempt"])
		}
		if st, err := reg.Staged(ctx); err != nil || st != nil {
			t.Fatalf("expected nil Staged after abort 1, got %+v err=%v", st, err)
		}

		// Attempt 2 stages at stages.000000000001-2, then Resume promotes it once barrier passes.
		b2 := BuiltinProtocol()
		b2.Title = "Attempt 2 Winner"
		if _, err := reg.Publish(ctx, b2, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision}); !buserr.HasCode(err, "protocol_barrier_failed") {
			t.Fatalf("expected protocol_barrier_failed on attempt 2, got %v", err)
		}
		staged2, err := reg.Staged(ctx)
		if err != nil || staged2 == nil || staged2.Attempt != 2 || staged2.StageKey != "stages.000000000001-2" {
			t.Fatalf("unexpected staged2: %+v err=%v", staged2, err)
		}
		failBarrier.Store(false)
		v1, err := reg.Resume(ctx, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision})
		if err != nil {
			t.Fatalf("Resume attempt 2 failed: %v", err)
		}
		if v1.Sequence != 1 || v1.Bundle.Title != "Attempt 2 Winner" {
			t.Fatalf("unexpected promoted v1: %+v", v1)
		}

		// Verify SwitchWireCodec recovers cleanly after an aborted stage at seq=2.
		failBarrier.Store(true)
		if _, err := reg.SwitchWireCodec(ctx, WireCodecProtobufV2, false, PublishOptions{Actor: "admin"}); !buserr.HasCode(err, "protocol_barrier_failed") {
			t.Fatalf("expected barrier failure on SwitchWireCodec, got %v", err)
		}
		if _, err := reg.AbortStage(ctx, PublishOptions{Actor: "admin"}); err != nil {
			t.Fatalf("AbortStage seq 2: %v", err)
		}
		failBarrier.Store(false)
		v2, err := reg.SwitchWireCodec(ctx, WireCodecProtobufV2, false, PublishOptions{Actor: "admin"})
		if err != nil || v2.Sequence != 2 || v2.Bundle.WireCodec != WireCodecProtobufV2 {
			t.Fatalf("SwitchWireCodec retry after abort failed: %+v err=%v", v2, err)
		}

		// Verify Rollback recovers cleanly after an aborted stage at seq=3.
		failBarrier.Store(true)
		if _, err := reg.Rollback(ctx, v1.Revision, PublishOptions{Actor: "admin", ExpectedRevision: v2.Revision}); !buserr.HasCode(err, "protocol_barrier_failed") {
			t.Fatalf("expected barrier failure on Rollback, got %v", err)
		}
		if _, err := reg.AbortStage(ctx, PublishOptions{Actor: "admin"}); err != nil {
			t.Fatalf("AbortStage seq 3: %v", err)
		}
		failBarrier.Store(false)
		v3, err := reg.Rollback(ctx, v1.Revision, PublishOptions{Actor: "admin", ExpectedRevision: v2.Revision})
		if err != nil || v3.Sequence != 3 || v3.Digest != v1.Digest {
			t.Fatalf("Rollback retry after abort failed: %+v err=%v", v3, err)
		}
	}

	t.Run("filesystem", func(t *testing.T) {
		runSuite(t, func(t *testing.T, root string) Store {
			return NewFileProtocolStore(filepath.Join(root, "protocol-registry"), false)
		})
	})
	t.Run("memory", func(t *testing.T) {
		runSuite(t, func(t *testing.T, _ string) Store {
			return NewMemoryProtocolStore(nil, "mem-abort-test")
		})
	})
	t.Run("nats", func(t *testing.T) {
		url, stopBroker := startProtocolTestNats(t)
		t.Cleanup(stopBroker)
		runSuite(t, func(t *testing.T, _ string) Store {
			bucket := "TEST_ABORT_" + strings.ReplaceAll(strings.TrimPrefix(url, "nats://127.0.0.1:"), ":", "_")
			return NewNatsProtocolStore(NatsProtocolStoreOptions{
				ClientConfig: natsutilClientCfg(url, bucket),
			})
		})
	})
}

func TestPublishAndResumeRaceWithAbortStage(t *testing.T) {
	ctx := context.Background()

	t.Run("publish_aborted_during_beforeActivate", func(t *testing.T) {
		root := t.TempDir()
		if _, err := InitKeys(root, nil); err != nil {
			t.Fatalf("InitKeys: %v", err)
		}
		sharedState := NewMemoryStoreState()
		store1 := NewMemoryProtocolStore(sharedState, "race-ns")
		store2 := NewMemoryProtocolStore(sharedState, "race-ns")

		var regAbort *Registry
		var err error
		regAbort, err = OpenRegistry(RegistryOptions{
			Root:       root,
			Store:      store2,
			Publishers: []string{"admin"},
		})
		if err != nil {
			t.Fatalf("OpenRegistry abort handle: %v", err)
		}

		var abortOnce sync.Once
		var abortErr error
		regPub, err := OpenRegistry(RegistryOptions{
			Root:       root,
			Store:      store1,
			Publishers: []string{"admin"},
			BeforeActivate: func(pCtx context.Context, _, _ *ActivationRecord, _ map[string]any) error {
				abortOnce.Do(func() {
					_, abortErr = regAbort.AbortStage(pCtx, PublishOptions{Actor: "admin", Reason: "aborted in flight"})
				})
				return nil
			},
		})
		if err != nil {
			t.Fatalf("OpenRegistry pub handle: %v", err)
		}

		b1 := BuiltinProtocol()
		b1.Title = "Aborted In Flight"
		_, pubErr := regPub.Publish(ctx, b1, PublishOptions{Actor: "admin"})
		if abortErr != nil {
			t.Fatalf("concurrent AbortStage failed: %v", abortErr)
		}
		if !buserr.HasCode(pubErr, "protocol_aborted") {
			t.Fatalf("expected protocol_aborted when stage aborted during BeforeActivate, got %v", pubErr)
		}

		// versions.000000000001 must NOT exist!
		verRow, err := store1.Read(ctx, "versions."+SeqStr(1))
		if err != nil || verRow != nil {
			t.Fatalf("aborted stage must not be promoted to versions.1, got row=%v err=%v", verRow, err)
		}
		head, err := regPub.Current(ctx)
		if err != nil || head.Sequence != 0 {
			t.Fatalf("expected head still at genesis seq=0, got %+v err=%v", head, err)
		}

		// Subsequent Publish (now without aborting) succeeds at attempt 1!
		b2 := BuiltinProtocol()
		b2.Title = "Clean Attempt 1"
		v1, err := regPub.Publish(ctx, b2, PublishOptions{Actor: "admin"})
		if err != nil || v1.Sequence != 1 || v1.Bundle.Title != "Clean Attempt 1" {
			t.Fatalf("retry Publish after race abort failed: %+v err=%v", v1, err)
		}
	})

	t.Run("resume_aborted_during_beforeActivate", func(t *testing.T) {
		root := t.TempDir()
		if _, err := InitKeys(root, nil); err != nil {
			t.Fatalf("InitKeys: %v", err)
		}
		sharedState := NewMemoryStoreState()
		store1 := NewMemoryProtocolStore(sharedState, "race-resume-ns")
		store2 := NewMemoryProtocolStore(sharedState, "race-resume-ns")

		regAbort, err := OpenRegistry(RegistryOptions{
			Root:       root,
			Store:      store2,
			Publishers: []string{"admin"},
		})
		if err != nil {
			t.Fatalf("OpenRegistry abort: %v", err)
		}

		var phase atomic.Int32 // 0 = initial stage fail, 1 = abort during Resume BeforeActivate, 2 = pass
		var abortErr error
		regPub, err := OpenRegistry(RegistryOptions{
			Root:       root,
			Store:      store1,
			Publishers: []string{"admin"},
			BeforeActivate: func(pCtx context.Context, _, _ *ActivationRecord, _ map[string]any) error {
				switch phase.Load() {
				case 0:
					return buserr.New("protocol_barrier_failed", "initial barrier fail")
				case 1:
					_, abortErr = regAbort.AbortStage(pCtx, PublishOptions{Actor: "admin", Reason: "aborted during resume"})
					return nil
				default:
					return nil
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenRegistry pub: %v", err)
		}

		b1 := BuiltinProtocol()
		b1.Title = "Stage For Resume Race"
		if _, err := regPub.Publish(ctx, b1, PublishOptions{Actor: "admin"}); !buserr.HasCode(err, "protocol_barrier_failed") {
			t.Fatalf("expected initial barrier fail, got %v", err)
		}

		phase.Store(1)
		_, resErr := regPub.Resume(ctx, PublishOptions{Actor: "admin"})
		if abortErr != nil {
			t.Fatalf("AbortStage during Resume failed: %v", abortErr)
		}
		if !buserr.HasCode(resErr, "protocol_aborted") {
			t.Fatalf("expected protocol_aborted on Resume when aborted mid-barrier, got %v", resErr)
		}
		if verRow, err := store1.Read(ctx, "versions."+SeqStr(1)); err != nil || verRow != nil {
			t.Fatalf("aborted Resume must not promote versions.1, got %v err=%v", verRow, err)
		}

		// Next Publish succeeds cleanly at attempt 1.
		phase.Store(2)
		b2 := BuiltinProtocol()
		b2.Title = "Post-Resume-Abort Publish"
		v1, err := regPub.Publish(ctx, b2, PublishOptions{Actor: "admin"})
		if err != nil || v1.Sequence != 1 || v1.Bundle.Title != "Post-Resume-Abort Publish" {
			t.Fatalf("Publish after Resume race abort failed: %+v err=%v", v1, err)
		}
	})
}

func TestReceiptsRejectKeyPayloadAndChainMismatches(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	keyBytes := make([]byte, 32)
	_, _ = rand.Read(keyBytes)
	id := &hmacReceiptID{addr: "session-alice", agent: "alice", key: keyBytes}
	store := NewMemoryProtocolStore(nil, "receipt-bind-ns")

	reg, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      store,
		Publishers: []string{"admin"},
		Identity:   id,
	})
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}

	b1 := BuiltinProtocol()
	b1.Title = "Proto v1"
	v1, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}
	b2 := BuiltinProtocol()
	b2.Title = "Proto v2"
	v2, err := reg.Publish(ctx, b2, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("Publish v2: %v", err)
	}

	// Legitimate receipt for session-alice at seq=2 / v2.Revision.
	if _, err := reg.Receipt(ctx, id.Address(), id.AgentName(), v2.Revision, "delivered"); err != nil {
		t.Fatalf("legitimate Receipt: %v", err)
	}

	signAndInject := func(storeKey string, data map[string]any) {
		t.Helper()
		proof, err := id.SignProtocolReceipt(data)
		if err != nil {
			t.Fatalf("SignProtocolReceipt: %v", err)
		}
		if _, err := store.Receipt(ctx, storeKey, map[string]any{"data": data, "proof": proof}, nil); err != nil {
			t.Fatalf("inject receipt %s: %v", storeKey, err)
		}
	}

	// 1. Mismatched sessionHash in key vs data.session (attacker stores under victim's hash).
	victimHash := receiptSessionHash("session-victim")
	signAndInject(fmt.Sprintf("receipts.%s.%s", victimHash, SeqStr(2)), map[string]any{
		"session":  "session-alice",
		"agent":    "alice",
		"revision": v2.Revision,
		"sequence": 2,
		"status":   "delivered",
		"detail":   nil,
		"at":       "2026-12-11T00:00:01.000Z",
	})

	// 2. Mismatched sequence in key (seq=1) vs data.sequence (2).
	aliceHash := receiptSessionHash("session-alice")
	signAndInject(fmt.Sprintf("receipts.%s.%s", aliceHash, SeqStr(1)), map[string]any{
		"session":  "session-alice",
		"agent":    "alice",
		"revision": v2.Revision,
		"sequence": 2,
		"status":   "delivered",
		"detail":   nil,
		"at":       "2026-12-11T00:00:02.000Z",
	})

	// 3. Revision does not match verified chain at sequence (claims v1.Revision at seq=2 under another session hash).
	bobHash := receiptSessionHash("session-bob")
	signAndInject(fmt.Sprintf("receipts.%s.%s", bobHash, SeqStr(2)), map[string]any{
		"session":  "session-bob",
		"agent":    "bob",
		"revision": v1.Revision,
		"sequence": 2,
		"status":   "delivered",
		"detail":   nil,
		"at":       "2026-12-11T00:00:03.000Z",
	})

	// 4. Nonexistent sequence in verified chain (seq=9).
	signAndInject(fmt.Sprintf("receipts.%s.%s", aliceHash, SeqStr(9)), map[string]any{
		"session":  "session-alice",
		"agent":    "alice",
		"revision": "0000000000000000000000000000000000000000000000000000000000000000",
		"sequence": 9,
		"status":   "delivered",
		"detail":   nil,
		"at":       "2026-12-11T00:00:04.000Z",
	})

	got, err := reg.Receipts(ctx)
	if err != nil {
		t.Fatalf("Receipts: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 verified receipt (all 4 forged rows filtered), got %d: %+v", len(got), got)
	}
	if got[0].Data.Session != "session-alice" || got[0].Data.Sequence != 2 || got[0].Data.Revision != v2.Revision {
		t.Fatalf("unexpected surviving receipt: %+v", got[0])
	}
}

func TestRuntimeAdmitHardening(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	reg, err := OpenRegistry(RegistryOptions{Root: root, Publishers: []string{"admin"}})
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	rt := OpenRuntime(reg, "admit-sess")

	gen, err := reg.Current(ctx)
	if err != nil || gen.Sequence != 0 {
		t.Fatalf("genesis: %+v err=%v", gen, err)
	}

	rawEnv, err := envelope.CreateEnvelope(envelope.CreateInput{
		From:    "alice",
		To:      "bob",
		Marker:  "PROGRESS",
		Subject: "ping",
		Body:    "hello",
	})
	if err != nil {
		t.Fatalf("CreateEnvelope: %v", err)
	}

	// Nil envelope rejected cleanly.
	if _, err := rt.Admit(ctx, nil); !buserr.HasCode(err, "protocol_rule") {
		t.Fatalf("expected protocol_rule on nil envelope, got %v", err)
	}

	// At genesis (seq == 0), nil Protocol is allowed for backwards compatibility.
	if rec, err := rt.Admit(ctx, rawEnv); err != nil || rec.Sequence != 0 {
		t.Fatalf("expected Admit to allow nil protocol at genesis, got rec=%+v err=%v", rec, err)
	}

	// At genesis (seq == 0), non-nil Protocol with spoofed metadata is rejected with protocol_revision.
	spoofedDigest := strings.Repeat("f", 64)
	if spoofedDigest == gen.Digest {
		spoofedDigest = strings.Repeat("e", 64)
	}
	spoofedGenDigest, err := rawEnv.WithChanges(func(e *envelope.Envelope) {
		e.Protocol = &envelope.ProtocolRef{
			ID:       gen.Bundle.ID,
			Sequence: gen.Sequence,
			Revision: gen.Revision,
			Digest:   spoofedDigest,
		}
	})
	if err != nil {
		t.Fatalf("WithChanges spoofedGenDigest: %v", err)
	}
	if _, err := rt.Admit(ctx, spoofedGenDigest); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("expected protocol_revision for spoofed digest at genesis, got %v", err)
	}

	// Publish v1 (seq == 1).
	b1 := BuiltinProtocol()
	b1.Title = "Active v1"
	v1, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}

	// At seq > 0, nil Protocol MUST be rejected with protocol_stale.
	if _, err := rt.Admit(ctx, rawEnv); !buserr.HasCode(err, "protocol_stale") {
		t.Fatalf("expected protocol_stale for nil protocol at seq > 0, got %v", err)
	}

	// Wrong revision -> protocol_stale.
	wrongRev, _ := rawEnv.WithChanges(func(e *envelope.Envelope) {
		e.Protocol = &envelope.ProtocolRef{
			ID:       v1.Bundle.ID,
			Sequence: v1.Sequence,
			Revision: gen.Revision,
			Digest:   v1.Digest,
		}
	})
	if _, err := rt.Admit(ctx, wrongRev); !buserr.HasCode(err, "protocol_stale") {
		t.Fatalf("expected protocol_stale for mismatched revision, got %v", err)
	}

	// Matching revision with spoofed ID, Sequence, or Digest -> protocol_revision.
	badV1Digest := strings.Repeat("a", 64)
	if badV1Digest == v1.Digest {
		badV1Digest = strings.Repeat("b", 64)
	}
	cases := []struct {
		name string
		ref  envelope.ProtocolRef
	}{
		{"spoofed_id", envelope.ProtocolRef{ID: "wrong-id", Sequence: v1.Sequence, Revision: v1.Revision, Digest: v1.Digest}},
		{"spoofed_sequence", envelope.ProtocolRef{ID: v1.Bundle.ID, Sequence: 99, Revision: v1.Revision, Digest: v1.Digest}},
		{"spoofed_digest", envelope.ProtocolRef{ID: v1.Bundle.ID, Sequence: v1.Sequence, Revision: v1.Revision, Digest: badV1Digest}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envCopy, err := rawEnv.WithChanges(func(e *envelope.Envelope) {
				ref := tc.ref
				e.Protocol = &ref
			})
			if err != nil {
				t.Fatalf("WithChanges(%s): %v", tc.name, err)
			}
			if _, err := rt.Admit(ctx, envCopy); !buserr.HasCode(err, "protocol_revision") {
				t.Fatalf("%s: expected protocol_revision, got %v", tc.name, err)
			}
		})
	}

	// Valid full metadata passes Admit.
	validEnv, _ := rawEnv.WithChanges(func(e *envelope.Envelope) {
		e.Protocol = &envelope.ProtocolRef{
			ID:       v1.Bundle.ID,
			Sequence: v1.Sequence,
			Revision: v1.Revision,
			Digest:   v1.Digest,
		}
	})
	if rec, err := rt.Admit(ctx, validEnv); err != nil || rec.Revision != v1.Revision {
		t.Fatalf("expected valid Admit to succeed, got rec=%+v err=%v", rec, err)
	}
}

func TestClosedVocabularyExemptsControlAndEnrollMarkers(t *testing.T) {
	closed := BuiltinProtocol()
	closed.Title = "Closed Vocab"
	closed.AllowOtherMarkers = false
	closed.Rules = map[string]RuleSpec{
		"ACK": {},
	}
	b, err := ValidateBundle(closed)
	if err != nil {
		t.Fatalf("ValidateBundle: %v", err)
	}

	makeEnv := func(marker string) *envelope.Envelope {
		t.Helper()
		env, err := envelope.CreateEnvelope(envelope.CreateInput{
			From:    "alice",
			To:      "bob",
			Marker:  marker,
			Subject: "test " + marker,
			Body:    "body",
		})
		if err != nil {
			t.Fatalf("CreateEnvelope(%s): %v", marker, err)
		}
		return env
	}

	// Explicitly allowed rule marker passes.
	if err := EnforceBundle(b, makeEnv("ACK")); err != nil {
		t.Fatalf("ACK should be allowed: %v", err)
	}

	// All room control markers must be exempt even when allow_other_markers is false.
	for _, mk := range markers.ControlMarkers {
		if err := EnforceBundle(b, makeEnv(mk)); err != nil {
			t.Fatalf("control marker %q must be exempt in closed-vocab protocol, got %v", mk, err)
		}
	}

	// All enrollment markers must be exempt even when allow_other_markers is false.
	for _, mk := range markers.EnrollMarkers {
		if err := EnforceBundle(b, makeEnv(mk)); err != nil {
			t.Fatalf("enroll marker %q must be exempt in closed-vocab protocol, got %v", mk, err)
		}
	}

	// Non-control, non-enroll unlisted markers must STILL be rejected with protocol_rule.
	for _, mk := range []string{"PROGRESS", "HANDOFF", "READY"} {
		if err := EnforceBundle(b, makeEnv(mk)); !buserr.HasCode(err, "protocol_rule") {
			t.Fatalf("unlisted marker %q should fail with protocol_rule, got %v", mk, err)
		}
	}
}

func TestCrossNamespaceActivationReplayRejected(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}

	storeA := NewMemoryProtocolStore(nil, "ns-alpha")
	regA, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      storeA,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatalf("OpenRegistry A: %v", err)
	}
	b1 := BuiltinProtocol()
	b1.Title = "Alpha Protocol v1"
	if _, err := regA.Publish(ctx, b1, PublishOptions{Actor: "admin"}); err != nil {
		t.Fatalf("Publish on A: %v", err)
	}

	// Copy the legitimately signed versions.000000000001 row from ns-alpha into ns-beta.
	rowV1, err := storeA.Read(ctx, "versions."+SeqStr(1))
	if err != nil || rowV1 == nil {
		t.Fatalf("read versions.1 from A: %v %v", rowV1, err)
	}
	storeB := NewMemoryProtocolStore(nil, "ns-beta")
	if ok, err := storeB.Create(ctx, "versions."+SeqStr(1), rowV1); err != nil || !ok {
		t.Fatalf("seed versions.1 into B: ok=%v err=%v", ok, err)
	}

	regB, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      storeB,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatalf("OpenRegistry B: %v", err)
	}
	if _, err := regB.Current(ctx); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("expected protocol_invalid when replaying ns-alpha activation into ns-beta, got %v", err)
	}

	// Cross-namespace staged row must also be rejected by Staged().
	storeBStage := NewMemoryProtocolStore(nil, "ns-beta-stage")
	if ok, err := storeBStage.Create(ctx, "stages."+SeqStr(1), rowV1); err != nil || !ok {
		t.Fatalf("seed stages.1 into BStage: ok=%v err=%v", ok, err)
	}
	regBStage, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      storeBStage,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatalf("OpenRegistry BStage: %v", err)
	}
	if _, err := regBStage.Staged(ctx); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("expected protocol_invalid for cross-namespace staged row, got %v", err)
	}

	// Custom store with empty Namespace() continues to work cleanly.
	emptyStore := &emptyNamespaceStore{Store: NewMemoryProtocolStore(nil, "ignored")}
	regEmpty, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      emptyStore,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatalf("OpenRegistry emptyStore: %v", err)
	}
	if rec, err := regEmpty.Publish(ctx, b1, PublishOptions{Actor: "admin"}); err != nil || rec.Sequence != 1 {
		t.Fatalf("expected empty-namespace store publish to succeed, got rec=%+v err=%v", rec, err)
	}
}

type emptyNamespaceStore struct {
	Store
}

func (e *emptyNamespaceStore) Namespace() string { return "" }

type toggleFailReceiptStore struct {
	Store
	failReceipts atomic.Bool
}

func (t *toggleFailReceiptStore) Receipt(ctx context.Context, key string, val map[string]any, keep KeepFunc) (map[string]any, error) {
	if t.failReceipts.Load() {
		return nil, errors.New("simulated transient store offline")
	}
	return t.Store.Receipt(ctx, key, val, keep)
}

func TestFlushReceiptsPreservesMonotonicDeliveredStatus(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	keyBytes := make([]byte, 32)
	_, _ = rand.Read(keyBytes)
	id := &hmacReceiptID{addr: "sess-monotonic", agent: "alice", key: keyBytes}

	baseStore := NewFileProtocolStore(filepath.Join(root, "protocol-registry"), false)
	flaky := &toggleFailReceiptStore{Store: baseStore}

	reg, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      flaky,
		Publishers: []string{"admin"},
		Identity:   id,
	})
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}

	b1 := BuiltinProtocol()
	b1.Title = "Monotonic Flush v1"
	v1, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}

	// 1. Record "delivered" online in the backing store.
	resDelivered, err := reg.Receipt(ctx, id.Address(), id.AgentName(), v1.Revision, "delivered")
	if err != nil || resDelivered["synced"] != true {
		t.Fatalf("online delivered Receipt failed: %+v err=%v", resDelivered, err)
	}

	// 2. Store goes offline -> "loaded" receipt is buffered to offline-receipts.json.
	flaky.failReceipts.Store(true)
	resOffline, err := reg.Receipt(ctx, id.Address(), id.AgentName(), v1.Revision, "loaded")
	if err != nil || resOffline["synced"] != false {
		t.Fatalf("expected offline buffered loaded Receipt, got %+v err=%v", resOffline, err)
	}
	offlinePath := reg.offlineReceiptsPath()
	if _, err := os.Stat(offlinePath); err != nil {
		t.Fatalf("expected offline-receipts.json to exist at %s: %v", offlinePath, err)
	}

	// 3. Store comes back online -> FlushReceipts MUST NOT downgrade "delivered" to "loaded".
	flaky.failReceipts.Store(false)
	if err := reg.FlushReceipts(ctx); err != nil {
		t.Fatalf("FlushReceipts: %v", err)
	}
	if _, err := os.Stat(offlinePath); !os.IsNotExist(err) {
		t.Fatalf("expected offline-receipts.json removed after flush, stat err=%v", err)
	}

	rcps, err := reg.Receipts(ctx)
	if err != nil || len(rcps) != 1 {
		t.Fatalf("expected 1 receipt after flush, got %+v err=%v", rcps, err)
	}
	if rcps[0].Data.Status != "delivered" {
		t.Fatalf("FlushReceipts downgraded delivered -> %q!", rcps[0].Data.Status)
	}
}

func TestAntiRewindAnchorAtomicityAndReceiptConcurrency(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	keyBytes := make([]byte, 32)
	_, _ = rand.Read(keyBytes)
	id := &hmacReceiptID{addr: "sess-concurrent", agent: "alice", key: keyBytes}

	baseStore := NewFileProtocolStore(filepath.Join(root, "protocol-registry"), false)
	flaky := &toggleFailReceiptStore{Store: baseStore}

	reg, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Store:      flaky,
		Publishers: []string{"admin"},
		Identity:   id,
	})
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}

	b1 := BuiltinProtocol()
	b1.Title = "Concurrent v1"
	v1, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}
	b2 := BuiltinProtocol()
	b2.Title = "Concurrent v2"
	v2, err := reg.Publish(ctx, b2, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("Publish v2: %v", err)
	}

	// Seed anchor before starting concurrent readers.
	if _, err := reg.Current(ctx); err != nil {
		t.Fatalf("Current: %v", err)
	}

	var wg sync.WaitGroup
	var anchorNilCount atomic.Int32
	stop := make(chan struct{})

	// Keep readers active for the entire rewrite loop, even on a slow runner.
	const readerCount = 4
	var ready sync.WaitGroup
	ready.Add(readerCount)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stop)
		ready.Wait()
		for i := 0; i < 40; i++ {
			reg.mu.Lock()
			reg.writeAnchor(v2)
			reg.mu.Unlock()
		}
	}()

	// Concurrent anchor readers directly reading verified.json while writeAnchor rewrites it atomically.
	checkAnchor := func() {
		if a := reg.readAnchor(); a == nil || a.Sequence < 2 {
			anchorNilCount.Add(1)
		}
	}
	for range readerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			checkAnchor()
			ready.Done()
			for {
				select {
				case <-stop:
					return
				default:
					checkAnchor()
				}
			}
		}()
	}

	// Concurrent Current + Receipt + FlushReceipts + Receipts exercising r.mu synchronization.
	for i := 0; i < 4; i++ {
		worker := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if _, err := reg.Current(ctx); err != nil {
					t.Errorf("Current worker %d: %v", worker, err)
					return
				}
				flaky.failReceipts.Store((worker+j)%3 == 0)
				rev := v1.Revision
				status := "loaded"
				if j%2 == 1 {
					rev = v2.Revision
					status = "delivered"
				}
				if _, err := reg.Receipt(ctx, id.Address(), id.AgentName(), rev, status); err != nil {
					t.Errorf("Receipt worker %d: %v", worker, err)
					return
				}
				if j%4 == 0 {
					_ = reg.FlushReceipts(ctx)
				}
			}
		}()
	}

	wg.Wait()

	if n := anchorNilCount.Load(); n > 0 {
		t.Fatalf("observed %d truncated/unreadable anchor reads during concurrent writes!", n)
	}

	flaky.failReceipts.Store(false)
	if err := reg.FlushReceipts(ctx); err != nil {
		t.Fatalf("final FlushReceipts: %v", err)
	}
	rcps, err := reg.Receipts(ctx)
	if err != nil || len(rcps) == 0 {
		t.Fatalf("final Receipts: %+v err=%v", rcps, err)
	}
}
