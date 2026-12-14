package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// This wrapper deliberately implements only the transport contract. The bridge
// must negotiate optional room operations separately, even on a shared hub.
type slackCoverageTransport struct {
	adapters.Adapter
	closed   int
	filters  []adapters.HistoryFilter
	messages []adapters.InboundMessage
	fail     error
}

func (a *slackCoverageTransport) Close() error {
	a.closed++
	return a.Adapter.Close()
}

func (a *slackCoverageTransport) History(_ context.Context, filter adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	a.filters = append(a.filters, filter)
	return a.messages, a.fail
}

func slackCoverageBridge(t *testing.T, opts SlackOptions) *SlackExtension {
	t.Helper()
	bridge, err := NewSlackExtension(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bridge.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return bridge
}

func TestSlackCoverageAdapterSelection(t *testing.T) {
	hub := adapters.NewFakeHub()
	var opened []*slackCoverageTransport
	factory := func(addr string) (adapters.Adapter, error) {
		next := &slackCoverageTransport{Adapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: addr, Hub: hub})}
		opened = append(opened, next)
		return next, nil
	}
	enabled := false
	bridge := slackCoverageBridge(t, SlackOptions{Admins: []string{"admin"}, Enabled: &enabled, AdapterFactory: factory, MaxAdapters: 1})
	first, err := bridge.adapterFor("")
	if err != nil || bridge.Enabled() || first.Agent() != "admin" {
		t.Fatalf("admin fallback: %v", err)
	}
	if cached, err := bridge.adapterFor("admin"); err != nil || cached != first || len(opened) != 1 {
		t.Fatal("did not reuse default adapter")
	}
	other, err := bridge.adapterFor("reader")
	if err != nil || other.Agent() != "reader" || len(opened) != 2 || opened[0].closed != 1 || opened[1].closed != 0 {
		t.Fatal("adapter eviction did not close only the old transport")
	}
	health, err := bridge.Health(t.Context())
	if err != nil || health["ok"] != true || health["type"] != "fake" || opened[1].closed != 1 {
		t.Fatalf("default adapter health: %v %v", health, err)
	}
	injected := slackCoverageBridge(t, SlackOptions{Adapter: opened[2], HumanTo: "reviewer"})
	if got, err := injected.adapterFor(""); err != nil || got != opened[2] || !slices.Equal(injected.watchAgents, []string{"admin", "reviewer"}) {
		t.Fatal("injected adapter or human watch list lost")
	}
}

func TestSlackCoverageOutboundFIFO(t *testing.T) {
	bridge := slackCoverageBridge(t, SlackOptions{})
	for i := 0; i < 4096; i++ {
		bridge.rememberOutbound(fmt.Sprint(i))
	}
	bridge.rememberOutbound("0")
	if !bridge.isSeenOutbound("0") || len(bridge.seenOrder) != 4096 {
		t.Fatal("duplicate consumed a slot")
	}
	bridge.rememberOutbound("next")
	if bridge.isSeenOutbound("0") || !bridge.isSeenOutbound("1") || !bridge.isSeenOutbound("next") {
		t.Fatal("window did not evict oldest key")
	}
}

func TestSlackCoverageMissingAdapter(t *testing.T) {
	failure := errors.New("adapter unavailable")
	bridge := slackCoverageBridge(t, SlackOptions{Mode: ModeBridge, Agent: "owner", AdapterFactory: func(string) (adapters.Adapter, error) { return nil, failure }})
	ctx, ec := t.Context(), ExtensionContext{}
	for _, event := range []BackboneEvent{
		{Kind: "post", Envelope: makeTestEnv(t, "sample", "owner", "reader", "Status", "Done")},
		{Kind: "create", Room: map[string]any{"name": "review"}},
		{Kind: "update", Name: "review"},
		{Kind: "archive", Name: "review"},
	} {
		if result, err := bridge.OnEvent(ctx, event, ec); result != nil || !errors.Is(err, failure) {
			t.Fatalf("%s hid adapter failure: %v %v", event.Kind, result, err)
		}
	}
	if result, err := bridge.PollInbound(ctx, ec); result != nil || !errors.Is(err, failure) {
		t.Fatalf("poll hid adapter failure: %+v %v", result, err)
	}
	health, err := bridge.Health(ctx)
	if err != nil || health["ok"] != false || health["detail"] != failure.Error() {
		t.Fatalf("adapter health failure: %v %v", health, err)
	}
}

