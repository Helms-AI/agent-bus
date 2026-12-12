package bus

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
	"github.com/ryanhelms/agent-bus/internal/state"
)

type slowWatchRoute struct {
	*adapters.FakeAdapter
	start time.Time
	reads []time.Duration
	wake  func()
	burst bool
}

func (r *slowWatchRoute) SubscribeWake(_ context.Context, wake func()) (func(), error) {
	r.wake = wake
	return func() { r.wake = nil }, nil
}

func (r *slowWatchRoute) History(context.Context, adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	r.reads = append(r.reads, time.Since(r.start))
	if len(r.reads) == 2 {
		time.Sleep(600 * time.Millisecond)
		if r.burst {
			for range 5 {
				r.wake()
			}
		}
	}
	return nil, nil
}

func TestWatchFallbackWaitsAfterSlowRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		burst bool
		want  []time.Duration
	}{
		{"idle", false, []time.Duration{0, 250 * time.Millisecond, 1100 * time.Millisecond}},
		{"queued wake", true, []time.Duration{0, 250 * time.Millisecond, 850 * time.Millisecond, 1100 * time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ad := &slowWatchRoute{
					FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fake", Agent: "reader", Hub: adapters.NewFakeHub()}),
					start:       time.Now(), burst: tc.burst,
				}
				r := router.New(router.Options{
					Self: "reader", Adapters: map[string]adapters.Adapter{"fake": ad},
					State: state.NewKVState(state.NewMemoryKVRows(), "reader", nil),
				})
				_, err := WatchInbox(t.Context(), r, WatchOptions{
					Interval: 250 * time.Millisecond, Deadline: ad.start.Add(1200 * time.Millisecond),
				})
				if err != nil || !slices.Equal(ad.reads, tc.want) || ad.wake != nil {
					t.Fatalf("watch reads %v, want %v, subscribed=%t, err=%v", ad.reads, tc.want, ad.wake != nil, err)
				}
			})
		})
	}
}

// Retain real JetStream delivery, admission and room permissions. Count the
// remote calls independently of the latency of the machine running this test.
type watchRouteProbe struct {
	*wakeProbe
	adapters.RoomCapable
	inboxRows, outboxReads, memberReads int
	memberErr                           error
}

func (p *watchRouteProbe) History(ctx context.Context, f adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	rows, err := p.wakeProbe.History(ctx, f)
	if f.Box == "outbox" {
		p.outboxReads++
	} else {
		p.inboxRows += len(rows)
	}
	return rows, err
}

func (p *watchRouteProbe) Members(ctx context.Context, room string) ([]adapters.RoomMember, error) {
	p.memberReads++
	if err := p.memberErr; err != nil {
		p.memberErr = nil
		return nil, err
	}
	return p.RoomCapable.Members(ctx, room)
}

type watchStateProbe struct {
	state.Store
	floors, handled int
	handledErr      error
}

func (p *watchStateProbe) Floor(ctx context.Context, agent, route string) (string, error) {
	p.floors++
	return p.Store.Floor(ctx, agent, route)
}

func (p *watchStateProbe) HandledHow(ctx context.Context, agent, id string) (string, error) {
	p.handled++
	if err := p.handledErr; err != nil {
		p.handledErr = nil
		return "", err
	}
	return p.Store.HandledHow(ctx, agent, id)
}

func (p *watchStateProbe) IsHandled(ctx context.Context, agent, id string) (bool, error) {
	p.handled++
	return p.Store.IsHandled(ctx, agent, id)
}

func watchRoom(t *testing.T) (*Context, *watchRouteProbe, *watchStateProbe, func() string) {
	t.Helper()
	peer := conversationPeerFactory(t, true)
	room := "review"
	sender := joinSPIConversation(t, room, peer("alpha"), true)
	receiver := joinSPIConversation(t, room, peer("beta"), false)
	bc, err := receiver.openContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bc.Close() })
	ad := bc.Router.Adapters["nats"]
	probe := &watchRouteProbe{
		wakeProbe:   &wakeProbe{Adapter: ad, dropped: make(chan struct{})},
		RoomCapable: ad.(adapters.RoomCapable),
	}
	store := &watchStateProbe{Store: bc.Router.State}
	bc.Router.Adapters["nats"], bc.Router.State = probe, store

	send := func() string {
		t.Helper()
		result := sender.post(t, "send", spi.MessagingSendParams{
			To: room, Room: &room, Body: "Review the latest change.", Mentions: []string{receiver.address},
		})
		return *result.MessageID
	}
	return bc, probe, store, send
}

