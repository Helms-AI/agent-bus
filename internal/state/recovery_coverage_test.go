package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func writeStateFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodeMailFixture(t *testing.T, raw string) MailEntry {
	t.Helper()
	var entry MailEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Data == nil {
		t.Fatal("fixture lacks a data object")
	}
	return entry
}

func TestMailLogCrashRecoveryRestoresDeduplication(t *testing.T) {
	dir := t.TempDir()
	writeStateFixture(t, filepath.Join(dir, ".index.json"), `{"first":1,"last":1}`)
	writeStateFixture(t, filepath.Join(dir, seqFilename(1)), `{"id":"first"}`)
	writeStateFixture(t, filepath.Join(dir, seqFilename(2)), `{"id":"recovered"}`)
	writeStateFixture(t, filepath.Join(dir, ".intent.json"), `{"seq":2,"id":"recovered"}`)
	fixture := decodeMailFixture(t, `{"data":{"id":"next"}}`)
	if appended, err := AppendMail(dir, fixture.Data, "recovered"); err != nil || appended {
		t.Fatalf("crash retry was not deduplicated: %v (%v)", appended, err)
	}
	if bounds := MailLogBounds(dir); bounds != (MailBounds{First: 1, Last: 2}) {
		t.Fatalf("journal recovery did not persist bounds: %+v", bounds)
	}
	if _, err := os.Stat(filepath.Join(dir, ".intent.json")); !os.IsNotExist(err) {
		t.Fatalf("reconciled intent still exists: %v", err)
	}
	writeStateFixture(t, filepath.Join(dir, ".index.json"), `{"first":1,"last":1}`)
	writeStateFixture(t, filepath.Join(dir, ".intent.json"), `{"seq":9,"id":"uncommitted"}`)
	if appended, err := AppendMail(dir, fixture.Data, "uncommitted"); err != nil || !appended {
		t.Fatalf("uncommitted entry blocked a retry: %v (%v)", appended, err)
	}
	entries, err := ReadMailSince(dir, 1)
	if err != nil || len(entries) != 2 || entries[0].Seq != 2 || entries[0].Data["id"] != "recovered" ||
		entries[1].Seq != 3 || entries[1].Data["id"] != "next" {
		t.Fatalf("stale index overwrote an existing message: %+v (%v)", entries, err)
	}
}

