package live

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/presence"
)

type fakePresenceBus struct {
	published chan presence.PresenceEvent
	incoming  chan presence.PresenceEvent
}

func (f *fakePresenceBus) Publish(_ context.Context, room string, state presence.PresenceState) error {
	f.published <- presence.PresenceEvent{
		Room:      room,
		State:     state,
		ExpiresAt: time.Now().UTC().Add(presence.DefaultTTL),
	}
	return nil
}

func (f *fakePresenceBus) Subscribe(ctx context.Context, _ []string, onEvent func(presence.PresenceEvent)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-f.incoming:
			onEvent(ev)
		}
	}
}

func TestLivePresenceFiltersToAuthorizedRoomsOnly(t *testing.T) {
	fake := &fakePresenceBus{
		published: make(chan presence.PresenceEvent, 8),
		incoming:  make(chan presence.PresenceEvent, 8),
	}
	f := newFixture(t, false, func(opts *Options) {
		opts.Presence = func(_ context.Context, _ *bus.Context) (presence.PresencePublisher, presence.PresenceSubscriber, func(), error) {
			return fake, fake, nil, nil
		}
	})
	ctx := t.Context()

	f.room(t, "allowed-room", false)
	f.room(t, "secret-room", false)

	_, secret := f.allow(t, "worker", false, "allowed-room")
	conn, _, err := websocket.Dial(ctx, strings.Replace(f.server.URL, "http", "ws", 1)+Path, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	writeObj := func(v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatal(err)
		}
	}
	readEvent := func() map[string]any {
		t.Helper()
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, raw, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	writeObj(map[string]any{"op": "hello", "id": "h1", "pass": secret})
	ready := readEvent()
	if ready["event"] != "ready" {
		t.Fatalf("expected ready, got %+v", ready)
	}

	// 1. Publishing presence to an unauthorized room must fail with room_not_allowed.
	writeObj(map[string]any{"op": "presence", "id": "p-deny", "room": "secret-room", "state": "viewing"})
	denied := readEvent()
	if denied["event"] != "error" || denied["code"] != "room_not_allowed" {
		t.Fatalf("expected room_not_allowed, got %+v", denied)
	}

	// 2. Publishing an invalid state (e.g. cursor) must fail with usage.
	writeObj(map[string]any{"op": "presence", "id": "p-bad", "room": "allowed-room", "state": "cursor"})
	bad := readEvent()
	if bad["event"] != "error" || bad["code"] != "usage" {
		t.Fatalf("expected usage error, got %+v", bad)
	}

	// 3. Publishing valid presence to allowed-room succeeds.
	writeObj(map[string]any{"op": "presence", "id": "p-ok", "room": "allowed-room", "state": "composing"})
	okEv := readEvent()
	if okEv["event"] != "done" || okEv["request"] != "p-ok" {
		t.Fatalf("expected done for p-ok, got %+v", okEv)
	}
	select {
	case pubEv := <-fake.published:
		if pubEv.Room != "allowed-room" || pubEv.State != presence.StateComposing {
			t.Fatalf("unexpected published event: %+v", pubEv)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for published presence")
	}

	// 4. Incoming presence for an unauthorized room must be silently filtered out;
	//    only the authorized room's presenceEvent reaches the WebSocket.
	fake.incoming <- presence.PresenceEvent{
		Address:   "alice",
		ActorKind: identity.ActorKindOperator,
		Room:      "secret-room",
		State:     presence.StateViewing,
		ExpiresAt: time.Now().UTC().Add(10 * time.Second),
	}
	fake.incoming <- presence.PresenceEvent{
		Address:   "bob",
		ActorKind: identity.ActorKindAgent,
		Room:      "allowed-room",
		State:     presence.StateViewing,
		ExpiresAt: time.Now().UTC().Add(10 * time.Second),
	}

	ev := readEvent()
	if ev["event"] != "presence" || ev["room"] != "allowed-room" || ev["address"] != "bob" || ev["actor_kind"] != identity.ActorKindAgent || ev["state"] != "viewing" {
		t.Fatalf("expected only allowed-room presenceEvent for bob, got %+v", ev)
	}
}
