package protocol

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestCorruptStagedActivationCannotResumeButCanBeAborted(t *testing.T) {
	ctx := t.Context()
	broken := filepath.Join(t.TempDir(), "registry")
	store := NewFileProtocolStore(broken, false, "fixture")
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: store})
	opts := PublishOptions{Actor: "publisher"}
	// Model an interrupted import whose staging file is present but cannot be verified.
	if created, err := store.Create(ctx, stageKey(1, 0), map[string]any{"activation": map[string]any{}}); !created || err != nil {
		t.Fatalf("fixture staging record = %v, %v", created, err)
	}
	if _, err := r.Staged(ctx); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("registry reported corrupted stage as usable: %v", err)
	}
	raw, err := r.StagedProof(ctx)
	if err != nil || raw == nil {
		t.Fatalf("diagnostic stage proof unavailable: %+v, %v", raw, err)
	}
	if _, err := r.Resume(ctx, opts); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("resume promoted invalid stage: %v", err)
	}
	if cur, err := r.Current(ctx); err != nil || cur.Sequence != 0 {
		t.Fatalf("failed resume changed active revision: %+v, %v", cur, err)
	}
	if _, err := r.AbortStage(ctx, opts); err != nil {
		t.Fatal(err)
	}
	published, err := r.Publish(ctx, BuiltinProtocol(), opts)
	if err != nil || published.Sequence != 1 || published.Attempt != 1 {
		t.Fatalf("next valid attempt = %+v, %v", published, err)
	}

	// The loaded verified revision now anchors the log. A missing record must
	// produce an error through every reader rather than returning genesis.
	_, active := store.keyToPath("versions." + SeqStr(1))
	if err := os.Remove(active); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Versions(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("history did not reject missing verified revision: %v", err)
	}
	if _, err := r.Get(ctx, published.Revision); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("lookup ignored verified anchor: %v", err)
	}
	if _, err := r.StagedProof(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("stage proof ignored verified anchor: %v", err)
	}
	if _, err := r.Staged(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("staged ignored verified anchor: %v", err)
	}
	if _, err := r.Receipts(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("receipt listing accepted stale verification context: %v", err)
	}
	rt := OpenRuntime(r, "reader")
	if _, err := rt.Reload(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("runtime reloaded despite verified anchor: %v", err)
	}
	if _, err := rt.ReadyForWork(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("runtime reported readiness on regressed chain: %v", err)
	}
	if _, err := rt.Routes(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("runtime route projection suppressed verification failure: %v", err)
	}
}

func TestProtocolStageInspectionPropagatesStoreReadErrors(t *testing.T) {
	ctx := t.Context()
	fault := errors.New("staging storage unavailable")
	store := &protocolFaultStore{Store: NewMemoryProtocolStore(nil), readKey: abortKey(1, 0), failure: fault}
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: store})
	if _, err := r.Staged(ctx); !errors.Is(err, fault) {
		t.Fatalf("stage inspection swallowed abort lookup failure: %v", err)
	}
	if _, err := r.StagedProof(ctx); !errors.Is(err, fault) {
		t.Fatalf("raw stage inspection swallowed abort lookup failure: %v", err)
	}
}
