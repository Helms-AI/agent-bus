package extensions

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestSupervisorCoverageStoreContracts(t *testing.T) {
	ctx := t.Context()
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 1, 123000000, time.UTC) }
	kv, err := NewKVExtensionStore(ctx, KVStoreOptions{Rows: state.NewMemoryKVRows(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		store Store
	}{
		{"memory", NewMemoryExtensionStore(now)},
		{"file", NewFileExtensionStore(t.TempDir(), false, now)},
		{"kv", kv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.store
			defer func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			}()
			h, err := s.Health(ctx)
			if err != nil || h["ok"] != true || h["type"] != tc.name {
				t.Fatalf("health=%v err=%v", h, err)
			}
			cp, err := s.GetCheckpoint(ctx, "bridge")
			if err != nil || cp.Seq != 0 || cp.Cursors == nil {
				t.Fatalf("initial checkpoint=%+v err=%v", cp, err)
			}
			seq := uint64(9)
			cp, err = s.SetCheckpoint(ctx, "bridge", &seq, map[string]string{"a": "one"})
			if err != nil || cp.UpdatedAt == nil || *cp.UpdatedAt != "2026-01-01T00:00:01.123Z" {
				t.Fatalf("timestamp=%v err=%v", cp, err)
			}
			cp.Cursors["a"] = "edited"
			if _, err = s.SetCheckpoint(ctx, "bridge", nil, map[string]string{"b": "two"}); err != nil {
				t.Fatal(err)
			}
			cp, err = s.GetCheckpoint(ctx, "bridge")
			if err != nil || cp.Seq != seq || !maps.Equal(cp.Cursors, map[string]string{"a": "one", "b": "two"}) {
				t.Fatalf("merged=%+v err=%v", cp, err)
			}

			for _, step := range []struct {
				name            string
				pause, expected bool
			}{
				{"ALL", true, true}, {"bridge", true, true}, {"ALL", false, true}, {"bridge", false, false},
			} {
				if err := s.SetPaused(ctx, step.name, step.pause); err != nil {
					t.Fatal(err)
				}
				if paused, err := s.IsPaused(ctx, "bridge"); err != nil || paused != step.expected {
					t.Fatalf("after %+v paused=%t err=%v", step, paused, err)
				}
			}
			for range 2 {
				if err := s.MarkInboundSeen(ctx, "bridge", "event:a"); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"bridge", "other"} {
				if seen, err := s.HasInboundSeen(ctx, name, "event:a"); err != nil || seen != (name == "bridge") {
					t.Fatalf("seen for %s=%v err=%v", name, seen, err)
				}
			}

			first := DeadLetterRecord{ID: "seq-9", Seq: &seq, Attempts: 1}
			second := DeadLetterRecord{ID: "seq-10", Attempts: 1}
			for _, rec := range []DeadLetterRecord{first, second, {ID: first.ID, Seq: &seq, Attempts: 2}} {
				if _, err := s.AddDeadLetter(ctx, "bridge", rec); err != nil {
					t.Fatal(err)
				}
			}
			if list, err := s.ListDeadLetters(ctx, "bridge", 1); err != nil || len(list) != 1 || list[0].ID != first.ID || list[0].Attempts != 2 {
				t.Fatalf("limited=%v err=%v", list, err)
			}
			for _, want := range []bool{true, false} {
				if removed, err := s.RemoveDeadLetter(ctx, "bridge", "9"); err != nil || removed != want {
					t.Fatalf("remove=%v err=%v", removed, err)
				}
			}
			if count, err := s.ClearDeadLetters(ctx, "bridge"); err != nil || count != 1 {
				t.Fatalf("purged=%d err=%v", count, err)
			}
			if list, err := s.ListDeadLetters(ctx, "bridge", 0); err != nil || len(list) != 0 {
				t.Fatalf("after purge=%v err=%v", list, err)
			}

			const invalid = "bad name"
			_, cpErr := s.GetCheckpoint(ctx, invalid)
			_, pauseErr := s.IsPaused(ctx, invalid)
			_, seenErr := s.HasInboundSeen(ctx, invalid, "event")
			_, listErr := s.ListDeadLetters(ctx, invalid, 0)
			if cpErr == nil || pauseErr == nil || seenErr == nil || listErr == nil {
				t.Fatal("invalid name accepted on read")
			}
			checkSupervisorStoreRejectsWrites(t, s, invalid)
		})
	}
}

