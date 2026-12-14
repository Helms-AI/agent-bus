package bus

import (
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestLatestInboxMergesMatchingRouteTails(t *testing.T) {
	for _, routes := range [][]string{{"east", "west"}, {"west", "east"}} {
		t.Run(routes[0]+"-first", func(t *testing.T) {
			ctx := t.Context()
			readers := make(map[string]adapters.Adapter)
			writers := make(map[string]*adapters.FakeAdapter)
			for _, route := range routes {
				hub := adapters.NewFakeHub()
				readers[route] = adapters.NewFakeAdapter(adapters.FakeOptions{Name: route, Agent: "reader", Hub: hub})
				writers[route] = adapters.NewFakeAdapter(adapters.FakeOptions{Name: route, Agent: "sender", Hub: hub})
			}
			post := func(route, id, ts, marker string) {
				t.Helper()
				msg, err := envelope.CreateEnvelope(envelope.CreateInput{
					ID: id, TS: ts, From: "sender", To: "reader", Marker: marker, Subject: "Update", Body: id,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := writers[route].Send(ctx, msg, adapters.SendOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			post("east", "shared", "2026-01-02T00:00:00Z", "PROGRESS")
			post("west", "shared", "2026-01-02T00:00:00Z", "PROGRESS")
			post("east", "alpha", "2026-01-02T01:00:01+01:00", "PROGRESS")
			post("west", "beta", "2026-01-02T00:00:01Z", "PROGRESS")
			post("west", "middle", "2026-01-02T01:00:02+01:00", "PROGRESS")
			post("east", "newest", "2026-01-02T00:00:03Z", "PROGRESS")
			post("west", "filtered", "2026-01-02T00:00:04Z", "QUESTION")

			store := state.NewKVState(state.NewMemoryKVRows(), "reader", nil)
			r := router.New(router.Options{Self: "reader", Adapters: readers, Routes: routes, State: store})
			bc := &Context{Router: r, State: store}
			page := func(limit int, want ...string) []router.InboxItem {
				t.Helper()
				batch, _, err := bc.Inbox(ctx, InboxOptions{Peek: true, Latest: true, Limit: limit, Markers: []string{"PROGRESS"}})
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, item := range batch.Messages {
					ids = append(ids, item.Envelope.ID)
				}
				if !slices.Equal(ids, want) || len(batch.WatchAfter) != 0 {
					t.Fatalf("latest %d got %v, want %v, watch positions %v", limit, ids, want, batch.WatchAfter)
				}
				return batch.Messages
			}
			page(1, "newest")
			page(3, "beta", "middle", "newest")
			all := page(10, "shared", "alpha", "beta", "middle", "newest")
			if all[4].Adapter != "east" || all[4].Cursor != "3" || all[3].Adapter != "west" || all[3].Cursor != "3" {
				t.Fatalf("lost route-local cursors: %+v", all)
			}
			// The tail must stay in arrival order even if the sender's clock went back.
			post("east", "late", "2026-01-02T00:00:02.5Z", "PROGRESS")
			page(2, "newest", "late")
			if err := r.MarkHandled(ctx, all[4:]); err != nil {
				t.Fatal(err)
			}
			for _, route := range routes {
				if floor, err := store.Floor(ctx, "reader", route); err != nil || floor != "" {
					t.Fatalf("out-of-order ack advanced %s floor to %q: %v", route, floor, err)
				}
			}
			if err := r.MarkHandled(ctx, all[:2]); err != nil {
				t.Fatal(err)
			}
			if floor, err := store.Floor(ctx, "reader", "east"); err != nil || floor != "3" {
				t.Fatalf("east floor = %q after closing gap: %v", floor, err)
			}
			// When timestamps tie, the replicated ID would win a cross-route
			// tie but must not jump ahead of the next delivery on its own route.
			const tied = "2026-01-02T00:00:05Z"
			post("east", "replica", tied, "PROGRESS")
			post("east", "after", tied, "PROGRESS")
			post("west", "replica", tied, "PROGRESS")
			page(1, "after")
			last := page(2, "replica", "after")
			if last[0].Adapter != "east" || last[0].Cursor != "5" || !slices.Equal(r.Routes, routes) {
				t.Fatalf("unstable replica origin or route order: %+v, %v", last[0], r.Routes)
			}
		})
	}
}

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
	metadata := opts
	metadata.MetadataOnly = true
	batch, rows, err := bc.Inbox(t.Context(), metadata)
	if err != nil || batch == nil || len(rows) != limit {
		t.Fatalf("metadata inbox returned %d rows, err=%v", len(rows), err)
	}
	last := rows[limit-1]
	if last["id"] != ids[limit] || last["subject"] != "Update" || last["marker"] != "PROGRESS" {
		t.Fatalf("latest metadata omitted identifiers: %v", last)
	}
	if _, includesBody := last["body"]; includesBody {
		t.Fatal("metadata-only inbox disclosed the post body")
	}
	if batch.Messages[limit-1].Handled {
		t.Fatal("reading latest metadata handled the message")
	}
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
