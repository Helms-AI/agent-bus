package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type interruptedFile struct {
	*os.File
	limit int
}

func (f interruptedFile) Write(data []byte) (int, error) {
	n, err := f.File.Write(data[:f.limit])
	return n, errors.Join(err, io.ErrShortWrite)
}

func TestWiretapRecoversShortWriteWithoutRestart(t *testing.T) {
	line := []byte("{\"kind\":\"archive\",\"seq\":1}\n")
	for _, limit := range []int{7, len(line) - 1} {
		path := filepath.Join(t.TempDir(), "events.ndjson")
		tap, err := NewWiretapExtension(WiretapOptions{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		err = tap.appendFrameLocked(interruptedFile{file, limit}, line)
		if closeErr := file.Close(); closeErr != nil || !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("write error %v, close error %v", err, closeErr)
		}
		assertWiretapRetry(t, tap, path)
	}
}

func TestWiretapSeparatesUnterminatedTail(t *testing.T) {
	for _, tail := range []string{`{"kind":"archive","seq":1,`, `{"kind":"archive","seq":1}`} {
		path := filepath.Join(t.TempDir(), "events.ndjson")
		if err := os.WriteFile(path, []byte(tail), 0o600); err != nil {
			t.Fatal(err)
		}
		tap, err := NewWiretapExtension(WiretapOptions{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		if err := tap.Start(t.Context(), ExtensionContext{}); err != nil {
			t.Fatal(err)
		}
		assertWiretapRetry(t, tap, path)
	}
}

func assertWiretapRetry(t *testing.T, tap *WiretapExtension, path string) {
	t.Helper()
	for seq := uint64(1); seq <= 2; seq++ {
		if _, err := tap.OnEvent(t.Context(), BackboneEvent{Seq: &seq, Kind: "archive", Name: "sample"}, ExtensionContext{}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for _, line := range strings.Split(string(data), "\n") {
		var key wiretapRecordKey
		if json.Unmarshal([]byte(line), &key) == nil && key.Seq != nil {
			got = append(got, *key.Seq)
		}
	}
	if !slices.Equal(got, []uint64{1, 2}) || !strings.HasSuffix(string(data), "\n") {
		t.Fatalf("recovered sequences %v, want [1 2] from complete lines", got)
	}
}

type checkpointProbe struct {
	Store
	writes  []uint64
	failAt  uint64
	pauseAt int
}

func (s *checkpointProbe) SetCheckpoint(ctx context.Context, name string, seq *uint64, cursors map[string]string) (Checkpoint, error) {
	if seq != nil {
		s.writes = append(s.writes, *seq)
		if *seq == s.failAt {
			return Checkpoint{}, errors.New("checkpoint unavailable")
		}
	}
	return s.Store.SetCheckpoint(ctx, name, seq, cursors)
}

func (s *checkpointProbe) IsPaused(ctx context.Context, name string) (bool, error) {
	if s.pauseAt > 0 {
		s.pauseAt--
		if s.pauseAt == 0 {
			return true, nil
		}
	}
	return s.Store.IsPaused(ctx, name)
}

func TestWiretapPageCheckpointAndRestart(t *testing.T) {
	dir := t.TempDir()
	source := NewMemoryEventSource("test")
	for i := 1; i <= 108; i++ {
		room := "sample"
		if i == 2 || i == 50 {
			room = "filtered"
		}
		source.Append(BackboneEvent{Kind: "archive", Name: room})
	}
	run := func(failAt uint64, pauseAt int, wantWrites []uint64, wantSeq uint64, wantRecords int) {
		t.Helper()
		store := &checkpointProbe{Store: NewFileExtensionStore(dir, false), failAt: failAt, pauseAt: pauseAt}
		tap, err := NewWiretapExtension(WiretapOptions{Path: filepath.Join(dir, "events.ndjson"), Rooms: []string{"sample"}})
		if err != nil {
			t.Fatal(err)
		}
		host := NewExtensionHost(HostOptions{Store: store, EventSource: source, BatchSize: 200, PollInterval: time.Hour})
		if err := host.Register(tap); err != nil {
			t.Fatal(err)
		}
		if err := host.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer host.Close(t.Context())
		cp, err := store.GetCheckpoint(t.Context(), tap.Name())
		if err != nil || cp.Seq != wantSeq || !slices.Equal(store.writes, wantWrites) {
			t.Fatalf("checkpoint %d, attempts %v, error %v; want %d, %v", cp.Seq, store.writes, err, wantSeq, wantWrites)
		}
		rows, err := tap.ReadSink()
		if err != nil || len(rows) != wantRecords {
			t.Fatalf("sink has %d rows, want %d: %v", len(rows), wantRecords, err)
		}
		seq := 1
		for _, row := range rows {
			if seq == 2 || seq == 50 {
				seq++
			}
			if row["seq"] != float64(seq) {
				t.Fatalf("got sequence %v, want %d", row["seq"], seq)
			}
			seq++
		}
	}
	// First check the pause switch at eligibility, then before each row.
	run(0, 4, []uint64{2}, 2, 1)
	// The first full page ends at 52. A failed checkpoint must halt before 53.
	run(52, 0, []uint64{52}, 2, 50)
	// A new host recovers the appended prefix and writes no duplicates.
	run(0, 0, []uint64{52, 102, 108}, 108, 106)
}

func TestWiretapRecoveryUsesExactSequence(t *testing.T) {
	opts := WiretapOptions{Path: filepath.Join(t.TempDir(), "events.ndjson")}
	for pass := range 2 {
		if pass == 1 {
			// Fill the shared runtime cache before restarting the stream.
			var runtimeLog strings.Builder
			for i := range 4100 {
				fmt.Fprintf(&runtimeLog, "{\"kind\":\"runtime\",\"id\":\"tick-%d\"}\n", i)
			}
			f, err := os.OpenFile(opts.Path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString(runtimeLog.String())
			if err := errors.Join(err, f.Close()); err != nil {
				t.Fatal(err)
			}
		}
		tap, err := NewWiretapExtension(opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := tap.Start(t.Context(), ExtensionContext{}); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			seq := uint64(1<<53) + uint64(i)
			if _, err := tap.OnEvent(t.Context(), BackboneEvent{Seq: &seq, Kind: "archive", Name: "sample"}, ExtensionContext{}); err != nil {
				t.Fatal(err)
			}
		}
		if (pass == 0 && tap.writtenCount != 2) || (pass == 1 && tap.writtenCount != 0) {
			t.Fatalf("pass %d wrote %d rows", pass, tap.writtenCount)
		}
	}
}

func TestWiretapOtherSinksCheckpointIndividually(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.bin")
	for _, opts := range []WiretapOptions{{}, {Path: path, Format: WiretapFormatProtobuf}} {
		source := NewMemoryEventSource("test")
		for range 3 {
			source.Append(BackboneEvent{Kind: "archive", Name: "sample"})
		}
		store := &checkpointProbe{Store: NewMemoryExtensionStore()}
		tap, err := NewWiretapExtension(opts)
		if err != nil {
			t.Fatal(err)
		}
		host := NewExtensionHost(HostOptions{EventSource: source, Store: store, PollInterval: time.Hour})
		if err := host.Register(tap); err != nil {
			t.Fatal(err)
		}
		if err := host.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := host.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(store.writes, []uint64{1, 2, 3}) {
			t.Fatalf("unexpected %q checkpoints: %v", opts.Format, store.writes)
		}
	}
}
