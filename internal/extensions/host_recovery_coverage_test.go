package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
)

type disconnectedCoverageStore struct{ Store }

var errCoverageStore = errors.New("fixture store offline")

func (disconnectedCoverageStore) GetCheckpoint(context.Context, string) (Checkpoint, error) {
	return Checkpoint{}, errCoverageStore
}
func (disconnectedCoverageStore) SetPaused(context.Context, string, bool) error {
	return errCoverageStore
}
func (disconnectedCoverageStore) ListDeadLetters(context.Context, string, int) ([]DeadLetterRecord, error) {
	return nil, errCoverageStore
}

func TestHostCoverageOfflineStore(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("events")
	stream.Append(BackboneEvent{Kind: "archive", Name: "room"})
	h := NewExtensionHost(HostOptions{Store: disconnectedCoverageStore{NewMemoryExtensionStore()}, EventSource: stream, PollInterval: time.Hour})
	defer h.Close(ctx)
	ext := hostCoverageRegister(t, h, FakeOptions{Name: "capture"})
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if len(ext.Events) != 0 {
		t.Fatal("delivery without a known checkpoint")
	}
	ec := h.contextFor(h.entryByName(ext.Name()))
	if _, err := ec.GetCursor("feed"); !errors.Is(err, errCoverageStore) {
		t.Fatal(err)
	}
	if _, err := h.Pause(ctx, ext.Name()); !errors.Is(err, errCoverageStore) {
		t.Fatal(err)
	}
	if _, err := h.Resume(ctx, ext.Name()); !errors.Is(err, errCoverageStore) {
		t.Fatal(err)
	}
	if _, err := h.ReplayDeadLetters(ctx, ext.Name(), "", 0); !errors.Is(err, errCoverageStore) {
		t.Fatal(err)
	}
}

type hostRecoverySource struct {
	EventSource
	offline bool
	reads   int
}

func (s *hostRecoverySource) Subscribe(context.Context, func()) (func(), error) {
	return nil, errors.New("no wake notifications")
}
func (s *hostRecoverySource) ReadAfter(ctx context.Context, seq uint64, limit int) ([]BackboneEvent, error) {
	s.reads++
	if s.offline {
		return nil, errors.New("temporarily disconnected")
	}
	return s.EventSource.ReadAfter(ctx, seq, limit)
}

func TestHostCoverageSlowReader(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("history")
	for i := range 40 {
		stream.Append(BackboneEvent{Kind: "archive", Name: fmt.Sprintf("room-%d", i)})
	}
	source := &hostRecoverySource{EventSource: stream, offline: true}
	h := NewExtensionHost(HostOptions{EventSource: source, BatchSize: 2, MaxEventsPerTick: 48, PollInterval: time.Hour})
	defer h.Close(ctx)
	first := hostCoverageRegister(t, h, FakeOptions{Name: "first"})
	second := hostCoverageRegister(t, h, FakeOptions{Name: "second"})
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != 0 || source.reads != 2 {
		t.Fatal("did not isolate failed reads", source.reads)
	}
	// The second reader starts inside the first reader's retained 16-page window.
	offset := uint64(12)
	if _, err := h.store.SetCheckpoint(ctx, second.Name(), &offset, nil); err != nil {
		t.Fatal(err)
	}
	source.offline = false
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(h.SyncOnce(cancelled), context.Canceled) || source.reads != 2 {
		t.Fatal("read through cancellation")
	}
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != 40 || len(second.Events) != 28 {
		t.Fatal("lost events after evicting cached pages")
	}
	for i := range 40 {
		if *first.Events[i].Seq != uint64(i+1) || (i >= 12 && *second.Events[i-12].Seq != uint64(i+1)) {
			t.Fatal("out of order", i)
		}
	}
	if source.reads != 23 {
		t.Fatal("overlapping readers never shared cached pages", source.reads)
	}
}

func TestHostCoverageCircuitRecovery(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(500, 0)
	stream := NewMemoryEventSource("history")
	stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "first", "writer", "reader", "notice", "first")})
	stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "bad", "writer", "reader", "notice", "second")})
	stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "last", "writer", "reader", "notice", "third")})
	h := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour, Now: func() time.Time { return now }, CircuitThreshold: 1, CircuitCooldown: time.Minute, RetryBaseDelay: time.Second})
	defer h.Close(ctx)
	attempts := 0
	sink := hostCoverageRegister(t, h, FakeOptions{Name: "relay", FailOn: func(ev BackboneEvent) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporarily unavailable")
		}
		if ev.Envelope.ID == "bad" {
			return buserr.New("bad_extension", "unsupported message")
		}
		return nil
	}})
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || h.entryByName(sink.Name()).Circuit.State != "open" {
		t.Fatal("circuit gap", attempts)
	}
	now = now.Add(time.Minute)
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts != 4 || len(sink.Events) != 2 || sink.Events[1].Envelope.ID != "last" {
		t.Fatal(attempts, sink.Events)
	}
	rows, err := h.store.ListDeadLetters(ctx, sink.Name(), 0)
	if err != nil || len(rows) != 1 || rows[0].Event.Envelope.ID != "bad" {
		t.Fatal(rows, err)
	}
	if cp, err := h.store.GetCheckpoint(ctx, sink.Name()); err != nil || cp.Seq != 3 {
		t.Fatal(cp, err)
	}
	if h.entryByName(sink.Name()).Circuit.State != "closed" {
		t.Fatal("probe did not recover")
	}
}

