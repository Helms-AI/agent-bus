package extensions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func hostCoverageRegister(t *testing.T, host *ExtensionHost, options FakeOptions) *FakeExtension {
	t.Helper()
	ext, err := NewFakeExtension(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Register(ext); err != nil {
		t.Fatal(err)
	}
	return ext
}

func TestHostCoverageRegistrationAndHealth(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("")
	h := NewExtensionHost(HostOptions{EventSource: stream})
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	if h.Register(nil) == nil {
		t.Fatal("registered nil extension")
	}
	disabled := false
	ext := hostCoverageRegister(t, h, FakeOptions{Name: "disabled", Enabled: &disabled})
	if h.Register(ext) == nil {
		t.Fatal("registered duplicate extension")
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started, failed := h.StartSummary()
	if len(started) != 0 || len(failed) != 0 {
		t.Fatalf("disabled extensions started: %v %v", started, failed)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	hostCoverageRegister(t, h, FakeOptions{Name: "unhealthy", FailHealth: func() error { return errors.New("retry later") }})
	if !slices.Equal(h.Names(), []string{"disabled", "unhealthy"}) {
		t.Fatal(h.Names())
	}
	for _, target := range []string{"unhealthy", "ALL"} {
		state, err := h.Pause(ctx, target)
		if err != nil || state["paused"] != true {
			t.Fatal(state, err)
		}
		health, err := h.Health(ctx)
		if err != nil || health["ok"] != true {
			t.Fatal("paused extension was probed", health, err)
		}
		state, err = h.Resume(ctx, target)
		if err != nil || state["paused"] != false {
			t.Fatal(state, err)
		}
		health, err = h.Health(ctx)
		if err != nil || health["ok"] != false {
			t.Fatal("unhealthy extension ignored", health, err)
		}
	}
	if _, err := h.Pause(ctx, "unknown"); err == nil {
		t.Fatal("paused unknown extension")
	}
	if _, err := h.Resume(ctx, "unknown"); err == nil {
		t.Fatal("resumed unknown extension")
	}
	if _, err := h.ReplayDeadLetters(ctx, "unknown", "", 0); err == nil {
		t.Fatal("replayed unknown extension")
	}
}

func TestHostCoverageBridgeCursors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		stream := NewMemoryEventSource("")
		h := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour})
		defer h.Close(ctx)
		bridge := hostCoverageRegister(t, h, FakeOptions{Name: "inbound", Mode: ModeBridge})
		sink := hostCoverageRegister(t, h, FakeOptions{Name: "sink"})
		if err := h.Start(ctx); err != nil {
			t.Fatal(err)
		}
		ec := h.contextFor(h.entryByName(bridge.Name()))
		if ec.Backbone != "memory" || ec.Extension != "inbound" {
			t.Fatal(ec.Backbone, ec.Extension)
		}
		if err := ec.SetCursor("feed", "previous"); err != nil {
			t.Fatal(err)
		}
		checkCursor := func(value string) {
			t.Helper()
			if got, err := ec.GetCursor("feed"); err != nil || got != value {
				t.Fatal(got, err)
			}
		}
		item := InboundItem{Envelope: makeTestEnv(t, "event", "builder", "reviewer", "status", "ready"), CursorKey: "feed", Cursor: "next", SenderKind: "person"}
		send := func(in InboundItem, reason string) {
			t.Helper()
			result, err := ec.EmitInbound(in)
			if err != nil || result["bridged"] != false || result["reason"] != reason {
				t.Fatal(reason, result, err)
			}
		}
		sinkCtx := h.contextFor(h.entryByName(sink.Name()))
		if res, err := sinkCtx.EmitInbound(item); err != nil || res["reason"] != "direction_mode_gate" {
			t.Fatal(res, err)
		}
		send(InboundItem{}, "invalid_envelope")
		for _, via := range []string{"inbound", "memory"} {
			send(InboundItem{Envelope: makeTestEnv(t, "loop", "builder", "reviewer", "skip", "loop", via)}, "loop")
		}
		if _, err := h.Pause(ctx, "inbound"); err != nil {
			t.Fatal(err)
		}
		send(item, "paused")
		checkCursor("previous")
		if _, err := h.Resume(ctx, "inbound"); err != nil {
			t.Fatal(err)
		}
		if res, err := ec.EmitInbound(item); err != nil || res["bridged"] != true {
			t.Fatal(res, err)
		}
		synctest.Wait()
		checkCursor("next")
		item.Cursor = "late"
		send(item, "duplicate")
		checkCursor("next")
		events, err := stream.ReadAfter(ctx, 0, 0)
		if err != nil || len(events) != 1 || events[0].Origin["sender_kind"] != "person" || !HasVia(events[0].Envelope, "inbound") {
			t.Fatal(events, err)
		}
		if HasVia(item.Envelope, "inbound") || !slices.Equal(bridge.AckedInbound, []string{"event"}) || len(sink.Events) != 1 || len(bridge.Events) != 0 {
			t.Fatal("incorrect loop prevention or acknowledgement")
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		send(item, "stopped")
	})
}