func TestPlainWatchResumesAfterDroppedWakeAndKeepsPeekReadOnly(t *testing.T) {
	bc, probe, store, send := watchRoom(t)
	var want, got []string
	for range 4 {
		want = append(want, send())
	}
	var cursor string
	count, err := WatchInbox(t.Context(), bc.Router, WatchOptions{
		Announce: true, Limit: 5, Interval: 20 * time.Millisecond, Deadline: time.Now().Add(5 * time.Second),
		OnBatch: func(batch []router.InboxItem) {
			for _, row := range batch {
				if !row.SignatureVerified || !row.Mentioned || row.Handled {
					t.Fatalf("unexpected notification: %+v", row)
				}
				got = append(got, row.Envelope.ID)
			}
			if len(got) == 4 {
				cursor = batch[len(batch)-1].Cursor
				probe.drop.Store(true)
				want = append(want, send())
				select {
				case <-probe.dropped:
				case <-time.After(3 * time.Second):
					t.Fatal("expected a wake hint to drop")
				}
			}
		},
	})
	if err != nil || count != 5 || !slices.Equal(got, want) {
		t.Fatalf("watch delivered %v, want %v: %v", got, want, err)
	}
	t.Logf("watch: %d rows, %d member reads, %d handled reads, %d floor reads", probe.inboxRows, probe.memberReads, store.handled, store.floors)
	if cursor == "" || !slices.Equal(probe.positions, []string{"", cursor}) || probe.inboxRows != 5 ||
		probe.memberReads != 2 || store.handled != 5 || store.floors != 1 {
		t.Errorf("watch replayed old state: cursors=%v", probe.positions)
	}

	// The cursor belongs to one watcher. Another reader gets fresh admission
	// and all five unhandled messages, without scanning unrelated sent mail.
	probe.memberReads, store.handled = 0, 0
	rcv, _, err := bc.Inbox(t.Context(), InboxOptions{Peek: true})
	if err != nil || len(rcv.Messages) != 5 {
		t.Fatalf("watch consumed pending messages: %v, %v", rcv, err)
	}
	t.Logf("peek: %d member reads, %d handled reads, %d outbox reads", probe.memberReads, store.handled, probe.outboxReads)
	if probe.memberReads != 1 || store.handled != 5 || probe.outboxReads != 0 {
		t.Error("peek repeated room, disposition or outbox work")
	}
	count, err = WatchInbox(t.Context(), bc.Router, WatchOptions{Announce: true, Deadline: time.Now()})
	if err != nil || count != 0 {
		t.Fatalf("fresh watcher repeated a claimed mention: %d, %v", count, err)
	}
}

func TestWatchRetriesDispositionAndMembershipFailures(t *testing.T) {
	bc, probe, store, send := watchRoom(t)
	first, second, third := send(), send(), send()
	store.handledErr = buserr.New("network", "disposition unavailable")
	probe.memberErr = buserr.New("nats_unavailable", "membership unavailable")
	var got []string
	count, err := WatchInbox(t.Context(), bc.Router, WatchOptions{
		Announce: true, Limit: 3, Interval: 20 * time.Millisecond, Deadline: time.Now().Add(5 * time.Second),
		OnBatch: func(batch []router.InboxItem) {
			for _, row := range batch {
				got = append(got, row.Envelope.ID)
			}
		},
	})
	if err != nil || count != 3 || !slices.Equal(got, []string{third, first, second}) {
		t.Fatalf("expected failed reads to remain pending: %v, %v", got, err)
	}
	if !slices.Equal(probe.positions, []string{"", ""}) || probe.memberReads != 3 {
		t.Fatalf("reused failed reads: positions=%v, membership reads=%d", probe.positions, probe.memberReads)
	}
}
