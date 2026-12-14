package router

import (
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestRouterLatestExactAndAnnouncementShareReadOnlyAdmission(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	first, second := adapters.NewFakeHub(), adapters.NewFakeHub()
	makeRouter := func(agent string) *Router {
		return New(Options{
			Self: agent, Routes: []string{"second", "first", "missing"},
			State: state.NewFileState(t.TempDir(), clock),
			Adapters: map[string]adapters.Adapter{
				"first":  adapters.NewFakeAdapter(adapters.FakeOptions{Name: "first", Agent: agent, Hub: first}),
				"second": adapters.NewFakeAdapter(adapters.FakeOptions{Name: "second", Agent: agent, Hub: second}),
			},
			Now: clock,
		})
	}
	sender, reader := makeRouter("sender"), makeRouter("reader")
	send := func(subject string, routes []string) string {
		t.Helper()
		sender.Routes = routes
		sent, err := sender.Send(ctx, SendRequest{To: reader.Self, Marker: "PROGRESS", Subject: subject, Body: "Status update"})
		if err != nil || len(sent.Receipts) != len(routes) {
			t.Fatalf("send %q = %+v, %v", subject, sent, err)
		}
		now = now.Add(time.Second)
		return sent.Envelope.ID
	}
	old := send("older", []string{"first"})
	duplicate := send("replicated", []string{"first", "second"})
	newest := send("newer", []string{"second"})

	for _, filter := range []ReceiveFilter{
		{Latest: true, Limit: 1},
		{Latest: true, DryRun: true},
		{ExactID: old},
	} {
		if _, err := reader.Receive(ctx, filter); !buserr.HasCode(err, "usage") {
			t.Fatalf("accepted invalid receive filter %+v: %v", filter, err)
		}
	}
	latest, err := reader.Receive(ctx, ReceiveFilter{Latest: true, DryRun: true, Limit: 2})
	if err != nil || len(latest.Messages) != 2 || latest.Messages[0].Envelope.ID != duplicate ||
		latest.Messages[0].Adapter != "first" || latest.Messages[1].Envelope.ID != newest {
		t.Fatalf("unstable latest page: %+v, %v", latest, err)
	}
	if !slices.Equal(reader.Routes, []string{"second", "first", "missing"}) {
		t.Fatalf("peek reordered configured routes: %v", reader.Routes)
	}
	exact, err := reader.Receive(ctx, ReceiveFilter{DryRun: true, ExactID: old})
	if err != nil || len(exact.Messages) != 1 || exact.Messages[0].Envelope.ID != old {
		t.Fatalf("exact lookup = %+v, %v", exact, err)
	}
	if floor, err := reader.State.Floor(ctx, reader.Self, "first"); err != nil || floor != "" {
		t.Fatalf("read-only lookups advanced floor to %q, %v", floor, err)
	}
	firstWake, err := reader.NextAnnouncements(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(firstWake.Messages) != 3 {
		t.Fatalf("initial announcements = %+v, %v", firstWake, err)
	}
	secondWake, err := reader.NextAnnouncements(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(secondWake.Messages) != 0 {
		t.Fatalf("duplicate announcements = %+v, %v", secondWake, err)
	}
	if err := reader.State.SetPaused(ctx, "second", true); err != nil {
		t.Fatal(err)
	}
	reader.Routes = nil
	available, err := reader.Receive(ctx, ReceiveFilter{DryRun: true, Chronological: true})
	if err != nil || len(available.Messages) != 2 || available.Messages[0].Envelope.ID != old {
		t.Fatalf("fallback route set ignored pause: %+v, %v", available, err)
	}
	after, err := reader.Receive(ctx, ReceiveFilter{DryRun: true, After: map[string]string{"first": available.Messages[0].Cursor}})
	if err != nil || len(after.Messages) != 1 || after.Messages[0].Envelope.ID != duplicate {
		t.Fatalf("read-only cursor did not resume: %+v, %v", after, err)
	}
}
