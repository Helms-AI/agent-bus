package extensions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// Start a private in-process JetStream server with an optional retention limit.
func liveStream(t testing.TB, maxMsgs int64) (*natsutil.JSClient, *NatsEventSource) {
	t.Helper()
	url, stop := startExtTestNats(t)
	t.Cleanup(stop)
	cfg := natsutil.ClientConfig{Servers: []string{url}, Namespace: "livetap"}
	client, err := natsutil.OpenJetStream(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	src := NewNatsEventSource(NatsEventSourceOptions{Config: cfg})
	t.Cleanup(func() { _ = src.Close() })
	_, err = client.JS.AddStream(&nats.StreamConfig{
		Name: src.paths.Stream, Subjects: []string{src.paths.Events},
		Storage: nats.MemoryStorage, MaxMsgs: maxMsgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client, src
}

func TestReadAfterRetainedAndSparseHistory(t *testing.T) {
	client, src := liveStream(t, 8)
	for range 12 {
		if _, err := client.JS.Publish(src.paths.Events, []byte(`{"kind":"archive","name":"sample"}`)); err != nil {
			t.Fatal(err)
		}
	}
	// The retained prefix starts at 5. A second gap exceeds a whole page.
	for seq := uint64(6); seq <= 9; seq++ {
		if err := client.JS.DeleteMsg(src.paths.Stream, seq); err != nil {
			t.Fatal(err)
		}
	}
	cursor := uint64(0)
	for _, want := range [][]uint64{{5, 10}, {11, 12}, {}} {
		page, err := src.ReadAfter(t.Context(), cursor, 2)
		if err != nil || len(page) != len(want) {
			t.Fatalf("after %d got %d events (%v), want %v", cursor, len(page), err, want)
		}
		for i, seq := range want {
			if page[i].Seq == nil || *page[i].Seq != seq || page[i].Cursor != natsutil.CursorFor(seq) {
				t.Fatalf("got cursor %q, want sequence %d", page[i].Cursor, seq)
			}
			cursor = seq
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := src.ReadAfter(ctx, 0, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read returned %v", err)
	}
}

// Hold the first live read, allowing a burst to queue while the pump is busy.
type observedTail struct {
	EventSource
	reads   atomic.Int64
	entered chan struct{}
	resume  chan struct{}
}

func (s *observedTail) ReadAfter(ctx context.Context, after uint64, limit int) ([]BackboneEvent, error) {
	if s.reads.Add(1) == 2 && s.entered != nil {
		close(s.entered)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.resume:
		}
	}
	return s.EventSource.ReadAfter(ctx, after, limit)
}

func TestHostCoalescesBurstAndDrainsPastTickBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := NewMemoryEventSource("test")
		src := &observedTail{EventSource: stream, entered: make(chan struct{}), resume: make(chan struct{})}
		host := NewExtensionHost(HostOptions{EventSource: src, BatchSize: 10, MaxEventsPerTick: 20, PollInterval: time.Hour})
		tap, err := NewFakeExtension(FakeOptions{Name: "tap", Mode: ModeTap})
		if err != nil {
			t.Fatal(err)
		}
		if err := host.Register(tap); err != nil {
			t.Fatal(err)
		}
		if err := host.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer host.Close(t.Context())
		stream.Append(BackboneEvent{Kind: "archive", Name: "first"})
		<-src.entered
		for range 100 {
			stream.Append(BackboneEvent{Kind: "archive", Name: "next"})
		}
		close(src.resume)
		synctest.Wait()
		if len(tap.Events) != 101 {
			t.Fatalf("got %d events before the next poll", len(tap.Events))
		}
		for i, ev := range tap.Events {
			if ev.Seq == nil || *ev.Seq != uint64(i+1) {
				t.Fatalf("out of order at event %d", i+1)
			}
		}
		// One initial read, ten full pages and one final partial page.
		if reads := src.reads.Load(); reads != 12 {
			t.Fatalf("got %d reads, want 12", reads)
		}
	})
}

func TestHostStopCancelsPendingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := NewMemoryEventSource("test")
		src := &observedTail{EventSource: stream, entered: make(chan struct{})}
		host := NewExtensionHost(HostOptions{EventSource: src})
		tap, err := NewWiretapExtension(WiretapOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := host.Register(tap); err != nil {
			t.Fatal(err)
		}
		if err := host.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		stream.Append(BackboneEvent{Kind: "archive", Name: "first"})
		<-src.entered
		stream.Append(BackboneEvent{Kind: "archive", Name: "queued"})
		if err := host.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		stream.Append(BackboneEvent{Kind: "archive", Name: "after"})
		synctest.Wait()
		if src.reads.Load() != 2 || tap.writtenCount != 0 {
			t.Fatal("stopped host read or delivered a pending event")
		}
	})
}

