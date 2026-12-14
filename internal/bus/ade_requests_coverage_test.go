package bus

import (
	"context"
	"encoding/json"
	"errors"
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

// Keep real fake-adapter delivery and the router's durable outbox, injecting
// transport failures only at the calls under test.
type adeRequestsRoute struct {
	*adapters.FakeAdapter
	onSend    func(*envelope.Envelope) error
	onRead    func() error
	subscribe func(func()) (func(), error)
}

func (a *adeRequestsRoute) Send(ctx context.Context, e *envelope.Envelope, opts adapters.SendOptions) (*adapters.SendReceipt, error) {
	if a.onSend != nil {
		if err := a.onSend(e); err != nil {
			return nil, err
		}
	}
	return a.FakeAdapter.Send(ctx, e, opts)
}

func (a *adeRequestsRoute) History(ctx context.Context, f adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	if a.onRead != nil && f.Box == "inbox" {
		if err := a.onRead(); err != nil {
			return nil, err
		}
	}
	return a.FakeAdapter.History(ctx, f)
}

func (a *adeRequestsRoute) SubscribeWake(_ context.Context, wake func()) (func(), error) {
	if a.subscribe == nil {
		return nil, nil
	}
	return a.subscribe(wake)
}

func adeRequestsRouter(t *testing.T, routes ...adapters.Adapter) *router.Router {
	t.Helper()
	opts := router.Options{Self: "beta", State: state.NewFileState(t.TempDir()), Adapters: make(map[string]adapters.Adapter), Now: adeRequestsClock}
	for _, ad := range routes {
		opts.Routes = append(opts.Routes, ad.Name())
		opts.Adapters[ad.Name()] = ad
	}
	return router.New(opts)
}

func adeRequestsClock() time.Time { return time.Date(2026, 1, 12, 12, 0, 0, 0, time.UTC) }

func adeRequestsMessage(t *testing.T, to, marker string, room *string) *envelope.Envelope {
	t.Helper()
	msg, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "alpha", To: to, Room: room, Marker: marker, Subject: "Review changes", Body: "Review the update", TS: adeRequestsClock().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestADERequestsMissingAgentAndState(t *testing.T) {
	ctx := t.Context()
	r := router.New(router.Options{})
	msg := adeRequestsMessage(t, "beta", "QUESTION", nil)
	if err := QueueAck(ctx, r, msg); !buserr.HasCode(err, "no_agent") {
		t.Fatalf("queue: %v", err)
	}
	if sent, failed, err := FlushAcks(ctx, r); !buserr.HasCode(err, "no_agent") || sent != nil || failed != nil {
		t.Fatalf("flush: %v %v %v", sent, failed, err)
	}
	if result, err := Outstanding(ctx, r); !buserr.HasCode(err, "no_agent") || result != nil {
		t.Fatalf("outstanding: %v %v", result, err)
	}
	if n, err := WatchInbox(ctx, r, WatchOptions{}); !buserr.HasCode(err, "no_agent") || n != 0 {
		t.Fatalf("watch: %d %v", n, err)
	}

	r.Self = "beta"
	if err := QueueAck(ctx, r, msg); err != nil {
		t.Fatal(err)
	}
	if sent, failed, err := FlushAcks(ctx, r); err != nil || sent == nil || failed == nil || len(sent)+len(failed) != 0 {
		t.Fatalf("stateless flush: %v %v %v", sent, failed, err)
	}
	root := t.TempDir()
	r.State = state.NewFileState(root)
	if err := QueueAck(ctx, r, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acks"), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if sent, failed, err := FlushAcks(ctx, r); err == nil || sent != nil || failed != nil {
		t.Fatalf("unreadable queue: %v %v %v", sent, failed, err)
	}
}

func TestADERequestsAckRoomScope(t *testing.T) {
	ctx := t.Context()
	hub := adapters.NewFakeHub()
	sender := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "alpha", Hub: hub})
	receiver := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "beta", Hub: hub})
	r := adeRequestsRouter(t, receiver)
	room := "review"
	if _, err := sender.CreateRoom(ctx, adapters.CreateRoomInput{Name: room}); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{room, "beta"} {
		msg := adeRequestsMessage(t, to, "QUESTION", &room)
		for range 2 {
			if err := QueueAck(ctx, r, msg); err != nil {
				t.Fatal(err)
			}
		}
		queued, err := r.State.PendingAcks(ctx, r.Self)
		if err != nil || len(queued) != 1 || queued[0]["reply_to"] != msg.ID {
			t.Fatalf("queued for %s: %v %v", to, queued, err)
		}
		if (to == room && queued[0]["room"] != room) || (to != room && queued[0]["room"] != nil) {
			t.Fatalf("unexpected room context for %s: %v", to, queued)
		}
		sent, failed, err := FlushAcks(ctx, r)
		if err != nil || len(failed) != 0 || len(sent) != 1 || sent[0]["id"] != msg.ID || sent[0]["to"] != "alpha" {
			t.Fatalf("flush %s: sent=%v failed=%v err=%v", to, sent, failed, err)
		}
	}
	rows, err := sender.History(ctx, adapters.HistoryFilter{Box: "inbox"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("inbox: %v %v", rows, err)
	}
	broadcast, direct := rows[0].Envelope, rows[1].Envelope
	if broadcast.Room == nil || *broadcast.Room != room || direct.Room != nil || broadcast.Marker != "ACK" || direct.Marker != "ACK" {
		t.Fatalf("unexpected ACK scope: %+v %+v", broadcast, direct)
	}
}

