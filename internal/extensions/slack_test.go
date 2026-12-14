package extensions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func slackTestEnvelope(t *testing.T, input envelope.CreateInput) *envelope.Envelope {
	t.Helper()
	env, err := envelope.CreateEnvelope(input)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestSlackBridgeReplicatesRoomLifecycleWithoutLeakingPrivatePosts(t *testing.T) {
	hub := adapters.NewFakeHub()
	factory := func(address string) (adapters.Adapter, error) {
		return adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fixture-slack", Agent: address, Hub: hub}), nil
	}
	bridge, err := NewSlackExtension(SlackOptions{
		Name: "fixture-slack", Mode: ModeBridge, Agent: "host", Admins: []string{"host"},
		Rooms: []string{"checks"}, Markers: []string{"progress", "answer"}, AdapterFactory: factory,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Stop(t.Context()) })
	if err := bridge.Start(t.Context(), ExtensionContext{}); err != nil {
		t.Fatal(err)
	}
	if bridge.Type() != "slack" || !bridge.Enabled() || !bridge.Capabilities().Ingest ||
		!slices.Equal(bridge.RoomFilters(), []string{"checks"}) ||
		!slices.Equal(bridge.MarkerFilters(), []string{"PROGRESS", "ANSWER"}) {
		t.Fatalf("incorrect extension policy: %+v", bridge.Capabilities())
	}

	apply := func(event BackboneEvent) map[string]any {
		t.Helper()
		result, err := bridge.OnEvent(t.Context(), event, ExtensionContext{})
		if err != nil {
			t.Fatalf("%s event: %v", event.Kind, err)
		}
		return result
	}

	room := "checks"
	created := apply(BackboneEvent{Kind: "create", Room: map[string]any{
		"name": room, "owner": "host", "purpose": "Run verification", "subject": "Initial checks", "private": true,
		"refs": []any{"https://example.test/spec", 1},
	}})
	if created["created"] != true {
		t.Fatalf("room was not created: %+v", created)
	}
	updated := apply(BackboneEvent{Kind: "update", Name: room, Changes: map[string]any{
		"purpose": "Verify the release", "subject": "Final checks", "refs": []any{"https://example.test/release"},
	}})
	roomRecord, ok := updated["room"].(*adapters.Room)
	if !ok || roomRecord.Purpose != "Verify the release" || roomRecord.Subject == nil ||
		*roomRecord.Subject != "Final checks" || !slices.Equal(roomRecord.Refs, []string{"https://example.test/release"}) {
		t.Fatalf("room update did not match the backbone event: %+v", updated)
	}
	apply(BackboneEvent{Kind: "members", Name: room, Changes: []any{
		"ignored", []any{"viewer"}, []any{"viewer", "invited"}, []any{"viewer", "member"},
	}})

	message := slackTestEnvelope(t, envelope.CreateInput{
		From: "host", To: room, Room: &room, Marker: "PROGRESS", Subject: "Check results", Body: "The checks passed.",
	})
	post := BackboneEvent{Kind: "post", Envelope: message, Targets: []string{"viewer"}}
	if out := apply(post); out["replicated"] != true {
		t.Fatalf("room post was not replicated: %+v", out)
	}
	if out := apply(post); out["duplicate"] != true {
		t.Fatalf("post retry was not deduplicated: %+v", out)
	}

	direct := slackTestEnvelope(t, envelope.CreateInput{
		From: "host", To: "viewer", Room: &room, Marker: "ANSWER", Subject: "Private answer", Body: "Only the recipient sees this.",
	})
	if out := apply(BackboneEvent{Kind: "post", Envelope: direct}); out["reason"] != "private" {
		t.Fatalf("private room-context post was replicated: %+v", out)
	}
	loop := slackTestEnvelope(t, envelope.CreateInput{
		From: "host", To: room, Room: &room, Marker: "PROGRESS", Subject: "Incoming copy",
		Body: "Already mirrored.", Via: []string{"fixture-slack"},
	})
	if out := apply(BackboneEvent{Kind: "post", Envelope: loop}); out["reason"] != "loop" {
		t.Fatalf("looped post was replicated: %+v", out)
	}
	viewer, _ := factory("viewer")
	inbox, err := viewer.History(t.Context(), adapters.HistoryFilter{Box: "inbox"})
	if err != nil || len(inbox) != 1 || inbox[0].Envelope.ID != message.ID || !HasVia(inbox[0].Envelope, "fixture-slack") {
		t.Fatalf("unexpected mirror deliveries: %+v, %v", inbox, err)
	}
	if len(message.Via) != 0 {
		t.Fatal("mirroring changed the original envelope")
	}

	apply(BackboneEvent{Kind: "members", Name: room, Changes: []any{[]any{"viewer", "left"}}})
	apply(BackboneEvent{Kind: "archive", Name: room})
	host := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fixture-slack", Agent: "host", Hub: hub})
	members, err := host.Members(t.Context(), room)
	if err != nil || !slices.ContainsFunc(members, func(member adapters.RoomMember) bool {
		return member.Address == "viewer" && member.Status == "left"
	}) {
		t.Fatalf("membership was not mirrored: %+v, %v", members, err)
	}
	rooms, err := host.ListRooms(t.Context(), "archived")
	if err != nil || len(rooms) != 1 || rooms[0].Name != room {
		t.Fatalf("archive not mirrored: %+v, %v", rooms, err)
	}
}

func TestSlackBridgeCommitsInboundCursorsOnlyAfterAcknowledgment(t *testing.T) {
	hub := adapters.NewFakeHub()
	factory := func(address string) (adapters.Adapter, error) {
		return adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fixture-slack", Agent: address, Hub: hub}), nil
	}
	bridge, err := NewSlackExtension(SlackOptions{
		Name: "fixture-slack", Mode: ModeBridge, Agent: "host",
		WatchAgents: []string{"viewer", "", "viewer", "observer"}, AdapterFactory: factory,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Stop(t.Context()) })
	author, _ := factory("author")
	good := slackTestEnvelope(t, envelope.CreateInput{
		From: "author", To: "viewer", Marker: "PROGRESS", Subject: "New check", Body: "Please review the result.",
	})
	loop := slackTestEnvelope(t, envelope.CreateInput{
		From: "author", To: "viewer", Marker: "PROGRESS", Subject: "Mirrored check", Body: "This is already mirrored.",
		Via: []string{"fixture-slack"},
	})
	for _, env := range []*envelope.Envelope{good, loop} {
		if _, err := author.Send(t.Context(), env, adapters.SendOptions{Recipients: []string{"viewer", "observer"}}); err != nil {
			t.Fatal(err)
		}
	}
	store := map[string]string{}
	extCtx := ExtensionContext{
		GetCursor: func(key string) (string, error) { return store[key], nil },
		SetCursor: func(key, value string) error { store[key] = value; return nil },
	}
	poll := func() *InboundPollResult {
		t.Helper()
		result, err := bridge.PollInbound(t.Context(), extCtx)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := poll()
	if len(first.Items) != 1 || first.Items[0].Envelope.ID != good.ID ||
		first.Items[0].SenderKind != "agent" || len(first.Cursors) != 2 || len(store) != 0 {
		t.Fatalf("wrong result before ack: %+v, persisted=%+v", first, store)
	}
	if err := bridge.NackInbound(t.Context(), first.Items[0], errors.New("try again"), extCtx); err != nil {
		t.Fatal(err)
	}
	again := poll()
	if len(again.Items) != 1 || again.Items[0].Envelope.ID != good.ID {
		t.Fatalf("nack lost pending delivery: %+v", again)
	}
	if err := bridge.AckInbound(t.Context(), again.Items, extCtx); err != nil {
		t.Fatal(err)
	}
	if store["slack:viewer"] != "2" || store["slack:observer"] != "2" {
		t.Fatalf("both mirrored streams must advance: %+v", store)
	}
	if after := poll(); len(after.Items) != 0 {
		t.Fatalf("handled delivery repeated: %+v", after)
	}
}

type slackHealthFailure struct {
	*adapters.FakeAdapter
	message string
}

func (a slackHealthFailure) Health(context.Context) (map[string]any, error) {
	return nil, errors.New(a.message)
}

func TestSlackBridgeReportsScrubbedHealthAndRejectsInvalidEvents(t *testing.T) {
	fixtureToken := strings.Join([]string{"xox", "b-", strings.Repeat("a", 32)}, "")
	backend := slackHealthFailure{
		FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fixture-slack", Agent: "host"}),
		message:     "adapter rejected " + fixtureToken,
	}
	bridge, err := NewSlackExtension(SlackOptions{Adapter: backend})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Stop(t.Context()) })
	report, err := bridge.Health(t.Context())
	detail, reported := report["detail"].(string)
	if err != nil || report["ok"] != false || !reported || strings.Contains(detail, fixtureToken) {
		t.Fatalf("unsafe health result: %+v %v", report, err)
	}
	poll, err := bridge.PollInbound(t.Context(), ExtensionContext{})
	if err != nil || len(poll.Items) != 0 {
		t.Fatalf("replicate mode ingested messages: %+v %v", poll, err)
	}
	for _, item := range []struct {
		event BackboneEvent
		code  string
	}{
		{event: BackboneEvent{}, code: "bad_extension"},
		{event: BackboneEvent{Kind: "post"}, code: "invalid_envelope"},
	} {
		if _, err := bridge.OnEvent(t.Context(), item.event, ExtensionContext{}); !buserr.HasCode(err, item.code) {
			t.Fatalf("wrong error for %q: %v", item.event.Kind, err)
		}
	}
	for _, opts := range []SlackOptions{{Mode: ModeTap}, {MaxAdapters: -1}, {Name: "bad name"}} {
		if _, err := NewSlackExtension(opts); err == nil {
			t.Fatalf("accepted invalid Slack extension options: %+v", opts)
		}
	}
}
