package router

import (
	"context"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestNATSWatchCheckpointDoesNotMarkOrSkipMessages(t *testing.T) {
	broker, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(broker.Shutdown)
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream fixture did not start")
	}

	ctx := t.Context()
	dir := identity.NewFileDirectory(t.TempDir())
	identify := func(agent string) *identity.Session {
		t.Helper()
		root := t.TempDir()
		session, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
			Root: root, CWD: root, Principal: agent, Session: agent + "-session", Host: "codex", Directory: dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	alpha, beta := identify("alpha"), identify("beta")
	cfg := natsutil.ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: "routerwatch", Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	ready := make(chan struct{})
	auth, err := authority.New(js, authority.Options{
		Client: cfg, Provision: true, Directory: dir, OnReady: func() { close(ready) },
		Registry: map[string]any{"agents": map[string]any{
			"alpha": map[string]any{"may_send": "*", "identity_devices": []string{alpha.Device}},
			"beta":  map[string]any{"may_send": "*", "identity_devices": []string{beta.Device}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, stop := context.WithCancel(ctx)
	finished := make(chan error, 1)
	go func() { finished <- auth.Serve(serveCtx) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("authority did not stop")
		}
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}
	newRouter := func(session *identity.Session, principal string) *Router {
		t.Helper()
		ad, err := adapters.NewNatsAdapter(adapters.NatsOptions{
			Agent: session.Mailbox, Principal: principal, Config: cfg, Identity: session,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ad.Close() })
		return New(Options{
			Self: session.Mailbox, Identity: session, Routes: []string{"nats"},
			Adapters: map[string]adapters.Adapter{"nats": ad}, State: state.NewFileState(t.TempDir(), nil),
		})
	}
	sender, recipient := newRouter(alpha, "alpha"), newRouter(beta, "beta")
	send := func(subject string) string {
		t.Helper()
		result, err := sender.Send(ctx, SendRequest{To: recipient.Self, Marker: "PROGRESS", Subject: subject, Body: "Fixture update"})
		if err != nil || len(result.Receipts) != 1 {
			t.Fatalf("NATS send = %+v, %v", result, err)
		}
		return result.Envelope.ID
	}
	first := send("First")
	page, err := recipient.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].Envelope.ID != first || page.Messages[0].Handled ||
		page.WatchAfter["nats"] == "" || page.WatchAfter["nats"] != page.Messages[0].Cursor {
		t.Fatalf("first page did not expose safe cursor for unread delivery: %+v, %v", page, err)
	}
	second := send("Second")
	resumed, err := recipient.Receive(ctx, ReceiveFilter{DryRun: true, After: page.WatchAfter})
	if err != nil || len(resumed.Messages) != 1 || resumed.Messages[0].Envelope.ID != second ||
		resumed.WatchAfter["nats"] == "" || resumed.WatchAfter["nats"] == page.WatchAfter["nats"] {
		t.Fatalf("after-cursor read did not select the newer delivery: %+v, %v", resumed, err)
	}
	latest, err := recipient.Receive(ctx, ReceiveFilter{DryRun: true, Limit: 1, Latest: true})
	if err != nil || len(latest.Messages) != 1 || latest.Messages[0].Envelope.ID != second || len(latest.WatchAfter) != 0 {
		t.Fatalf("bounded latest read exposed a resume cursor: %+v, %v", latest, err)
	}
	unread, err := recipient.Receive(ctx, ReceiveFilter{})
	if err != nil || len(unread.Messages) != 2 || unread.Messages[0].Envelope.ID != first || unread.Messages[0].Handled {
		t.Fatalf("read-only watch changed unread state: %+v, %v", unread, err)
	}
}