func TestSlackCoverageOptionalRooms(t *testing.T) {
	hub := adapters.NewFakeHub()
	factory := func(addr string) (adapters.Adapter, error) {
		if addr == "offline" {
			return nil, errors.New("offline")
		}
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: addr, Hub: hub})
		if addr == "owner" {
			return &slackCoverageTransport{Adapter: ad}, nil
		}
		return ad, nil
	}
	bridge := slackCoverageBridge(t, SlackOptions{Agent: "owner", AdapterFactory: factory})
	ctx, ec := t.Context(), ExtensionContext{}
	for _, ev := range []BackboneEvent{{Kind: "create", Room: map[string]any{"name": "notes"}}, {Kind: "update", Name: "notes"}} {
		if got, err := bridge.OnEvent(ctx, ev, ec); err != nil || got["reason"] != "rooms_unsupported" {
			t.Fatalf("%s room capability: %v %v", ev.Kind, got, err)
		}
	}
	members := BackboneEvent{Kind: "members", Name: "notes", Changes: []any{
		[]any{"owner", "member"}, []any{"offline", "member"}, []any{"reviewer", "invited"}, []any{"reviewer", "pending"},
	}}
	if got, err := bridge.OnEvent(ctx, members, ec); err != nil || got["room"] != "notes" {
		t.Fatalf("mixed member capabilities: %v %v", got, err)
	}
	if _, err := bridge.OnEvent(ctx, BackboneEvent{Kind: "archive", Name: "notes"}, ec); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []BackboneEvent{{Kind: "create"}, {Kind: "runtime"}} {
		if got, err := bridge.OnEvent(ctx, ev, ec); err != nil || got["reason"] != "tap_only_event" {
			t.Fatalf("unexpected transport event: %v %v", got, err)
		}
	}
}

func TestSlackCoverageRoomErrorsAndPartialUpdates(t *testing.T) {
	ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "owner", Hub: adapters.NewFakeHub()})
	bridge := slackCoverageBridge(t, SlackOptions{Adapter: ad})
	ctx, ec := t.Context(), ExtensionContext{}
	for _, tc := range []struct {
		ev   BackboneEvent
		code string
	}{
		{BackboneEvent{Kind: "create", Room: map[string]any{"name": "invalid room", "subject": ""}}, "bad_room_name"},
		{BackboneEvent{Kind: "update", Name: "missing"}, "no_room"},
		{BackboneEvent{Kind: "archive", Name: "missing"}, "no_room"},
	} {
		if got, err := bridge.OnEvent(ctx, tc.ev, ec); got != nil || !buserr.HasCode(err, tc.code) {
			t.Fatalf("%s: expected %s, got %v %v", tc.ev.Kind, tc.code, got, err)
		}
	}
	create := BackboneEvent{Kind: "create", Room: map[string]any{"name": "draft", "purpose": "Review"}}
	if got, err := bridge.OnEvent(ctx, create, ec); err != nil || got["created"] != true {
		t.Fatalf("room creation: %v %v", got, err)
	}
	change := BackboneEvent{Kind: "update", Name: "draft", Changes: map[string]any{"refs": []any{12, "guide.md"}}}
	got, err := bridge.OnEvent(ctx, change, ec)
	room, ok := got["room"].(*adapters.Room)
	if err != nil || !ok || room.Purpose != "Review" || !slices.Equal(room.Refs, []string{"guide.md"}) {
		t.Fatalf("partial update: %v %v", got, err)
	}
}

