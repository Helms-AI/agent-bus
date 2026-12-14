package extensions

import (
	"context"
	"errors"
	"fmt"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/interceptors"
	"slices"
	"testing"
	"time"
)

// The extension interceptor ABI carries heterogeneous state. Validate the typed
// payload at this boundary before deciding whether to continue or veto a delivery.
func hostReviewGuard(t *testing.T) interceptors.Handler {
	t.Helper()
	return func(_ context.Context, state map[string]any, next interceptors.Next) (map[string]any, error) {
		name, ok := state["extension"].(string)
		if !ok || name != "review" {
			return nil, errors.New("unexpected extension")
		}
		var event *envelope.Envelope
		switch payload := state["event"].(type) {
		case BackboneEvent:
			event = payload.Envelope
		case nil:
			event, _ = state["envelope"].(*envelope.Envelope)
		}
		if event == nil {
			return nil, errors.New("absent envelope")
		}
		switch event.ID {
		case "veto":
			return map[string]any{"veto": true, "reason": "waiting on review"}, nil
		case "retry":
			return nil, buserr.New("offline", "reviewer offline")
		default:
			return next()
		}
	}
}

func TestHostCoverageExtensionVeto(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("local")
	host := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour})
	defer host.Close(ctx)
	sink := hostCoverageRegister(t, host, FakeOptions{Name: "review", Mode: ModeBridge})
	entry := host.entryByName(sink.Name())
	if started, failed := host.StartSummary(); len(started) != 0 || len(failed) != 0 {
		t.Fatal("registered but not started", started, failed)
	}
	outbound, err := host.OutboundPipeline.Use("before_deliver", hostReviewGuard(t))
	if err != nil {
		t.Fatal(err)
	}
	defer outbound.Close()
	inbound, err := host.InboundPipeline.Use("before_publish", hostReviewGuard(t))
	if err != nil {
		t.Fatal(err)
	}
	defer inbound.Close()
	veto := makeTestEnv(t, "veto", "writer", "reader", "notice", "hold")
	retry := makeTestEnv(t, "retry", "writer", "reader", "notice", "retry")
	if out := host.runOutboundChain(ctx, entry, BackboneEvent{Kind: "post", Envelope: veto}, false); out["vetoed"] != true || out["advance"] != true || out["reason"] != "waiting on review" {
		t.Fatal(out)
	}
	if out := host.runOutboundChain(ctx, entry, BackboneEvent{Kind: "post", Envelope: retry}, false); out["advance"] != false || out["reason"] != "offline" {
		t.Fatal(out)
	}
	sink.PushInbound(InboundItem{Envelope: veto})
	sink.PushInbound(InboundItem{Envelope: makeTestEnv(t, "loop", "writer", "reader", "notice", "skip", "review")})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sink.NackedInbound) != 1 || len(sink.AckedInbound) != 0 || len(sink.Events) != 0 {
		t.Fatal(sink.NackedInbound, sink.AckedInbound, sink.Events)
	}
	inbound.Close()
	if out, err := host.contextFor(entry).EmitInbound(InboundItem{Envelope: veto}); err != nil || out["bridged"] != true {
		t.Fatal(out, err)
	}
	if !slices.Equal(sink.AckedInbound, []string{"veto"}) {
		t.Fatal(sink.AckedInbound)
	}
}

func TestHostCoverageBridgePublishRetry(t *testing.T) {
	ctx := t.Context()
	var published []string
	var faults []string
	offline := errors.New("stream unavailable")
	// The broker hook receives untyped wire metadata. Only the validated source
	// name is retained by the test transport.
	src := NewNatsEventSource(NatsEventSourceOptions{PublishHook: func(_ context.Context, env *envelope.Envelope, meta map[string]any) error {
		name, ok := meta["extension"].(string)
		if !ok || name != "review" || !HasVia(env, name) {
			return errors.New("unexpected origin")
		}
		published = append(published, env.ID)
		if len(published) == 1 {
			return offline
		}
		return nil
	}})
	host := NewExtensionHost(HostOptions{EventSource: src, OnError: func(row map[string]any) {
		phase, ok := row["phase"].(string)
		if !ok {
			t.Error("expected a phase")
			return
		}
		faults = append(faults, phase)
	}})
	defer host.Close(ctx)
	bridge := hostCoverageRegister(t, host, FakeOptions{Name: "review", Mode: ModeBridge})
	entry := host.entryByName(bridge.Name())
	item := InboundItem{Envelope: makeTestEnv(t, "pending", "writer", "reader", "update", "body")}
	if _, err := host.runInboundChain(ctx, entry, item); !errors.Is(err, offline) {
		t.Fatal(err)
	} else {
		host.recordFault(entry, "inbound", err)
	}
	if !slices.Equal(faults, []string{"inbound"}) {
		t.Fatal(faults)
	}
	if out, err := host.runInboundChain(ctx, entry, item); err != nil || out["bridged"] != true {
		t.Fatal(out, err)
	}
	if out, err := host.runInboundChain(ctx, entry, item); err != nil || out["reason"] != "duplicate" {
		t.Fatal(out, err)
	}
	if !slices.Equal(published, []string{"pending", "pending"}) {
		t.Fatal(published)
	}
}

func TestHostCoverageViaBudgetAndNoSequence(t *testing.T) {
	ctx := t.Context()
	if _, err := NewFakeExtension(FakeOptions{Name: "bad name"}); err == nil {
		t.Fatal("invalid extension name")
	}
	host := NewExtensionHost(HostOptions{EventSource: NewMemoryEventSource("events")})
	defer host.Close(ctx)
	bridge := hostCoverageRegister(t, host, FakeOptions{Name: "review", Mode: ModeBridge, MaxEvents: -1})
	entry := host.entryByName(bridge.Name())
	hops := make([]string, envelope.MaxViaCount)
	for i := range hops {
		hops[i] = fmt.Sprintf("via-%d", i)
	}
	post := makeTestEnv(t, "full", "writer", "reader", "notice", "hi", hops...)
	if _, err := host.runInboundChain(ctx, entry, InboundItem{Envelope: post}); !buserr.HasCode(err, "loop_limit") {
		t.Fatal(err)
	}
	if _, err := bridge.OnEvent(ctx, BackboneEvent{Kind: "post", Envelope: post}, ExtensionContext{}); !buserr.HasCode(err, "loop_limit") {
		t.Fatal(err)
	}
	if len(bridge.Events) != 0 || len(post.Via) != envelope.MaxViaCount {
		t.Fatal("mutated failed delivery")
	}
	for _, name := range []string{"a", "b"} {
		event := BackboneEvent{Kind: "archive", Name: name}
		if _, err := bridge.OnEvent(ctx, event, ExtensionContext{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(bridge.Events) != 2 {
		t.Fatal("dropped unsequenced events")
	}
	ev := BackboneEvent{Kind: "runtime", ID: "unsequenced"}
	if advance, open := host.handleOutboundErr(ctx, entry, ev, errors.New("offline")); advance || open || entry.Retry.HasSeq {
		t.Fatal(entry.Retry)
	}
	if advance, _ := host.handleOutboundErr(ctx, entry, ev, buserr.New("bad_extension", "invalid event")); !advance {
		t.Fatal("permanent rejection stalled subsequent delivery")
	}
	cp, err := host.store.GetCheckpoint(ctx, bridge.Name())
	if err != nil || cp.Seq != 0 {
		t.Fatal("unsequenced delivery advanced stream checkpoint", cp, err)
	}
}
