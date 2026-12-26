package live

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/Helms-AI/agent-bus/internal/bus"
)

func TestLiveHistoryOpEnforcesPassRoomScope(t *testing.T) {
	f := newFixture(t, false, nil)
	ctx := t.Context()

	f.room(t, "allowed-room", false)
	f.room(t, "other-room", false)

	opts := f.open
	opts.Agent, opts.Host, opts.Session, opts.IdentityWrite, opts.NeedProtocol = "host", "test", "host", true, true
	hostBus, err := bus.Open(ctx, opts)
	if err != nil {
		t.Fatalf("bus.Open(host): %v", err)
	}
	defer func() { _ = hostBus.Close() }()

	for i := 1; i <= 5; i++ {
		if _, err := hostBus.SendTyped(ctx, bus.SendOptions{
			To:      "allowed-room",
			Room:    "allowed-room",
			Marker:  "PROGRESS",
			Subject: "Allowed update",
			Body:    fmt.Sprintf("Allowed msg %d.", i),
		}); err != nil {
			t.Fatalf("send allowed %d: %v", i, err)
		}
	}
	if _, err := hostBus.SendTyped(ctx, bus.SendOptions{
		To:      "other-room",
		Room:    "other-room",
		Marker:  "PROGRESS",
		Subject: "Other update",
		Body:    "Secret other msg.",
	}); err != nil {
		t.Fatalf("send other: %v", err)
	}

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
	readEvent := func(wantReq string) map[string]any {
		t.Helper()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if wantReq == "" || m["request"] == wantReq {
				return m
			}
		}
	}

	writeObj(map[string]any{"op": "hello", "id": "h1", "pass": secret})
	ready := readEvent("")
	if ready["event"] != "ready" {
		t.Fatalf("expected ready, got %+v", ready)
	}

	// Requesting history for a room outside the pass must return room_not_allowed.
	writeObj(map[string]any{"op": "history", "id": "req-deny", "room": "other-room", "limit": 5})
	denied := readEvent("req-deny")
	if denied["event"] != "error" || denied["code"] != "room_not_allowed" {
		t.Fatalf("expected room_not_allowed error, got %+v", denied)
	}

	// Requesting history for allowed-room returns a historyEvent with bounded messages.
	writeObj(map[string]any{"op": "history", "id": "req-ok-1", "room": "allowed-room", "limit": 2})
	ev1 := readEvent("req-ok-1")
	if ev1["event"] != "history" || ev1["room"] != "allowed-room" {
		t.Fatalf("expected history event, got %+v", ev1)
	}
	msgs1, _ := ev1["messages"].([]any)
	if len(msgs1) != 2 || ev1["has_more"] != true {
		t.Fatalf("page 1 messages=%d has_more=%v; want 2, true", len(msgs1), ev1["has_more"])
	}
	nextBefore, _ := ev1["next_before"].(float64)
	if nextBefore <= 0 {
		t.Fatalf("expected next_before > 0, got %+v", ev1)
	}

	// Paginate backward using before_seq.
	writeObj(map[string]any{"op": "history", "id": "req-ok-2", "room": "allowed-room", "before_seq": uint64(nextBefore), "limit": 2})
	ev2 := readEvent("req-ok-2")
	if ev2["event"] != "history" {
		t.Fatalf("expected history event page 2, got %+v", ev2)
	}
	msgs2, _ := ev2["messages"].([]any)
	if len(msgs2) != 2 || ev2["has_more"] != true {
		t.Fatalf("page 2 messages=%d has_more=%v; want 2, true", len(msgs2), ev2["has_more"])
	}
}
