package router

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestTimeoutUsesAbsoluteDeadlineAndRetriesOnlyAfterFailure(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	hub := adapters.NewFakeHub()
	transport := &failingSendFixture{Adapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "sender", Hub: hub})}
	router := New(Options{Self: "sender", State: state.NewFileState(t.TempDir(), clock), Now: clock,
		Routes: []string{"fake"}, Adapters: map[string]adapters.Adapter{"fake": transport}})
	reader := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "reader", Hub: hub})
	deadline := now.Add(15 * time.Second).Format(time.RFC3339Nano)
	ttl := 300.0
	sent, err := router.Send(ctx, SendRequest{
		To: "reader", Thread: "fixture", Marker: "QUESTION", Subject: "Fixture question",
		Body: "Will the check pass?", Needs: "answer", TTL: &ttl,
		Refs: []string{envelope.MessagingReference + (url.Values{"deadline": {deadline}}).Encode()},
	})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	if out, err := router.Timeouts(ctx, true); err != nil || len(out.Timeouts) != 0 {
		t.Fatalf("timeout before absolute deadline: %+v, %v", out, err)
	}
	now = now.Add(6 * time.Second)
	transport.refuse = true
	result, err := router.Timeouts(ctx, true)
	if err != nil || len(result.Timeouts) != 1 || result.Timeouts[0].ID != sent.Envelope.ID ||
		result.Timeouts[0].Posted || result.Timeouts[0].Error == "" {
		t.Fatalf("failed timeout notice incorrectly recorded: %+v, %v", result, err)
	}
	transport.refuse = false
	now = now.Add(90 * time.Second)
	result, err = router.Timeouts(ctx, true)
	if err != nil || len(result.Timeouts) != 1 || !result.Timeouts[0].Posted || !result.Timeouts[0].SentNow {
		t.Fatalf("failed timeout did not resume: %+v, %v", result, err)
	}
	result, err = router.Timeouts(ctx, true)
	if err != nil || len(result.Timeouts) != 1 || !result.Timeouts[0].Posted || result.Timeouts[0].SentNow {
		t.Fatalf("completed timeout was resent: %+v, %v", result, err)
	}
	rows, err := reader.History(ctx, adapters.HistoryFilter{Address: "reader", Box: "inbox"})
	if err != nil || len(rows) != 2 || rows[1].Envelope.Marker != "TIMEOUT" ||
		!strings.Contains(rows[1].Envelope.Body, deadline) || rows[1].Envelope.ReplyTo == nil ||
		*rows[1].Envelope.ReplyTo != sent.Envelope.ID {
		t.Fatalf("recipient did not get one notice with the original deadline: %+v, %v", rows, err)
	}
}