func TestMailLogIgnoresMalformedFilesAndSurfacesStorageFailures(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	if entries, err := ReadMailSince(missing, 0); err != nil || len(entries) != 0 {
		t.Fatalf("missing mailbox = %v (%v)", entries, err)
	}
	writeStateFixture(t, filepath.Join(dir, ".index.json"), "invalid JSON")
	writeStateFixture(t, filepath.Join(dir, "00000000000x.json"), `{"id":"noise"}`)
	writeStateFixture(t, filepath.Join(dir, "000000000000.json"), `{"id":"zero"}`)
	writeStateFixture(t, filepath.Join(dir, seqFilename(1)), "invalid JSON")
	if err := os.Mkdir(filepath.Join(dir, seqFilename(2)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(missing, filepath.Join(dir, seqFilename(3))); err != nil {
		t.Fatal(err)
	}
	fixture := decodeMailFixture(t, `{"data":{"id":"valid"}}`)
	if appended, err := AppendMail(dir, fixture.Data, ""); err != nil || !appended {
		t.Fatalf("valid mail after unreadable entries = %v (%v)", appended, err)
	}
	if entries, err := ReadMailSince(dir, 0); err != nil || len(entries) != 1 || entries[0].Seq != 4 {
		t.Fatalf("malformed records were not skipped: %+v (%v)", entries, err)
	}

	file := filepath.Join(dir, "regular-file")
	writeStateFixture(t, file, "not a directory")
	if _, err := ReadMailSince(file, 0); err == nil {
		t.Fatal("file mailbox did not report a scan error")
	}
	if appended, err := AppendMail(file, fixture.Data, "valid"); err == nil || appended {
		t.Fatalf("write through a regular file appeared successful: %v (%v)", appended, err)
	}
	for _, block := range []string{".intent.json", seqFilename(1) + ".tmp"} {
		t.Run(block, func(t *testing.T) {
			blocked := t.TempDir()
			if err := os.Mkdir(filepath.Join(blocked, block), 0o700); err != nil {
				t.Fatal(err)
			}
			if appended, err := AppendMail(blocked, fixture.Data, "first"); err == nil || appended {
				t.Fatalf("blocked staged write appeared successful: %v (%v)", appended, err)
			}
			if entries, err := ReadMailSince(blocked, 0); err != nil || len(entries) != 0 {
				t.Fatalf("failed append left readable mail: %+v (%v)", entries, err)
			}
		})
	}
}

func TestMailboxStatePauseAndRoomRoundTrip(t *testing.T) {
	then := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return then }
	for _, tc := range []struct {
		name  string
		store Store
	}{
		{"file", NewFileState(t.TempDir(), clock)},
		{"kv", NewKVState(NewMemoryKVRows(), "reader", NewFileState(t.TempDir()), clock)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store := t.Context(), tc.store
			t.Cleanup(func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := store.SetPaused(ctx, "local", true, "maintenance", "operator"); err != nil {
				t.Fatal(err)
			}
			if err := store.SetPaused(ctx, "ALL", true); err != nil {
				t.Fatal(err)
			}
			if paused, err := store.IsPaused(ctx, "other"); err != nil || !paused {
				t.Fatalf("global pause was not inherited: %v (%v)", paused, err)
			}
			details := PausedDetails(ctx, store)
			if len(details) != 2 || details["local"].Reason != "maintenance" || details["local"].PausedBy != "operator" {
				t.Fatalf("pause metadata = %+v", details)
			}
			if err := store.SetPaused(ctx, "ALL", false); err != nil {
				t.Fatal(err)
			}
			if paused, err := store.IsPaused(ctx, "other"); err != nil || paused {
				t.Fatalf("unrelated adapter remained paused: %v (%v)", paused, err)
			}

			room := decodeMailFixture(t, `{"data":{"name":"review","state":"open","adapters":{"local":{"private":true}}}}`)
			if err := store.PutRoom(ctx, room.Data); err != nil {
				t.Fatal(err)
			}
			patch := decodeMailFixture(t, `{"data":{"state":"archived","subject":"review notes"}}`)
			merged, err := store.MergeRoom(ctx, "review", patch.Data)
			if err != nil || merged["state"] != "archived" || merged["name"] != "review" || merged["adapters"] == nil {
				t.Fatalf("room merge lost existing metadata: %+v (%v)", merged, err)
			}
			if rooms, err := store.ListRooms(ctx, "open"); err != nil || len(rooms) != 0 {
				t.Fatalf("archived room leaked into open list: %+v (%v)", rooms, err)
			}
			if rooms, err := store.ListRooms(ctx); err != nil || len(rooms) != 1 || rooms[0]["subject"] != "review notes" {
				t.Fatalf("room list lost merged values: %+v (%v)", rooms, err)
			}
			if err := store.TouchRoom(ctx, "review"); err != nil {
				t.Fatal(err)
			}
			if timestamp, err := store.LastActivity(ctx, "review"); err != nil || timestamp != "2026-01-02T03:04:05.000Z" {
				t.Fatalf("room activity = %q (%v)", timestamp, err)
			}
			if err := store.DeleteRoom(ctx, "review"); err != nil {
				t.Fatal(err)
			}
			if deleted, err := store.GetRoom(ctx, "review"); err != nil || deleted != nil {
				t.Fatalf("deleted room remains visible: %+v (%v)", deleted, err)
			}
			if err := store.SetEnrollPending(ctx, "reader", true); err != nil {
				t.Fatal(err)
			}
			if pending, err := store.HasEnrollPending(ctx, "reader"); err != nil || !pending {
				t.Fatalf("enrollment marker = %v (%v)", pending, err)
			}
			if err := store.SetEnrollPending(ctx, "reader", false); err != nil {
				t.Fatal(err)
			}
			if pending, err := store.HasEnrollPending(ctx, "reader"); err != nil || pending {
				t.Fatalf("cleared enrollment marker = %v (%v)", pending, err)
			}
			if health, err := store.Health(ctx); err != nil || health["ok"] != true {
				t.Fatalf("healthy mailbox reported %+v (%v)", health, err)
			}
		})
	}
}

func TestKVStateDispositionFlagsStayMailboxScoped(t *testing.T) {
	state := NewKVState(NewMemoryKVRows(), "reader", nil)
	ctx := t.Context()
	if marked, err := state.MarkDeferred(ctx, "reader", "fixture"); err != nil || !marked {
		t.Fatalf("mark deferred = %v (%v)", marked, err)
	}
	if deferred, err := state.IsDeferred(ctx, "reader", "fixture"); err != nil || !deferred {
		t.Fatalf("deferred flag = %v (%v)", deferred, err)
	}
	if timedOut, err := state.IsTimedOut(ctx, "reader", "fixture"); err != nil || timedOut {
		t.Fatalf("deferral contaminated timeout flag: %v (%v)", timedOut, err)
	}
	if _, err := state.IsDeferred(ctx, "another-reader", "fixture"); !buserr.HasCode(err, "mailbox_identity") {
		t.Fatalf("another mailbox could inspect deferral: %v", err)
	}
	if _, err := state.IsTimedOut(ctx, "another-reader", "fixture"); !buserr.HasCode(err, "mailbox_identity") {
		t.Fatalf("another mailbox could inspect timeout: %v", err)
	}
}
