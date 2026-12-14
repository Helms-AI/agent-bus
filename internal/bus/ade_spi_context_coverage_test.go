package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type adeSPIContextRoute struct {
	*adapters.FakeAdapter
	unavailable string
}

func (a *adeSPIContextRoute) History(ctx context.Context, f adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	if f.Box == a.unavailable {
		return nil, buserr.New("network", "history unavailable")
	}
	return a.FakeAdapter.History(ctx, f)
}

func adeSPIContextFixture(t *testing.T) (*Context, *adeSPIContextRoute, *adapters.FakeAdapter) {
	t.Helper()
	hub := adapters.NewFakeHub()
	peer := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "alpha", Hub: hub})
	route := &adeSPIContextRoute{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "beta", Hub: hub})}
	cfg := &config.Config{Raw: config.BuiltinDefaults()}
	cfg.Raw["root"] = t.TempDir()
	now := func() time.Time { return time.Date(2026, 1, 12, 12, 0, 0, 0, time.UTC) }
	store := state.NewFileState(cfg.Root(), now)
	r := router.New(router.Options{Self: "beta", State: store, Now: now, RawConfig: cfg.Raw, Adapters: map[string]adapters.Adapter{route.Name(): route}})
	return &Context{Config: cfg, Endpoint: r.Self, State: store, Router: r, Now: now}, route, peer
}

func adeSPIContextPost(t *testing.T, sender adapters.Adapter, in envelope.CreateInput) string {
	t.Helper()
	in.From = sender.Agent()
	in.Subject = "Peer subject omitted from context"
	in.Body = "Peer body omitted from context"
	in.TS = "2026-01-12T11:59:00Z"
	msg, err := envelope.CreateEnvelope(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Send(t.Context(), msg, adapters.SendOptions{}); err != nil {
		t.Fatal(err)
	}
	return msg.ID
}

func TestADESPIContextDeferredQuestionAtDeadline(t *testing.T) {
	bc, _, peer := adeSPIContextFixture(t)
	ttl := 60.0
	id := adeSPIContextPost(t, peer, envelope.CreateInput{To: "beta", Marker: "QUESTION", Needs: "answer", TTL: &ttl})
	if _, err := bc.State.MarkDeferred(t.Context(), bc.Endpoint, id); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"- beta unread=1, questions=1, answers=0, mentions=0",
		"- Deferred question from alpha (" + id + ") overdue",
		"- Awaiting replies to 0 requests",
		"- Active sessions=0",
	}
	if got := bc.attentionSummary(t.Context(), false); !slices.Equal(got, want) {
		t.Fatalf("deferred question: %q", got)
	}
	counts := []string{"- Mailbox unread=1, questions=1, answers=0, mentions=0", want[2], want[3]}
	if got := bc.attentionSummary(t.Context(), true); !slices.Equal(got, counts) {
		t.Fatalf("counts should exclude peer details: %q", got)
	}
}

func TestADESPIContextQuietHours(t *testing.T) {
	bc, _, peer := adeSPIContextFixture(t)
	if err := json.Unmarshal([]byte(`{"registry":{"agents":{"alpha":{"may_send":"*"},"beta":{"may_send":"*","hours":{"tz":"UTC","start":"13:00","end":"14:00"}}}}}`), &bc.Config.Raw); err != nil {
		t.Fatal(err)
	}
	id := adeSPIContextPost(t, peer, envelope.CreateInput{To: "beta", Marker: "QUESTION", Needs: "answer"})
	want := []string{"- beta unread=0, questions=0, answers=0, mentions=0", "- Awaiting replies to 0 requests", "- Active sessions=0"}
	if got := bc.attentionSummary(t.Context(), false); !slices.Equal(got, want) {
		t.Fatalf("held item in summary: %q", got)
	}
	start := bc.Now().Add(time.Hour)
	bc.Router.Now = func() time.Time { return start }
	bc.Now = bc.Router.Now
	if got := bc.attentionSummary(t.Context(), false); !slices.Contains(got, "- Answer requested by alpha ("+id+")") {
		t.Fatalf("expected question after quiet hours: %q", got)
	}
}

func TestADESPIContextAnswerCorrelation(t *testing.T) {
	bc, route, peer := adeSPIContextFixture(t)
	q := adeSPIContextPost(t, route, envelope.CreateInput{To: "alpha", Marker: "QUESTION", Needs: "answer", Thread: "review"})
	// A reply to a peer's question has no local parent. A reply to our
	// question must match its thread to count as an answer.
	other := adeSPIContextPost(t, peer, envelope.CreateInput{To: "beta", Marker: "PROGRESS", Thread: "other"})
	answer := func(parent, thread string) string {
		return adeSPIContextPost(t, peer, envelope.CreateInput{To: "beta", Marker: "ANSWER", ReplyTo: &parent, Thread: thread})
	}
	answer(q, "other")
	if got := bc.attentionSummary(t.Context(), false); !slices.Contains(got, "- Waiting on alpha ("+q+")") {
		t.Fatalf("unrelated reply closed question: %q", got)
	}
	matching := answer(q, "review")
	unrelated := answer(other, "other")
	lines := bc.attentionSummary(t.Context(), false)
	if len(lines) != 5 || lines[0] != "- beta unread=4, questions=0, answers=2, mentions=0" || lines[3] != "- Awaiting replies to 0 requests" {
		t.Fatalf("unexpected summary: %q", lines)
	}
	for _, id := range []string{matching, unrelated} {
		if !slices.Contains(lines, "- Answer from alpha ("+id+")") {
			t.Fatalf("missing answer %s: %q", id, lines)
		}
	}
}

func TestADESPIContextUnavailableSources(t *testing.T) {
	bc, route, peer := adeSPIContextFixture(t)
	id := adeSPIContextPost(t, peer, envelope.CreateInput{To: "beta", Marker: "QUESTION", Needs: "answer"})
	route.unavailable = "inbox"
	if got := bc.attentionSummary(t.Context(), false); !slices.Equal(got, []string{"- Mailbox unavailable. Delivery could not be verified."}) {
		t.Fatalf("unverified inbox: %q", got)
	}
	route.unavailable = "outbox"
	want := []string{"- beta unread=1, questions=1, answers=0, mentions=0", "- Answer requested by alpha (" + id + ")", "- Outstanding request status unavailable.", "- Active sessions=0"}
	if got := bc.attentionSummary(t.Context(), false); !slices.Equal(got, want) {
		t.Fatalf("outbox unavailable: %q", got)
	}
	// Simulate a local outbox read error and unavailable directory. The
	// admitted inbox survives and no session count is fabricated.
	route.unavailable = ""
	blocked := filepath.Join(bc.Config.Root(), "submissions")
	if err := os.WriteFile(blocked, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	bc.Directory = identity.NewFileDirectory(blocked)
	if got := bc.attentionSummary(t.Context(), false); !slices.Equal(got, want[:3]) {
		t.Fatalf("storage unavailable: %q", got)
	}
}
