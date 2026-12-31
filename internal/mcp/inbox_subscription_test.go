package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// The fake hub has a monotonic per-inbox cursor. Exercise the router's
// JetStream resume rules while controlling dropped signals and read latency.
type inboxRoute struct {
	*adapters.FakeAdapter
	positions []string
	afterRead func(read int)
	failure   error
	drop      bool
	watching  bool
}

func (*inboxRoute) Type() string { return "nats" }

func (a *inboxRoute) SubscribeWake(ctx context.Context, wake func()) (func(), error) {
	off, err := a.Subscribe(ctx, adapters.HistoryFilter{}, func(adapters.InboundMessage) {
		if !a.drop {
			wake()
		}
	})
	a.watching = true
	return func() {
		off()
		a.watching = false
	}, err
}

func (a *inboxRoute) History(ctx context.Context, filter adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	a.positions = append(a.positions, filter.Since)
	if a.failure != nil {
		return nil, a.failure
	}
	rows, err := a.FakeAdapter.History(ctx, filter)
	if a.afterRead != nil {
		a.afterRead(len(a.positions))
	}
	return rows, err
}

func syntheticInbox(t *testing.T) (*bus.Context, *inboxRoute, func(marker string)) {
	t.Helper()
	hub := adapters.NewFakeHub()
	sender := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "nats", Agent: "sender", Hub: hub})
	route := &inboxRoute{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "nats", Agent: "reader", Hub: hub})}
	store := state.NewKVState(state.NewMemoryKVRows(), "reader", nil)
	routes := map[string]adapters.Adapter{"nats": route}
	r := router.New(router.Options{Self: "reader", Adapters: routes, State: store})
	bc := &bus.Context{Config: &config.Config{}, Endpoint: "reader", Router: r, Adapters: routes, State: store}
	return bc, route, func(marker string) {
		t.Helper()
		post, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: "sender", To: "reader", Marker: marker, Subject: "Updates", Body: "Review the latest changes.",
		})
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := sender.Send(t.Context(), post, adapters.SendOptions{}); err != nil {
			t.Error(err)
		}
	}
}

func TestInboxSubscriptionResumesAcrossBurstAndMissedSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bc, ad, post := syntheticInbox(t)
		post("PROGRESS")
		start := time.Now()
		ad.afterRead = func(read int) {
			switch read {
			case 1:
				// A burst lands between the baseline snapshot and subscribe returning.
				for range 20 {
					post("PROGRESS")
				}
			case 2:
				// The next message arrives during a slow read, without a wake.
				ad.drop = true
				post("PROGRESS")
				time.Sleep(time.Second)
			case 3:
				if elapsed := time.Since(start); elapsed != 1250*time.Millisecond {
					t.Errorf("missed signal reconciled at %v, want one idle period after the slow read", elapsed)
				}
			case 4:
				ad.failure = buserr.New("lease_held", "mailbox taken over")
			}
		}
		var updates []string
		m := newSubManager(t.Context(), "", func(uri string) { updates = append(updates, uri) }, nil)
		defer m.CloseAll()
		ctx, cancel := context.WithCancel(t.Context())
		if err := m.subscribeInbox(ctx, cancel, URIInboxUnread, bc); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if !slices.Equal(ad.positions, []string{"", "1", "21", "22", "22"}) || !slices.Equal(updates, []string{URIInboxUnread, URIInboxUnread}) {
			t.Fatalf("missed wake recovery produced positions %v and notifications %v", ad.positions, updates)
		}
		if ctx.Err() == nil || ad.watching {
			t.Fatalf("lease loss did not stop reads: %v, %v, %v", ctx.Err(), ad.watching, ad.positions)
		}
	})
}

