package live

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Helms-AI/agent-bus/internal/bus"
)

func TestSlowViewerTabDoesNotStallSecondViewerTab(t *testing.T) {
	f := newFixture(t, false, nil)
	ctx := t.Context()
	f.room(t, "firehose", false)

	opts := f.open
	opts.Agent, opts.Host, opts.Session, opts.IdentityWrite, opts.NeedProtocol = "host", "test", "host", true, true
	hostBus, err := bus.Open(ctx, opts)
	if err != nil {
		t.Fatalf("bus.Open(host): %v", err)
	}
	defer func() { _ = hostBus.Close() }()

	_, secret, err := f.passes.Create(PassRequest{
		Role:     PassRoleViewer,
		Agent:    "observer",
		Rooms:    []string{"firehose"},
		Lifetime: time.Hour,
	})
	if err != nil {
		t.Fatalf("create viewer pass: %v", err)
	}

	wsURL := strings.Replace(f.server.URL, "http", "ws", 1) + Path

	// Tab 1 connects, reads ready, and NEVER reads again (simulated frozen/slow mobile tab).
	slowTab, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial slowTab: %v", err)
	}
	defer slowTab.CloseNow()
	writeRawEvent(t, slowTab, map[string]any{"op": "hello", "pass": secret})
	if ev := readRawEvent(t, slowTab, ""); ev["event"] != "ready" {
		t.Fatalf("slowTab ready: %+v", ev)
	}

	// Tab 2 connects and actively drains messages.
	fastTab, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial fastTab: %v", err)
	}
	defer fastTab.CloseNow()
	writeRawEvent(t, fastTab, map[string]any{"op": "hello", "pass": secret})
	if ev := readRawEvent(t, fastTab, ""); ev["event"] != "ready" {
		t.Fatalf("fastTab ready: %+v", ev)
	}

	// Burst more than outboundQueueCap (128) messages so slowTab's queue saturates.
	const total = 150
	for i := 1; i <= total; i++ {
		if _, err := hostBus.SendTyped(ctx, bus.SendOptions{
			To:      "firehose",
			Room:    "firehose",
			Marker:  "PROGRESS",
			Subject: fmt.Sprintf("Burst %d", i),
			Body:    fmt.Sprintf("Payload %d %s", i, strings.Repeat("x", 256)),
		}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}

	// Fast tab MUST receive all 150 messages promptly despite slowTab never reading.
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	received := 0
	for received < total {
		_, raw, err := fastTab.Read(readCtx)
		if err != nil {
			t.Fatalf("fastTab stalled after %d/%d messages: %v", received, total, err)
		}
		var ev map[string]any
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if ev["event"] == "message" {
			received++
		}
	}
}
