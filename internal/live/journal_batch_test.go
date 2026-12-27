package live

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestFileJournalRecordBatchSingleSyncAndCrashRecovery(t *testing.T) {
	root := t.TempDir()
	j, err := OpenFileJournal(root, "batch-pass")
	if err != nil {
		t.Fatal(err)
	}
	var syncs atomic.Int64
	origSync := j.syncFn
	j.syncFn = func() error {
		syncs.Add(1)
		return origSync()
	}

	ids := make([]string, 50)
	for i := range ids {
		ids[i] = fmt.Sprintf("msg-%03d", i+1)
	}
	positions, err := j.RecordBatch(context.Background(), ids)
	if err != nil {
		t.Fatalf("RecordBatch: %v", err)
	}
	if syncs.Load() != 1 {
		t.Fatalf("expected exactly 1 fsync for 50-message batch, got %d", syncs.Load())
	}
	if len(positions) != 50 {
		t.Fatalf("expected 50 positions, got %d", len(positions))
	}
	for i, id := range ids {
		want := uint64(i + 1)
		if positions[id] != want {
			t.Fatalf("id %s: got position %d, want %d", id, positions[id], want)
		}
		if !j.Delivered(id) {
			t.Fatalf("id %s not marked delivered", id)
		}
	}
	if j.Latest() != 50 {
		t.Fatalf("Latest() = %d, want 50", j.Latest())
	}

	// Re-recording the same IDs must perform 0 additional fsyncs.
	positions2, err := j.RecordBatch(context.Background(), ids)
	if err != nil {
		t.Fatalf("RecordBatch replay: %v", err)
	}
	if syncs.Load() != 1 {
		t.Fatalf("expected 0 extra fsyncs for duplicate batch, got total %d", syncs.Load())
	}
	if positions2[ids[49]] != 50 {
		t.Fatalf("duplicate batch position changed: %d", positions2[ids[49]])
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate crash leaving a truncated trailing line.
	path := filepath.Join(root, "live", "journal", "batch-pass.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"n":51,"id":"half-writ`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// Reopen must recover all 50 committed entries and continue cleanly at 51.
	reopened, err := OpenFileJournal(root, "batch-pass")
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer reopened.Close()
	if reopened.Latest() != 50 {
		t.Fatalf("reopened Latest() = %d, want 50", reopened.Latest())
	}
	next, err := reopened.RecordBatch(context.Background(), []string{"msg-051"})
	if err != nil {
		t.Fatalf("RecordBatch after recovery: %v", err)
	}
	if next["msg-051"] != 51 {
		t.Fatalf("next position = %d, want 51", next["msg-051"])
	}
}