func TestInboxSubscriptionRetriesHeldAndFailedPages(t *testing.T) {
	bc, ad, post := syntheticInbox(t)
	defer bc.Close()
	if err := json.Unmarshal([]byte(`{"registry":{"agents":{"sender":{},"reader":{"hours":{"tz":"UTC","start":"09:00","end":"17:00"}}}}}`), &bc.Router.RawConfig); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	bc.Router.Now = func() time.Time { return now }
	sub := newInboxSubscription(URIInboxUnread)
	var failures []error
	check := func(wantFresh bool, after string) {
		t.Helper()
		fresh, err := sub.poll(t.Context(), bc, func(err error) { failures = append(failures, err) })
		if err != nil || fresh != wantFresh || sub.filter.After["nats"] != after {
			t.Fatalf("poll returned fresh=%t after=%q error=%v, want %t %q", fresh, sub.filter.After["nats"], err, wantFresh, after)
		}
	}
	post("BLOCKED")
	check(true, "1")
	post("PROGRESS")
	post("BLOCKED")
	check(true, "1")
	ad.failure = buserr.New("network", "unavailable")
	check(false, "1")
	if len(failures) != 1 || !buserr.HasCode(failures[0], "network") {
		t.Fatalf("missing route error: %v", failures)
	}
	ad.failure = nil
	check(false, "1")
	now = now.Add(2 * time.Hour)
	check(true, "3")
	check(false, "3")
	if len(sub.seen) != 0 {
		t.Fatalf("retained %d IDs after page drained", len(sub.seen))
	}
	// A second observer has its own cursor and sees the entire unread set.
	another := newInboxSubscription(URIInboxUnread)
	fresh, err := another.poll(t.Context(), bc, func(err error) { t.Error(err) })
	if err != nil || !fresh || len(another.seen) != 3 || ad.positions[len(ad.positions)-1] != "" {
		t.Fatalf("subscription consumed or shared unread state: %d, %v, %v", len(another.seen), ad.positions, err)
	}
}

func TestInboxSubscriptionRequiresPersonalMailbox(t *testing.T) {
	bc, ad, _ := syntheticInbox(t)
	bc.Identity = &identity.Session{Presence: identity.PresenceViewing}
	m := newSubManager(t.Context(), "", func(string) { t.Error("viewer received a private update") }, nil)
	defer m.CloseAll()
	ctx, cancel := context.WithCancel(t.Context())
	err := m.subscribeInbox(ctx, cancel, URIInboxMentions, bc)
	if !buserr.HasCode(err, "forbidden") || ctx.Err() == nil || ad.watching || len(ad.positions) != 0 {
		t.Fatalf("viewer subscribed to a personal mailbox: %v, %v", err, ad.positions)
	}
}

func TestInboxSubscriptionServesQueuedRoomBeforeTrailingPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bc, ad, post := syntheticInbox(t)
		registry, err := protocol.OpenRegistry(protocol.RegistryOptions{
			Root: t.TempDir(), Store: protocol.NewMemoryProtocolStore(protocol.NewMemoryStoreState()),
		})
		if err != nil {
			t.Fatal(err)
		}
		bc.Protocol = protocol.OpenRuntime(registry)
		bc.Identity = &identity.Session{ActorKind: identity.ActorKindOperator}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		in := roomUpdateRequest{Room: "review", After: natsutil.CursorFor(0), Limit: 10}
		if _, err := ad.CreateRoom(ctx, adapters.CreateRoomInput{Name: in.Room, Private: true}); err != nil {
			t.Fatal(err)
		}
		var notices int
		manager := newSubManager(ctx, "", func(uri string) {
			if uri != URIInboxUnread {
				t.Errorf("unexpected notification: %s", uri)
			}
			notices++
		}, func(_ string, err error) { t.Error(err) })
		defer manager.CloseAll()
		if err := manager.subscribeInbox(ctx, cancel, URIInboxUnread, bc, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for range 12 {
			before, count := len(ad.positions), notices
			started, resume := make(chan struct{}), make(chan struct{})
			ad.afterRead = func(n int) {
				if n == before+1 {
					// A wake after the first history snapshot requires a trailing poll.
					post("PROGRESS")
					close(started)
					<-resume
				} else if ad.positions[n-1] == in.After {
					// Both new arrivals are visible to the same trailing poll.
					post("PROGRESS")
				}
			}
			post("PROGRESS")
			<-started
			reply := make(chan roomUpdateResponse, 1)
			go func() {
				manager.feed.requests <- roomUpdateCall{Ctx: ctx, Input: in, Response: reply}
			}()
			synctest.Wait()
			close(resume)
			got := <-reply
			synctest.Wait()
			if got.Err != nil || got.Page.Reset || len(got.Page.Posts) != 0 || got.Page.Cursor != in.After {
				t.Fatalf("unrelated inbox traffic changed the room read: %v", got.Err)
			}
			reads := ad.positions[before:]
			if len(reads) != 3 || reads[1] != in.After || notices-count != 2 {
				t.Fatalf("want poll, queued room read, one trailing poll and two notices, got %q and %d notices", reads, notices-count)
			}
		}
	})
}