func TestHostCoverageRuntimeSubscriberIsolation(t *testing.T) {
	ctx := t.Context()
	bus := events.NewBus()
	h := NewExtensionHost(HostOptions{Events: bus, AttachRuntimeOnStart: true, PollInterval: time.Hour, EventSource: NewMemoryEventSource("")})
	defer h.Close(ctx)
	off := false
	disabled := hostCoverageRegister(t, h, FakeOptions{Name: "disabled", Mode: ModeTap, Enabled: &off})
	for _, name := range []string{"broken", "missing"} {
		hostCoverageRegister(t, h, FakeOptions{Name: name, Mode: ModeTap, FailStart: func() error { return errors.New("not available") }})
	}
	paused := hostCoverageRegister(t, h, FakeOptions{Name: "paused", Mode: ModeTap})
	failed := hostCoverageRegister(t, h, FakeOptions{Name: "failed", Mode: ModeTap, FailOn: func(ev BackboneEvent) error {
		if ev.EventType == "custom.note" {
			return errors.New("sink rejected note")
		}
		return nil
	}})
	live := hostCoverageRegister(t, h, FakeOptions{Name: "live", Mode: ModeTap})
	if _, err := h.Pause(ctx, paused.Name()); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	names, failures := h.StartSummary()
	if !slices.Contains(names, "live") || len(failures) != 2 || failures["broken"] == "" {
		t.Fatal(names, failures)
	}
	evt, err := bus.Emit(events.CreateInput{Type: "custom.note", Source: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(paused.Events) != 0 || len(disabled.Events) != 0 || len(live.Events) == 0 || live.Events[len(live.Events)-1].ID != evt.ID {
		t.Fatal("runtime tap dispatch", live.Events)
	}
	if h.entryByName(failed.Name()).Healthy {
		t.Fatal("failed tap reported healthy")
	}
}

type hostCursorBridge struct {
	*FakeExtension
	queue []*InboundPollResult
}

func (b *hostCursorBridge) PollInbound(context.Context, ExtensionContext) (*InboundPollResult, error) {
	if len(b.queue) == 0 {
		return nil, nil
	}
	page := b.queue[0]
	b.queue = b.queue[1:]
	return page, nil
}

func TestHostCoverageCursorOnlyAndItemPages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		h := NewExtensionHost(HostOptions{PollInterval: time.Hour, EventSource: NewMemoryEventSource("events")})
		defer h.Close(ctx)
		fake, err := NewFakeExtension(FakeOptions{Name: "reader", Mode: ModeBridge})
		if err != nil {
			t.Fatal(err)
		}
		bridge := &hostCursorBridge{FakeExtension: fake, queue: []*InboundPollResult{{Cursors: map[string]string{"empty": "first"}}}}
		if err := h.Register(bridge); err != nil {
			t.Fatal(err)
		}
		if err := h.Start(ctx); err != nil {
			t.Fatal(err)
		}
		ec := h.contextFor(h.entryByName(bridge.Name()))
		if cur, err := ec.GetCursor("empty"); err != nil || cur != "first" {
			t.Fatal(cur, err)
		}
		item := InboundItem{Envelope: makeTestEnv(t, "one", "writer", "reader", "update", "one"), CursorKey: "item", Cursor: "first"}
		second := InboundItem{Envelope: makeTestEnv(t, "two", "writer", "reader", "update", "two")}
		pages := []*InboundPollResult{
			{Items: []InboundItem{item}, Cursors: map[string]string{"pages": "first"}},
			{Items: []InboundItem{second}, CursorKey: "pages", Cursor: "second"},
		}
		for i, expected := range []string{"first", "second"} {
			bridge.queue = []*InboundPollResult{pages[i]}
			if err := h.SyncOnce(ctx); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if cur, err := ec.GetCursor("pages"); err != nil || cur != expected {
				t.Fatal(expected, cur, err)
			}
		}
		if !slices.Equal(fake.AckedInbound, []string{"one", "two"}) {
			t.Fatal(fake.AckedInbound)
		}
		if cur, err := ec.GetCursor("item"); err != nil || cur != "first" {
			t.Fatal(cur, err)
		}
	})
}
