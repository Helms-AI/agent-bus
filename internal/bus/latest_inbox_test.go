package bus

import (
	"testing"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/state"
)

func TestLatestInboxPageDoesNotHideNewArrivalsOrPartialReads(t *testing.T) {
	hub := adapters.NewFakeHub()
	sender := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fake", Agent: "sender", Hub: hub})
	reader := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fake", Agent: "reader", Hub: hub})
	store := &watchStateProbe{Store: state.NewKVState(state.NewMemoryKVRows(), "reader", nil)}
	r := router.New(router.Options{Self: "reader", State: store, Adapters: map[string]adapters.Adapter{"fake": reader}})
	bc := &Context{Router: r, State: store}
	const limit = 250
	var ids []string
	for range limit + 1 {
		post, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: "sender", To: "reader", Marker: "PROGRESS", Subject: "Update", Body: "New information",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sender.Send(t.Context(), post, adapters.SendOptions{}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, post.ID)
	}
	opts := InboxOptions{Peek: true, IncludeHandled: true, Limit: limit, Latest: true}
	check := func(offset int) {
		t.Helper()
		batch, rows, err := bc.Inbox(t.Context(), opts)
		if err != nil || len(rows) != limit {
			t.Fatalf("received %d rows, want %d, err=%v", len(rows), limit, err)
		}
		for i, item := range batch.Messages {
			if item.Handled || item.Envelope.ID != ids[i+offset] {
				t.Fatalf("unexpected row %d for latest=%t", i, opts.Latest)
			}
		}
	}
	check(1)
	store.handledErr = buserr.New("network", "disposition unavailable")
	if batch, rows, err := bc.Inbox(t.Context(), opts); !buserr.HasCode(err, "network") || batch != nil || rows != nil {
		t.Fatalf("partial page returned %d rows with error %v", len(rows), err)
	}
	check(1)
	opts.Latest = false
	check(0)
	if _, _, err := bc.Inbox(t.Context(), InboxOptions{Peek: true, Latest: true}); !buserr.HasCode(err, "usage") {
		t.Fatalf("latest without a limit returned %v", err)
	}
}