func TestADERequestsAckRetriesOnlyFailedRoute(t *testing.T) {
	ctx := t.Context()
	primary := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "primary", Agent: "beta"})
	secondary := &adeRequestsRoute{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "secondary", Agent: "beta"})}
	r := adeRequestsRouter(t, primary, secondary)
	msg := adeRequestsMessage(t, "beta", "QUESTION", nil)
	if err := QueueAck(ctx, r, msg); err != nil {
		t.Fatal(err)
	}
	if err := r.State.SetPaused(ctx, "primary", true); err != nil {
		t.Fatal(err)
	}
	secondary.onSend = func(*envelope.Envelope) error { return buserr.New("network", "outage") }
	for _, code := range []string{"paused", "partial"} {
		sent, failed, err := FlushAcks(ctx, r)
		if err != nil || len(sent) != 0 || len(failed) != 1 || failed[0]["id"] != msg.ID || failed[0]["code"] != code {
			t.Fatalf("expected %s: %v %v %v", code, sent, failed, err)
		}
		if err := r.State.SetPaused(ctx, "primary", false); err != nil {
			t.Fatal(err)
		}
	}
	secondary.onSend = nil
	sent, failed, err := FlushAcks(ctx, r)
	if err != nil || len(failed) != 0 || len(sent) != 1 || sent[0]["id"] != msg.ID {
		t.Fatalf("recovery: %v %v %v", sent, failed, err)
	}
	pending, err := r.State.PendingAcks(ctx, r.Self)
	if err != nil || len(pending) != 0 {
		t.Fatalf("remaining queue: %v %v", pending, err)
	}
	for _, route := range r.Adapters {
		rows, err := route.History(ctx, adapters.HistoryFilter{Box: "outbox"})
		if err != nil || len(rows) != 1 || rows[0].Envelope.ReplyTo == nil || *rows[0].Envelope.ReplyTo != msg.ID {
			t.Fatalf("outbox for %s: %v %v", route.Name(), rows, err)
		}
	}
}