func TestHostCoveragePollFailuresAndFilter(t *testing.T) {
	ctx := t.Context()
	h := NewExtensionHost(HostOptions{PollInterval: time.Hour})
	defer h.Close(ctx)
	fail := true
	bridge := hostCoverageRegister(t, h, FakeOptions{Name: "poller", Mode: ModeBridge, FailInbound: func() error {
		if fail {
			return errors.New("temporarily unavailable")
		}
		return nil
	}})
	hostCoverageRegister(t, h, FakeOptions{Name: "onlyroom", Mode: ModeBridge, Rooms: []string{"release"}})
	hostCoverageRegister(t, h, FakeOptions{Name: "onlymarker", Mode: ModeBridge, Markers: []string{"question"}})
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if bridge.InboundPollCount != 1 {
		t.Fatal(bridge.InboundPollCount)
	}
	fail = false
	item := InboundItem{Envelope: makeTestEnv(t, "missing-stream", "builder", "reviewer", "status", "ready")}
	for name, reason := range map[string]string{"onlyroom": "room_filtered", "onlymarker": "marker_filtered"} {
		out, err := h.contextFor(h.entryByName(name)).EmitInbound(item)
		if err != nil || out["reason"] != reason {
			t.Fatal(name, out, err)
		}
	}
	if _, err := h.contextFor(h.entryByName(bridge.Name())).EmitInbound(item); err == nil {
		t.Fatal("accepted item without source")
	}
	bridge.PushInbound(InboundItem{ID: "invalid"})
	bridge.PushInbound(item)
	if _, err := h.Pause(ctx, bridge.Name()); err != nil {
		t.Fatal(err)
	}
	if h.pumpInbound(ctx) != 0 || bridge.InboundPollCount != 1 {
		t.Fatal("polled suspended extension")
	}
	if _, err := h.Resume(ctx, bridge.Name()); err != nil {
		t.Fatal(err)
	}
	if h.pumpInbound(ctx) != 0 || len(bridge.NackedInbound) != 3 || !strings.HasPrefix(bridge.NackedInbound[1], "invalid:") || len(bridge.AckedInbound) != 0 {
		t.Fatal(bridge.NackedInbound)
	}
}

func TestHostCoverageReplaySelection(t *testing.T) {
	ctx := t.Context()
	h := NewExtensionHost(HostOptions{})
	defer h.Close(ctx)
	reject := true
	ext := hostCoverageRegister(t, h, FakeOptions{Name: "replay", FailOn: func(BackboneEvent) error {
		if reject {
			return buserr.New("bad_extension", "unsupported")
		}
		return nil
	}})
	for i, id := range []string{"first", "second"} {
		seq := uint64(i + 1)
		event := BackboneEvent{Seq: &seq, Kind: "post", Envelope: makeTestEnv(t, id, "builder", "reviewer", "status", "sent")}
		rec, err := NormalizeDeadLetter(ext.Name(), &event, errors.New("unavailable"), 1, id, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.store.AddDeadLetter(ctx, ext.Name(), rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.ReplayDeadLetters(ctx, ext.Name(), "absent", 1); err == nil {
		t.Fatal("replayed absent dead letter")
	}
	res, err := h.ReplayDeadLetters(ctx, ext.Name(), "first", 1)
	if err != nil || res["failed"] != 1 || res["replayed"] != 0 {
		t.Fatal(res, err)
	}
	rows, err := h.store.ListDeadLetters(ctx, ext.Name(), 0)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.ID == "first" && row.Attempts != 2 {
			t.Fatal(row.Attempts)
		}
	}
	reject = false
	for remaining := 1; remaining >= 0; remaining-- {
		res, err = h.ReplayDeadLetters(ctx, ext.Name(), "", 1)
		if err != nil || res["replayed"] != 1 || res["failed"] != 0 {
			t.Fatal(res, err)
		}
		rows, err = h.store.ListDeadLetters(ctx, ext.Name(), 0)
		if err != nil || len(rows) != remaining {
			t.Fatal(rows, err)
		}
	}
	if len(ext.Events) != 2 {
		t.Fatal(ext.Events)
	}
}
