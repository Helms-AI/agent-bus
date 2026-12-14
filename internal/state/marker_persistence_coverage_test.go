package state

import (
	"context"
	"testing"
)

type markerAction func(context.Context, string, string) (bool, error)

func TestFileMailboxMarkersPersistIndependentlyAcrossHandles(t *testing.T) {
	dir := t.TempDir()
	writer := NewFileState(dir)
	reader := NewFileState(dir)
	ctx := t.Context()
	actions := []struct {
		name     string
		set, get markerAction
	}{
		{"deferred", writer.MarkDeferred, reader.IsDeferred},
		{"announced", writer.MarkAnnounced, reader.IsAnnounced},
		{"timed-out", writer.MarkTimedOut, reader.IsTimedOut},
		{"receipted", writer.MarkReceipted, reader.IsReceipted},
	}
	const mailbox, message = "reader", "post"
	for completed, action := range actions {
		if done, err := action.get(ctx, mailbox, message); err != nil || done {
			t.Fatalf("%s marker was set by an unrelated operation: %v (%v)", action.name, done, err)
		}
		if marked, err := action.set(ctx, mailbox, message); err != nil || !marked {
			t.Fatalf("%s initial mark = %v (%v)", action.name, marked, err)
		}
		if marked, err := action.set(ctx, mailbox, message); err != nil || marked {
			t.Fatalf("%s marker did not stay idempotent: %v (%v)", action.name, marked, err)
		}
		if other, err := action.get(ctx, "other", message); err != nil || other {
			t.Fatalf("%s marker crossed mailbox scope: %v (%v)", action.name, other, err)
		}
		for _, prior := range actions[:completed+1] {
			if persisted, err := prior.get(ctx, mailbox, message); err != nil || !persisted {
				t.Fatalf("%s marker not visible across handles: %v (%v)", prior.name, persisted, err)
			}
		}
		if _, err := action.get(ctx, mailbox, ""); err == nil {
			t.Errorf("%s lookup accepted an empty message key", action.name)
		}
		if _, err := action.set(ctx, mailbox, ""); err == nil {
			t.Errorf("%s mark accepted an empty message key", action.name)
		}
	}
	if won, err := writer.Once(ctx, "review post notice"); err != nil || !won {
		t.Fatalf("first notice claim = %v (%v)", won, err)
	}
	if won, err := reader.Once(ctx, "review post notice"); err != nil || won {
		t.Fatalf("once marker did not survive a separate handle: %v (%v)", won, err)
	}
	if won, err := reader.Once(ctx, "another notice"); err != nil || !won {
		t.Fatalf("unrelated notice was deduplicated: %v (%v)", won, err)
	}
}