func checkSupervisorStoreRejectsWrites(t *testing.T, s Store, name string) {
	t.Helper()
	ctx := t.Context()
	_, cp := s.SetCheckpoint(ctx, name, nil, nil)
	_, add := s.AddDeadLetter(ctx, name, DeadLetterRecord{ID: "example"})
	_, remove := s.RemoveDeadLetter(ctx, name, "example")
	_, clear := s.ClearDeadLetters(ctx, name)
	for action, err := range map[string]error{"checkpoint": cp, "add": add, "remove": remove, "clear": clear, "pause": s.SetPaused(ctx, name, true), "seen": s.MarkInboundSeen(ctx, name, "example")} {
		if err == nil {
			t.Errorf("%s accepted write to %q", action, name)
		}
	}
}

func TestSupervisorCoverageStoreRecovery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	checkSupervisorStoreRejectsWrites(t, NewFileExtensionStore(root, true), "example")
	s := NewFileExtensionStore(root, false)
	if err := s.SetPaused(ctx, "example", false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{s.cpFile("example"), s.dlqFile("example")} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if cp, err := s.GetCheckpoint(ctx, "example"); err != nil || cp.Cursors == nil || cp.Seq != 0 {
		t.Fatalf("bad checkpoint fallback=%v %v", cp, err)
	}
	if list, err := s.ListDeadLetters(ctx, "example", 0); err != nil || len(list) != 0 {
		t.Fatalf("bad list fallback=%v %v", list, err)
	}
	if err := os.WriteFile(s.cpFile("example"), []byte(`{"seq":11}`), 0600); err != nil {
		t.Fatal(err)
	}
	if cp, err := s.GetCheckpoint(ctx, "example"); err != nil || cp.Cursors == nil || cp.Seq != 11 {
		t.Fatalf("legacy checkpoint=%v %v", cp, err)
	}
	// A directory occupying a file destination forces a failed rename. The temporary file must disappear.
	dest := s.cpFile("busy")
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCheckpoint(ctx, "busy", nil, nil); err == nil {
		t.Fatal("expected rename error")
	}
	if tmp, err := filepath.Glob(dest + ".*.tmp"); err != nil || len(tmp) != 0 {
		t.Fatalf("leftover files=%v err=%v", tmp, err)
	}
	blocked := NewFileExtensionStore(s.cpFile("example"), false)
	if _, err := blocked.AddDeadLetter(ctx, "example", DeadLetterRecord{ID: "job"}); err == nil {
		t.Fatal("DLQ write unexpectedly succeeded")
	}
	if err := blocked.MarkInboundSeen(ctx, "example", "job"); err == nil {
		t.Fatal("inbound marker unexpectedly succeeded")
	}
}

