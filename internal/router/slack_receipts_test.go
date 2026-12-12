package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/state"
)

type slackHistoryPost struct {
	TS   string `json:"ts,omitempty"`
	User string `json:"user"`
	Text string `json:"text"`
}

type slackHistoryPage struct {
	OK       bool               `json:"ok"`
	Messages []slackHistoryPost `json:"messages"`
}

func TestSlackReceiptReplay(t *testing.T) {
	clock := func() time.Time { return time.Unix(1700001000, 0).UTC() }
	wire, err := envelope.CreateEnvelope(envelope.CreateInput{
		ID: "original", From: "agent-a", To: "agent-b", Marker: "QUESTION",
		Subject: "Recent wire time on old post", TS: clock().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	page := slackHistoryPage{OK: true, Messages: []slackHistoryPost{
		{"", "U1000001", "Missing time"},
		{"invalid", "U1000001", "Invalid time"},
		{"1700001000.000001", "U1000001", "Future post"},
		{"1700000999.000001", "U1000001", "Same text"},
		{"1700000003.000123", "", envelope.ToText(wire)},
		{"1700000002.000123", "", "agent-a: QUESTION Bare agent text"},
		{"1700000001.000123", "U1000001", "Same text"},
	}}
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/conversations.history":
			_ = json.NewEncoder(w).Encode(page)
		case "/chat.postMessage":
			posts.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1700001001.000001"}`))
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	ad := adapters.NewSlackAdapter(adapters.SlackOptions{
		Agent: "agent-b", APIBase: server.URL, Channel: "C1000001",
		Env: map[string]string{adapters.SlackEnvBot: "local-test-only"}, Users: map[string]string{"operator": "U1000001"},
	})
	r := New(Options{
		Now: clock, Self: ad.Agent(), State: state.NewFileState(t.TempDir(), clock),
		Adapters: map[string]adapters.Adapter{"slack": ad},
	})
	for pass := 0; pass < 2; pass++ {
		inbox, err := r.Receive(t.Context(), ReceiveFilter{DryRun: true})
		if err != nil || len(inbox.Messages) != 5 {
			t.Fatalf("unexpected history on pass %d: %+v, %v", pass, inbox, err)
		}
		for _, item := range inbox.Messages {
			e := item.Envelope
			if item.Cursor == "1700000003.000123" {
				if e.ID != wire.ID || e.TS != wire.TS {
					t.Fatalf("overwrote wire metadata: %s %s", e.ID, e.TS)
				}
				continue
			}
			if e.ID != "slack:C1000001:"+item.Cursor {
				t.Errorf("unstable Slack ID %q for %s", e.ID, item.Cursor)
			}
			if item.Cursor == "1700000001.000123" && e.TS != "2023-11-14T22:13:21.000123Z" ||
				item.Cursor == "1700000002.000123" && e.TS != "2023-11-14T22:13:22.000123Z" {
				t.Errorf("lost original Slack timestamp: %q", e.TS)
			}
		}
		result, err := r.SendReceipts(t.Context(), inbox.Messages)
		if err != nil {
			t.Fatal(err)
		}
		sent, ok := result["sent"].([]string)
		if !ok || len(sent) != 1-pass || (pass == 0 && sent[0] != "slack:C1000001:1700000999.000001") || posts.Load() != 1 {
			t.Fatalf("expected just one live receipt across both reads, pass %d: %+v (%d posts)", pass, result, posts.Load())
		}
	}
}

func TestReceiptsRequireRecentTimestamp(t *testing.T) {
	clock := func() time.Time { return time.Unix(1700001000, 0).UTC() }
	ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-b", Hub: adapters.NewFakeHub()})
	r := New(Options{
		Now: clock, Self: "agent-b", State: state.NewFileState(t.TempDir(), clock),
		Adapters: map[string]adapters.Adapter{"fake": ad},
	})
	for _, ts := range []string{"", "invalid", clock().Add(time.Nanosecond).Format(time.RFC3339Nano), clock().Add(-receiptMaxAge).Format(time.RFC3339Nano)} {
		item := InboxItem{Adapter: "fake", Envelope: &envelope.Envelope{
			ID: "question", Marker: "QUESTION", From: "agent-a", To: "agent-b", TS: ts,
		}}
		result, err := r.SendReceipts(t.Context(), []InboxItem{item})
		if err != nil {
			t.Fatal(err)
		}
		sent, ok := result["sent"].([]string)
		if !ok || len(sent) != 0 {
			t.Fatalf("sent receipt for invalid or stale timestamp %q: %+v", ts, result)
		}
	}
}