func TestSlackCoverageInboundCheckpoint(t *testing.T) {
	ad := &slackCoverageTransport{Adapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "admin", Hub: adapters.NewFakeHub()})}
	bridge := slackCoverageBridge(t, SlackOptions{Mode: ModeBridge, Admins: []string{"admin"}, AdapterFactory: func(string) (adapters.Adapter, error) { return ad, nil }})
	ctx, ec := t.Context(), ExtensionContext{}
	if result, err := bridge.PollInbound(ctx, ec); err != nil || len(result.Cursors) != 0 || len(result.Items) != 0 {
		t.Fatalf("empty history: %+v %v", result, err)
	}
	ad.fail = errors.New("history unavailable")
	if result, err := bridge.PollInbound(ctx, ec); result != nil || !errors.Is(err, ad.fail) {
		t.Fatalf("history failure: %+v %v", result, err)
	}
	ad.fail = nil
	ad.messages = []adapters.InboundMessage{
		{Cursor: "1"},
		{Cursor: "2", Kind: "operator", Envelope: makeTestEnv(t, "reply", "reviewer", "admin", "Reply", "Revised")},
	}
	result, err := bridge.PollInbound(ctx, ec)
	if err != nil || len(result.Items) != 1 || result.Items[0].SenderKind != "operator" || result.CursorKey != "slack:admin" || result.Cursor != "2" {
		t.Fatalf("single mailbox cursor: %+v %v", result, err)
	}
	if err := bridge.AckInbound(ctx, result.Items, ec); err != nil {
		t.Fatal(err)
	}
	ad.messages = nil
	if _, err := bridge.PollInbound(ctx, ec); err != nil {
		t.Fatal(err)
	}
	last := ad.filters[len(ad.filters)-1]
	if last.Since != "2" || last.Address != "admin" || last.Box != "inbox" {
		t.Fatalf("lost local cursor: %+v", last)
	}
}

func TestSlackCoverageFailedPostCanRetry(t *testing.T) {
	ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "owner", Hub: adapters.NewFakeHub()})
	bridge := slackCoverageBridge(t, SlackOptions{Agent: "writer", AdapterFactory: func(addr string) (adapters.Adapter, error) { return ad, nil }})
	ctx, ec := t.Context(), ExtensionContext{}
	post := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "post", "writer", "reader", "Report", "Ready")}
	for range 2 {
		if result, err := bridge.OnEvent(ctx, post, ec); result != nil || !buserr.HasCode(err, "identity") {
			t.Fatalf("unexpected delivery: %+v %v", result, err)
		}
	}
	post.Envelope.Via = []string{"invalid hop"}
	if got, err := bridge.OnEvent(ctx, post, ec); got != nil || err == nil {
		t.Fatalf("invalid route accepted: %v", got)
	}
}

func TestSlackCoveragePrivateReply(t *testing.T) {
	room, parent := "notes", "original"
	bridge := slackCoverageBridge(t, SlackOptions{Agent: "writer", AdapterFactory: func(string) (adapters.Adapter, error) {
		t.Fatal("private room reply reached the adapter")
		return nil, errors.New("unexpected adapter")
	}})
	direct := slackTestEnvelope(t, envelope.CreateInput{From: "writer", To: "reader", Room: &room, ReplyTo: &parent, Marker: "ANSWER", Subject: "Update", Body: "Ready"})
	result, err := bridge.OnEvent(t.Context(), BackboneEvent{Kind: "post", Envelope: direct}, ExtensionContext{})
	if err != nil || result["reason"] != "private" {
		t.Fatalf("room reply filter: %v %v", result, err)
	}
}

func TestSlackCoverageDefaultAdapterLifecycle(t *testing.T) {
	ctx, ec := t.Context(), ExtensionContext{}
	bridge := slackCoverageBridge(t, SlackOptions{Name: "mirror", Agent: "owner", Env: map[string]string{}})
	ad, err := bridge.adapterFor("writer")
	if err != nil || ad.Agent() != "writer" || ad.Name() != "mirror" {
		t.Fatalf("adapter identity: %v", err)
	}
	if err := bridge.OnPause(ctx, ec); err != nil {
		t.Fatal(err)
	}
	if err := bridge.OnResume(ctx, ec); err != nil {
		t.Fatal(err)
	}
	if resumed, err := bridge.adapterFor("writer"); err != nil || resumed != ad {
		t.Fatalf("adapter lost during pause: %v", err)
	}
}