func TestADERequestsWatchRouteErrors(t *testing.T) {
	ctx := t.Context()
	paused := &adeRequestsRoute{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "beta", Name: "paused"})}
	paused.subscribe = func(func()) (func(), error) { t.Fatal("subscribed to paused route"); return nil, nil }
	offline := &adeRequestsRoute{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "beta", Name: "offline"})}
	offline.subscribe = func(func()) (func(), error) { return nil, buserr.New("network", "subscription unavailable") }
	offline.onRead = func() error { return buserr.New("network", "history unavailable") }
	r := adeRequestsRouter(t, paused, offline)
	if err := r.State.SetPaused(ctx, "paused", true); err != nil {
		t.Fatal(err)
	}
	result, err := Outstanding(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	failures, ok := result["errors"].([]router.RouteFailure)
	if !ok || len(failures) != 1 || failures[0].Code != "network" || failures[0].Adapter != "offline" {
		t.Fatalf("unexpected route failures: %v", result)
	}

	r.Routes = append(r.Routes, "missing")
	var reported []error
	ready := 0
	opts := WatchOptions{
		Deadline: time.Now().Add(-time.Second),
		OnReady:  func() { ready++ },
		OnError:  func(err error) { reported = append(reported, err) },
	}
	n, err := WatchInbox(ctx, r, opts)
	if err != nil || n != 0 || ready != 1 || len(reported) != 2 || !buserr.HasCode(reported[0], "network") || !buserr.HasCode(reported[1], "network") {
		t.Fatalf("recoverable errors: count=%d ready=%d reports=%v err=%v", n, ready, reported, err)
	}
	offline.subscribe = nil
	offline.onRead = func() error { return buserr.New("lease_held", "new owner") }
	reported = nil
	n, err = WatchInbox(ctx, r, opts)
	if !buserr.HasCode(err, "lease_held") || n != 0 || ready != 1 || len(reported) != 0 {
		t.Fatalf("lease loss: count=%d ready=%d reports=%v err=%v", n, ready, reported, err)
	}
}

func TestADERequestsWatchInvalidFilterWithShortLease(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	session, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{Root: root, CWD: root, Principal: "beta", Session: "test-watch", Host: "cli", LeaseTTLMS: 90})
	if err != nil {
		t.Fatal(err)
	}
	r := router.New(router.Options{Self: session.Address, Identity: session, State: state.NewFileState(root)})
	var reports []error
	n, err := WatchInbox(ctx, r, WatchOptions{
		Filter:   router.ReceiveFilter{Latest: true},
		OnError:  func(e error) { reports = append(reports, e) },
		Deadline: time.Now().Add(-time.Second),
	})
	if n != 0 || err != nil || len(reports) != 1 || !buserr.HasCode(reports[0], "usage") {
		t.Fatalf("invalid latest filter: count=%d reports=%v err=%v", n, reports, err)
	}
}

func adeRequestsInbox(t *testing.T) (*adeRequestsRoute, *adapters.FakeAdapter) {
	t.Helper()
	hub := adapters.NewFakeHub()
	return &adeRequestsRoute{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "beta", Hub: hub})}, adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "alpha", Hub: hub})
}

func TestADERequestsWatchReceiptRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	route, sender := adeRequestsInbox(t)
	r := adeRequestsRouter(t, route)
	var ids []string
	post := func() {
		msg := adeRequestsMessage(t, "beta", "QUESTION", nil)
		if _, err := sender.Send(ctx, msg, adapters.SendOptions{}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, msg.ID)
	}
	for range 6 {
		post()
	}

	// Poll one has six questions but at most five receipt attempts.
	// Poll two retries the failed receipt and picks up the sixth. Poll three
	// sees only repeats and poll four introduces the last new question.
	var wake func()
	closed := 0
	route.subscribe = func(fn func()) (func(), error) { wake = fn; return func() { closed++ }, nil }
	polls := 0
	route.onRead = func() error {
		polls++
		if polls < 4 {
			wake()
			wake()
		} else if polls == 4 {
			post()
		}
		return nil
	}
	attempts := make(map[string]int)
	var attemptPolls []int
	var retryID string
	route.onSend = func(msg *envelope.Envelope) error {
		if msg.Marker != "ACK" || msg.ReplyTo == nil {
			t.Fatalf("unexpected receipt: %+v", msg)
		}
		id := *msg.ReplyTo
		attempts[id]++
		attemptPolls = append(attemptPolls, polls)
		if retryID == "" {
			retryID = id
			return buserr.New("network", "retry")
		}
		return nil
	}
	var batches []int
	seen := make(map[string]int)
	n, err := WatchInbox(ctx, r, WatchOptions{
		Claim: true, Limit: 7, Interval: time.Hour,
		OnBatch: func(items []router.InboxItem) {
			batches = append(batches, len(items))
			for _, it := range items {
				seen[it.Envelope.ID]++
			}
		},
	})
	if err != nil || n != 7 || polls != 4 || closed != 1 || !slices.Equal(batches, []int{6, 1}) {
		t.Fatalf("count=%d polls=%d closes=%d batches=%v err=%v", n, polls, closed, batches, err)
	}
	if !slices.Equal(attemptPolls, []int{1, 1, 1, 1, 1, 2, 2, 4}) {
		t.Fatalf("receipt attempts by poll: %v", attemptPolls)
	}
	for _, id := range ids {
		expected := 1
		if id == retryID {
			expected++
		}
		receipted, err := r.State.IsReceipted(ctx, r.Self, id)
		if err != nil || !receipted || attempts[id] != expected || seen[id] != 1 {
			t.Fatalf("message %s: receipted=%v attempts=%d seen=%d err=%v", id, receipted, attempts[id], seen[id], err)
		}
	}
}

func TestADERequestsWatchCancelledDuringReceipt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	route, sender := adeRequestsInbox(t)
	r := adeRequestsRouter(t, route)
	if _, err := sender.Send(ctx, adeRequestsMessage(t, "beta", "QUESTION", nil), adapters.SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if n, err := WatchInbox(ctx, r, WatchOptions{Once: true, Deadline: time.Now().Add(-time.Second)}); err != nil || n != 1 {
		t.Fatalf("peek without listener: %d %v", n, err)
	}
	route.onSend = func(*envelope.Envelope) error { cancel(); return context.Canceled }
	n, err := WatchInbox(ctx, r, WatchOptions{
		Once: true, Claim: true, Deadline: time.Now().Add(-time.Second),
		OnBatch: func([]router.InboxItem) { t.Fatal("delivered a cancelled batch") },
	})
	if n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("count=%d err=%v", n, err)
	}
}

func TestADERequestsWatchDoesNotReceiptHeldMessages(t *testing.T) {
	ctx := t.Context()
	route, sender := adeRequestsInbox(t)
	r := adeRequestsRouter(t, route)
	var cfg config.Config
	if err := json.Unmarshal([]byte(`{"registry":{"agents":{"alpha":{"may_send":"*"},"beta":{"may_send":"*","hours":{"tz":"UTC","start":"08:00","end":"09:00"}}}}}`), &cfg.Raw); err != nil {
		t.Fatal(err)
	}
	r.RawConfig = cfg.Raw
	if _, err := sender.Send(ctx, adeRequestsMessage(t, "beta", "QUESTION", nil), adapters.SendOptions{}); err != nil {
		t.Fatal(err)
	}
	preview, err := r.Receive(ctx, router.ReceiveFilter{DryRun: true})
	if err != nil || len(preview.Messages) != 1 || !preview.Messages[0].Held {
		t.Fatalf("expected held question: %+v %v", preview, err)
	}
	route.onSend = func(*envelope.Envelope) error { t.Fatal("sent a receipt during quiet hours"); return nil }
	n, err := WatchInbox(ctx, r, WatchOptions{Claim: true, Deadline: time.Now().Add(-time.Second)})
	if n != 0 || err != nil {
		t.Fatalf("count=%d err=%v", n, err)
	}
}
