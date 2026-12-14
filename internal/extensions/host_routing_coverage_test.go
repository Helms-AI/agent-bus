package extensions

import (
	"encoding/json"
	"testing"
	"time"

	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

type hostPostOnly struct{ *FakeExtension }

func (hostPostOnly) Capabilities() Capabilities { return Capabilities{Replicate: true} }

func TestHostCoverageRoomAndMarkerRules(t *testing.T) {
	ctx := t.Context()
	src := NewMemoryEventSource("local")
	h := NewExtensionHost(HostOptions{EventSource: src})
	defer h.Close(ctx)
	base, err := NewFakeExtension(FakeOptions{Name: "posts"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Register(hostPostOnly{base}); err != nil {
		t.Fatal(err)
	}
	bridge := hostCoverageRegister(t, h, FakeOptions{Name: "review", Mode: ModeBridge, Rooms: []string{"review-*"}, Markers: []string{"status"}})
	tap := hostCoverageRegister(t, h, FakeOptions{Name: "audit", Mode: ModeTap})
	matched := "review-docs"
	post := makeTestEnv(t, "event", "writer", matched, "review", "check")
	post.Room = &matched
	relay := h.entryByName(bridge.Name())
	postEntry := h.entryByName(base.Name())
	for _, kind := range []string{"protocol", "binding", "custom"} {
		event := BackboneEvent{Kind: kind}
		if result := h.runOutboundChain(ctx, postEntry, event, false); result["reason"] != "tap_only_event" || result["advance"] != true {
			t.Fatal(kind, result)
		}
		if result := h.runOutboundChain(ctx, h.entryByName(tap.Name()), event, false); result["delivered"] != true {
			t.Fatal(kind, result)
		}
	}
	for _, kind := range []string{"archive", "members", "create", "update"} {
		if result := h.runOutboundChain(ctx, postEntry, BackboneEvent{Kind: kind, Name: "other"}, false); result["reason"] != "rooms_unsupported" {
			t.Fatal(kind, result)
		}
	}
	if res := h.runOutboundChain(ctx, relay, BackboneEvent{Kind: "archive", Name: "other"}, false); res["reason"] != "room_filtered" {
		t.Fatal(res)
	}
	if res := h.runOutboundChain(ctx, relay, BackboneEvent{Kind: "archive", Name: matched}, false); res["delivered"] != true {
		t.Fatal(res)
	}
	post.Marker = "QUESTION"
	if res := h.runOutboundChain(ctx, relay, BackboneEvent{Kind: "post", Envelope: post}, false); res["reason"] != "marker_filtered" {
		t.Fatal(res)
	}
	post.Marker = "STATUS"
	if _, err := h.Pause(ctx, bridge.Name()); err != nil {
		t.Fatal(err)
	}
	if res := h.runOutboundChain(ctx, relay, BackboneEvent{Kind: "post", Envelope: post}, false); res["advance"] != false || res["reason"] != "paused" {
		t.Fatal(res)
	}
	if _, err := h.Resume(ctx, bridge.Name()); err != nil {
		t.Fatal(err)
	}
	if res := h.runOutboundChain(ctx, relay, BackboneEvent{Kind: "post", Envelope: post}, false); res["delivered"] != true {
		t.Fatal(res)
	}
	if res, err := h.runInboundChain(ctx, relay, InboundItem{Envelope: post}); err != nil || res["bridged"] != true {
		t.Fatal(res, err)
	}
	if len(base.Events) != 0 || len(tap.Events) != 3 || len(bridge.Events) != 2 {
		t.Fatal("unexpected recipient counts", len(base.Events), len(tap.Events), len(bridge.Events))
	}
}

func TestHostCoveragePartialWireRecords(t *testing.T) {
	codec := wire.NewProtobufV2Codec()
	at := time.Unix(1000, 0)
	decode := func(frame *agentbusv2.BackboneEvent) BackboneEvent {
		t.Helper()
		frame.V = 2
		raw, err := codec.MarshalBackboneEvent(frame)
		if err != nil {
			t.Fatal(err)
		}
		event, err := decodeNatsBackboneMsg(7, raw, at, "events")
		if err != nil || event.Seq == nil || *event.Seq != 7 {
			t.Fatal(event, err)
		}
		return event
	}
	for _, post := range []*agentbusv2.PostEvent{{}, {Envelope: &agentbusv2.Envelope{Id: "empty"}}} {
		event := decode(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Post{Post: post}})
		if event.Kind != "post" || len(event.Targets) != 0 || event.TS != at.UTC().Format("2006-01-02T15:04:05.000Z") {
			t.Fatal(event)
		}
	}
	archive := "2026-12-14T12:00:00Z"
	event := decode(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_CreateRoom{CreateRoom: &agentbusv2.CreateRoomEvent{Room: &agentbusv2.Room{Name: "team", ArchivedAt: &archive}}}})
	if event.Room["archived_at"] != archive || event.Room["subject"] != nil {
		t.Fatal(event)
	}
	missing := decode(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_CreateRoom{CreateRoom: &agentbusv2.CreateRoomEvent{}}})
	if missing.Room != nil {
		t.Fatal(missing)
	}
	subject := "update"
	for _, change := range []*agentbusv2.RoomUpdateChanges{nil, {}, {Subject: &subject}, {Refs: []string{"ref"}}} {
		event := decode(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_UpdateRoom{UpdateRoom: &agentbusv2.UpdateRoomEvent{Name: "room", Changes: change}}})
		raw, err := json.Marshal(event.Changes)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case change.GetSubject() != "":
			if string(raw) != `{"subject":"update"}` {
				t.Fatal(string(raw))
			}
		case len(change.GetRefs()) > 0:
			if string(raw) != `{"refs":["ref"]}` {
				t.Fatal(string(raw))
			}
		default:
			if string(raw) != "{}" {
				t.Fatal(string(raw))
			}
		}
	}
	archived := decode(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_ArchiveRoom{ArchiveRoom: &agentbusv2.ArchiveRoomEvent{Name: "room"}}})
	if archived.At != archived.TS || archived.At == "" {
		t.Fatal(archived)
	}
	barrier := decode(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_ProtocolBarrier{ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{Previous: "old"}}})
	if barrier.Previous != "old" || barrier.Ref != nil {
		t.Fatal(barrier)
	}
}

func TestHostCoverageNATSOffline(t *testing.T) {
	ctx := t.Context()
	src := NewNatsEventSource(NatsEventSourceOptions{Config: natsutil.ClientConfig{Name: "fixture", Servers: []string{"nats://[invalid"}, TimeoutMS: 20}})
	defer src.Close()
	if _, err := src.ReadAfter(ctx, 0, 1); err == nil {
		t.Fatal("no error reading from an invalid transport")
	}
	if _, err := src.Subscribe(ctx, nil); err == nil {
		t.Fatal("unexpected subscription")
	}
	if report, err := src.Health(ctx); err != nil || report["ok"] != false || report["code"] != "nats_unavailable" {
		t.Fatal(report, err)
	}
	post := makeTestEnv(t, "input", "writer", "reader", "note", "hi")
	for _, from := range []string{"", "not a sender"} {
		post.From = from
		if err := src.Publish(ctx, post, nil); err == nil {
			t.Fatal("accepted missing or invalid sender")
		}
	}
}