func TestHostRetriesSoleWiretapAfterStartupFailure(t *testing.T) {
	for _, trigger := range []string{"poll", "wake"} {
		t.Run(trigger, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.ndjson")
			// An empty directory at the sink path makes startup recovery fail.
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				stream := NewMemoryEventSource("test")
				stream.Append(BackboneEvent{Kind: "archive", Name: "queued"})
				host := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Second})
				tap, err := NewWiretapExtension(WiretapOptions{Path: path})
				if err != nil {
					t.Fatal(err)
				}
				if err := host.Register(tap); err != nil {
					t.Fatal(err)
				}
				if err := host.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer host.Close(t.Context())
				if started, failed := host.StartSummary(); len(started) != 0 || failed[tap.Name()] == "" {
					t.Fatalf("missing startup fault: %v, %v", started, failed)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				want := 1
				if trigger == "wake" {
					stream.Append(BackboneEvent{Kind: "archive", Name: "live"})
					want++
				} else {
					time.Sleep(1100 * time.Millisecond)
				}
				synctest.Wait()
				if started, failed := host.StartSummary(); len(started) != 1 || len(failed) != 0 {
					t.Fatalf("sole tap did not recover: %v, %v", started, failed)
				}
				rows, err := tap.ReadSink()
				if err != nil || len(rows) != want || rows[0]["name"] != "queued" {
					t.Fatalf("unexpected backlog %v, error %v", rows, err)
				}
			})
		})
	}
}

// Each iteration measures a burst from publish to durable wiretap checkpoint.
// Sampling checkpoints once per millisecond includes file I/O on both sides.
func BenchmarkJetStreamWiretapBurst(b *testing.B) {
	const posts = 500
	client, stream := liveStream(b, -1)
	src := &observedTail{EventSource: stream}
	dir := b.TempDir()
	store := NewFileExtensionStore(dir, false)
	host := NewExtensionHost(HostOptions{EventSource: src, Store: store, PollInterval: 10 * time.Second})
	tap, err := NewWiretapExtension(WiretapOptions{Path: filepath.Join(dir, "events.ndjson")})
	if err != nil {
		b.Fatal(err)
	}
	if err := host.Register(tap); err != nil {
		b.Fatal(err)
	}
	if err := host.Start(b.Context()); err != nil {
		b.Fatal(err)
	}
	defer host.Close(b.Context())
	idle := runtime.NumGoroutine()
	peak := idle
	var total uint64
	var p95 time.Duration
	b.ReportAllocs()
	for b.Loop() {
		start := time.Now()
		for i := range posts {
			id := total + uint64(i)
			raw := []byte(fmt.Sprintf(`{"kind":"post","envelope":{"id":"entry-%d","from":"source","to":"target","marker":"PROGRESS","subject":"Live transport","body":"The synthetic stream is readable."}}`, id))
			if err := client.Conn.Publish(stream.paths.Events, raw); err != nil {
				b.Fatal(err)
			}
		}
		if err := client.Conn.FlushTimeout(time.Second); err != nil {
			b.Fatal(err)
		}
		var measured bool
		for {
			peak = max(peak, runtime.NumGoroutine())
			cp, err := store.GetCheckpoint(b.Context(), tap.Name())
			if err != nil {
				b.Fatal(err)
			}
			elapsed := time.Since(start)
			if !measured && cp.Seq >= total+posts*95/100 {
				p95 += elapsed
				measured = true
			}
			if cp.Seq >= total+posts {
				break
			}
			if elapsed > 30*time.Second {
				b.Fatalf("stalled at checkpoint %d", cp.Seq)
			}
			time.Sleep(time.Millisecond)
		}
		total += posts
	}
	b.ReportMetric(float64(p95.Microseconds())/1000/float64(b.N), "ms/p95")
	b.ReportMetric(float64(peak-idle), "extra-goroutines")
	// The timed portion ends at the last checkpoint. Include trailing
	// redundant reads in the count, well before the ten-second safety poll.
	time.Sleep(500 * time.Millisecond)
	b.ReportMetric(float64(src.reads.Load())/float64(b.N), "pages/burst")
	if records, err := tap.ReadSink(); err != nil || uint64(len(records)) != total {
		b.Fatalf("got %d records (%v), want %d", len(records), err, total)
	}
}
