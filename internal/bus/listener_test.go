package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

// Drop one wake while retaining the actual durable delivery. Require the
// reconnect hint to recover it, well before the periodic fallback.
type wakeProbe struct {
	adapters.Adapter
	drop      atomic.Bool
	dropped   chan struct{}
	positions []string
}

func (p *wakeProbe) SubscribeWake(ctx context.Context, wake func()) (func(), error) {
	return p.Adapter.(adapters.WakeSubscriber).SubscribeWake(ctx, func() {
		if p.drop.CompareAndSwap(true, false) {
			close(p.dropped)
			return
		}
		wake()
	})
}

func (p *wakeProbe) History(ctx context.Context, f adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	p.positions = append(p.positions, f.Since)
	return p.Adapter.History(ctx, f)
}

func TestWatchInboxReconcilesLostWakeOnNATSReconnect(t *testing.T) {
	sender, receiver := conversationPeers(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	bc, err := receiver.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	var cfg conversationConfig
	raw, err := os.ReadFile(receiver.opts.Env["AGENT_BUS_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	client, release, err := bc.Pool.Acquire(ctx, cfg.Adapters["nats"].ClientConfig, bc.Env)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	probe := &wakeProbe{Adapter: bc.Adapters["nats"], dropped: make(chan struct{})}
	bc.Router.Adapters["nats"] = probe
	send := func(body string) string {
		t.Helper()
		sent := messageCall[spi.MessagingSendResult](t, sender, "send", spi.MessagingSendParams{To: "beta", Body: body})
		if !sent.Delivered || sent.MessageID == nil {
			t.Fatalf("send failed: %+v", sent)
		}
		return *sent.MessageID
	}
	first := send("Check the pending message.")
	events := make(chan router.InboxItem, 6)
	done := make(chan error, 1)
	positions := make(map[string]string)
	watchCtx, stop := context.WithCancel(ctx)
	go func() {
		_, err := WatchInbox(watchCtx, bc.Router, WatchOptions{
			Interval: time.Hour, Limit: 3, Filter: router.ReceiveFilter{DryRun: true, After: positions},
			OnBatch: func(batch []router.InboxItem) {
				for _, item := range batch {
					events <- item
				}
			},
		})
		done <- err
		close(done)
	}()
	defer func() { stop(); <-done }()
	wantEvent := func(want string) string {
		t.Helper()
		select {
		case got := <-events:
			if got.Envelope.ID != want || got.Cursor == "" {
				t.Fatalf("unexpected event %s, want %s", got.Envelope.ID, want)
			}
			return got.Cursor
		case <-ctx.Done():
			t.Fatalf("no event for %s before fallback", want)
			return ""
		}
	}
	firstCursor := wantEvent(first)
	probe.drop.Store(true)
	second := send("Recover this message after reconnect.")
	select {
	case <-probe.dropped:
	case <-ctx.Done():
		t.Fatal("the transport wake was never observed")
	}
	if err := client.Conn.ForceReconnect(); err != nil {
		t.Fatal(err)
	}
	secondCursor := wantEvent(second)
	wantEvent(send("Confirm live delivery after reconnect."))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(probe.positions, []string{"", firstCursor, secondCursor}) || len(positions) != 0 {
		t.Fatalf("wrong watch history offsets: %v, caller offsets: %v", probe.positions, positions)
	}
	if inbox := messageCall[spi.MessagingInboxResult](t, receiver, "inbox", spi.MessagingInboxParams{}); len(inbox.Messages) != 3 {
		t.Fatalf("watch consumed a pending message: %d remain", len(inbox.Messages))
	}
}

func TestWatchInboxRenewsAndStopsAfterTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	root := t.TempDir()
	options := identity.EnsureOptions{
		Root: root, CWD: root, Host: "cli", Principal: "beta", Session: "subscriber",
		Directory: identity.NewFileDirectory(t.TempDir()), ConnectionID: "watcher", LeaseTTLMS: 300,
	}
	sess, err := identity.EnsureIdentity(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	r := router.New(router.Options{Self: sess.Address, Identity: sess})
	before := sess.LeaseUntil
	done := make(chan error, 1)
	go func() {
		_, err := WatchInbox(ctx, r, WatchOptions{Interval: time.Hour})
		done <- err
		close(done)
	}()
	defer func() { cancel(); <-done }()
	for {
		row, err := sess.Lookup(sess.ID)
		if err != nil || row == nil {
			t.Fatalf("session lookup: %v", err)
		}
		if row.Lease.Until > before {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("listener did not renew its idle lease")
		case <-time.After(10 * time.Millisecond):
		}
	}
	options.ConnectionID, options.Takeover, options.LeaseTTLMS = "replacement", true, 30000
	if _, err := identity.EnsureIdentity(ctx, options); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !buserr.HasCode(err, "lease_held") {
		t.Fatalf("superseded watcher did not stop: %v", err)
	}
}

func TestWatchInboxRechecksHeldNATSDeliveries(t *testing.T) {
	sender, receiver := conversationPeers(t, true)
	sent := messageCall[spi.MessagingSendResult](t, sender, "send", spi.MessagingSendParams{To: "beta", Body: "Hold this update until morning."})
	if !sent.Delivered || sent.MessageID == nil {
		t.Fatalf("send failed: %+v", sent)
	}
	bc, err := receiver.openContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	peer, err := sender.openContext(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	registry := fmt.Sprintf(`{"registry":{"agents":{%q:{"may_send":"*"},%q:{"may_send":"*","hours":{"tz":"UTC","start":"09:00","end":"17:00"}}}}}`, peer.Endpoint, bc.Endpoint)
	if err := json.Unmarshal([]byte(registry), &bc.Router.RawConfig); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	bc.Router.Now = func() time.Time { return now }
	check, err := bc.Router.Receive(t.Context(), router.ReceiveFilter{DryRun: true, IncludeHandled: true})
	if err != nil || len(check.Messages) != 1 || !check.Messages[0].Held || len(check.WatchAfter) != 0 {
		t.Fatalf("expected one held message and no safe position: %+v, %v", check, err)
	}
	reads := &wakeProbe{Adapter: bc.Adapters["nats"]}
	bc.Router.Adapters["nats"] = reads
	count, err := WatchInbox(t.Context(), bc.Router, WatchOptions{
		Filter: router.ReceiveFilter{DryRun: true}, Interval: 10 * time.Millisecond,
		Deadline: time.Now().Add(2 * time.Second), Once: true,
		OnReady: func() { now = now.Add(2 * time.Hour) },
		OnBatch: func(batch []router.InboxItem) {
			if len(batch) != 1 || batch[0].Envelope.ID != *sent.MessageID {
				t.Fatal("wrong message after quiet hours")
			}
		},
	})
	if err != nil || count != 1 || !slices.Equal(reads.positions, []string{"", ""}) {
		t.Fatalf("must retry held page: count=%d positions=%v err=%v", count, reads.positions, err)
	}
}