func TestSupervisorCoverageStoreRows(t *testing.T) {
	ctx := t.Context()
	rows := state.NewMemoryKVRows()
	for _, opts := range []KVStoreOptions{{Bucket: "invalid name"}, {Prefix: "invalid name"}} {
		if _, err := NewKVExtensionStore(ctx, opts); err == nil {
			t.Fatal("invalid KV configuration accepted")
		}
	}
	readOnly, err := NewKVExtensionStore(ctx, KVStoreOptions{Rows: rows, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	checkSupervisorStoreRejectsWrites(t, readOnly, "example")
	s, err := NewKVExtensionStore(ctx, KVStoreOptions{Rows: rows, DLQRows: state.NewMemoryKVRows(), Prefix: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.Set(ctx, s.cpKey("example"), Checkpoint{Seq: 8}); err != nil {
		t.Fatal(err)
	}
	if cp, err := s.GetCheckpoint(ctx, "example"); err != nil || cp.Cursors == nil || cp.Seq != 8 {
		t.Fatalf("legacy checkpoint=%+v %v", cp, err)
	}
	if cp, err := s.SetCheckpoint(ctx, "example", nil, map[string]string{"a": "first"}); err != nil || cp.Seq != 8 || cp.Cursors["a"] != "first" {
		t.Fatalf("updated=%+v %v", cp, err)
	}
	for _, id := range []string{"plain", "seq-18446744073709551616"} {
		if _, err := s.AddDeadLetter(ctx, "example", DeadLetterRecord{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.dlqRows.Set(ctx, s.dlqKey("example", "missing"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.dlqRows.Set(ctx, s.dlqKey("example", "malformed"), "broken"); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ListDeadLetters(ctx, "example", 0); err != nil || len(list) != 2 {
		t.Fatalf("valid list=%v err=%v", list, err)
	}
	if ok, err := s.RemoveDeadLetter(ctx, "example", "plain"); err != nil || !ok {
		t.Fatalf("remove=%v err=%v", ok, err)
	}
	if keys, err := rows.List(ctx, "test.dlq."); err != nil || len(keys) != 0 {
		t.Fatalf("DLQ in checkpoint bucket=%v err=%v", keys, err)
	}
}

func TestSupervisorCoverageStoreJetStreamOwnership(t *testing.T) {
	ctx := t.Context()
	server, js := startSupervisorTestNats(t)
	cfg := natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "suptest", Bucket: "bridge", Provision: true}
	s, err := NewKVExtensionStore(ctx, KVStoreOptions{ClientConfig: cfg, DLQBucket: "letters"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil || !s.client.Conn.IsClosed() {
		t.Fatalf("owned client still open, err=%v", err)
	}
	if _, err := s.GetCheckpoint(ctx, "example"); err == nil {
		t.Fatal("closed checkpoint read succeeded")
	}
	if _, err := s.AddDeadLetter(ctx, "example", DeadLetterRecord{ID: "job"}); err == nil {
		t.Fatal("closed store accepted write")
	}
	_, listErr := s.ListDeadLetters(ctx, "example", 0)
	_, removeErr := s.RemoveDeadLetter(ctx, "example", "job")
	_, clearErr := s.ClearDeadLetters(ctx, "example")
	if listErr == nil || removeErr == nil || clearErr == nil {
		t.Fatalf("closed store expected failures, got %v", errors.Join(listErr, removeErr, clearErr))
	}
	for _, opts := range []KVStoreOptions{
		{ClientConfig: cfg, DLQBucket: "bad bucket"},
		{ClientConfig: cfg, ReadOnly: true, Bucket: "missing"},
		{ClientConfig: cfg, ReadOnly: true, DLQBucket: "missing"},
	} {
		if opened, err := NewKVExtensionStore(ctx, opts); err == nil {
			_ = opened.Close()
			t.Fatal("unexpected store open")
		}
	}
	for _, opts := range []KVStoreOptions{
		{ClientConfig: cfg, Client: js, DLQBucket: "bad bucket"},
		{ClientConfig: cfg, Client: js, ReadOnly: true, Bucket: "missing"},
		{ClientConfig: cfg, Client: js, ReadOnly: true, DLQBucket: "missing"},
	} {
		if opened, err := NewKVExtensionStore(ctx, opts); err == nil {
			_ = opened.Close()
			t.Fatal("unexpected borrowed store open")
		}
		if js.Conn.IsClosed() {
			t.Fatal("open failure closed borrowed connection")
		}
	}
	if opened, err := NewKVExtensionStore(ctx, KVStoreOptions{ClientConfig: natsutil.ClientConfig{Servers: []string{"nats://127.0.0.1:invalid"}}}); err == nil {
		_ = opened.Close()
		t.Fatal("invalid server accepted")
	}
	borrowed, err := NewKVExtensionStore(ctx, KVStoreOptions{ClientConfig: cfg, Client: js, DLQBucket: cfg.Bucket})
	if err != nil {
		t.Fatal(err)
	}
	if err := borrowed.Close(); err != nil || js.Conn.IsClosed() {
		t.Fatalf("borrowed client lost, err=%v", err)
	}
}
