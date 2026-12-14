package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompactionUsesTransportTimeAndPreservesLiveLocalState(t *testing.T) {
	root := t.TempDir()
	inbox := filepath.Join(root, "local", "agents", "reader", "inbox")
	for _, path := range []string{filepath.Join(inbox, ".ids"), filepath.Join(root, "records", "pending"),
		filepath.Join(root, "records", "failed"), filepath.Join(root, "records", "done"),
		filepath.Join(root, "local", "agents", ".private", "inbox")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -45)
	stale := filepath.Join(inbox, seqFilename(1))
	fallback := filepath.Join(inbox, seqFilename(2))
	recent := filepath.Join(inbox, seqFilename(3))
	marker := filepath.Join(inbox, ".ids", "old")
	pending := filepath.Join(root, "records", "pending", "work.json")
	failed := filepath.Join(root, "records", "failed", "work.json")
	hidden := filepath.Join(root, "records", "done", ".checkpoint")
	ignored := filepath.Join(root, "local", "agents", ".private", "inbox", seqFilename(1))
	writeStateFixture(t, stale, `{"envelope":{"id":"old","ts":"invalid"},"transport":{"sent_at":"`+old.Format(time.RFC3339Nano)+`"}}`)
	writeStateFixture(t, recent, `{"envelope":{"id":"fresh","ts":"`+now.Format(time.RFC3339Nano)+`"},"transport":{"sent_at":"`+old.Format(time.RFC3339Nano)+`"}}`)
	for _, path := range []string{fallback, marker, pending, failed, hidden, ignored} {
		writeStateFixture(t, path, "invalid JSON")
	}
	for _, path := range []string{fallback, recent, pending, failed, hidden, ignored} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	result, err := CompactRoot(CompactOptions{Root: root, Now: func() time.Time { return now }})
	if err != nil || result.Days != 30 || result.MessagesDeleted != 2 || result.StateDeleted != 1 || result.Mailboxes != 1 {
		t.Fatalf("compaction did not respect time precedence and the default retention: %+v (%v)", result, err)
	}
	for _, path := range []string{stale, fallback, marker, failed} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expired artifact survived: %s (%v)", path, err)
		}
	}
	for _, path := range []string{recent, pending, hidden, ignored} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("live or protected artifact missing: %s (%v)", path, err)
		}
	}
	if got := MailLogBounds(inbox); got != (MailBounds{First: 3, Last: 3}) {
		t.Fatalf("compaction left stale mailbox bounds %+v", got)
	}
}
