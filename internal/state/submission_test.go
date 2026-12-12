package state

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Each worker opens its own state handle, as happens when a local socket
// dispatch overlaps a new process retrying the same submission.
func TestConcurrentSubmissionKeepsOneImmutableEnvelope(t *testing.T) {
	for _, backend := range []string{"file", "kv"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			rows := NewMemoryKVRows()
			open := func() OutboxStore {
				if backend == "file" {
					return NewFileState(dir).Outbox("alice")
				}
				return NewKVState(rows, "alice", nil).Outbox("alice")
			}
			const n = 16
			ready := make(chan struct{})
			var wg sync.WaitGroup
			ids := make([]string, n)
			for i := range n {
				wg.Go(func() {
					store := open()
					<-ready
					proposed := fmt.Sprintf("envelope-%d", i)
					// This existing generic WAL stores a JSON envelope tree. Validate
					// the persisted shape immediately at the deserialization boundary.
					rec, err := store.Submit(t.Context(), "request", "same message", map[string]any{"id": proposed}, nil, nil)
					if err != nil {
						t.Errorf("submit %s: %v", proposed, err)
						return
					}
					env, ok := rec["envelope"].(map[string]any)
					if !ok {
						t.Errorf("missing envelope for %s", proposed)
						return
					}
					id, ok := env["id"].(string)
					if !ok || id == "" {
						t.Errorf("invalid envelope ID for %s", proposed)
						return
					}
					ids[i] = id
				})
			}
			close(ready)
			wg.Wait()
			for _, id := range ids {
				if id != ids[0] {
					t.Fatalf("submission acquired multiple envelopes: %+v", ids)
				}
			}
			if backend == "file" {
				entries, err := os.ReadDir(filepath.Join(dir, "submissions", "alice"))
				if err != nil || len(entries) != 1 {
					t.Fatalf("expected one committed journal, got %d: %v", len(entries), err)
				}
			}
		})
	}
}

func TestSubmissionRefusesCorruptJournal(t *testing.T) {
	dir := t.TempDir()
	store := &FileOutbox{state: NewFileState(dir), agent: "alice"}
	if _, err := store.Submit(t.Context(), "req", "message", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	file, err := store.fileForKey("req")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Submit(t.Context(), "req", "other message", nil, nil, nil); err == nil {
		t.Fatal("overwrote unreadable intent")
	}
}

func TestPendingAcknowledgmentsBelongToMailbox(t *testing.T) {
	st := NewFileState(t.TempDir())
	ctx := t.Context()
	for _, agent := range []string{"alpha", "beta"} {
		ok, err := st.QueueAck(ctx, agent, "same-room-post", map[string]any{"from": agent, "reply_to": "same-room-post"})
		if !ok || err != nil {
			t.Fatalf("queue %s: %v %v", agent, ok, err)
		}
	}
	if err := st.RemoveAck(ctx, "alpha", "same-room-post"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PendingAcks(ctx, "alpha"); err != nil || len(got) != 0 {
		t.Fatalf("cleared queue: %v %v", got, err)
	}
	if got, err := st.PendingAcks(ctx, "beta"); err != nil || len(got) != 1 || got[0]["from"] != "beta" {
		t.Fatalf("crossed queues: %v %v", got, err)
	}
	if _, err := st.PendingAcks(ctx, ".."); err == nil {
		t.Fatal("accepted invalid owner")
	}
	if _, err := st.QueueAck(ctx, "default", "legacy", map[string]any{"reply_to": "legacy"}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PendingAcks(ctx, "default"); err != nil || len(got) != 0 {
		t.Fatalf("adopted unowned legacy ACKs %v %v", got, err)
	}
}
