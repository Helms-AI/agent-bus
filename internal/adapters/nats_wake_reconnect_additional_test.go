package adapters

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestNatsInboxWakeReconcilesOnReconnectAndStaysPrincipalScoped(t *testing.T) {
	startBroker := func(port int) *server.Server {
		t.Helper()
		srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: port, NoLog: true, NoSigs: true})
		if err != nil {
			t.Fatal(err)
		}
		go srv.Start()
		t.Cleanup(srv.Shutdown)
		if !srv.ReadyForConnections(5 * time.Second) {
			t.Fatal("disposable core NATS did not start")
		}
		return srv
	}
	initial := startBroker(-1)
	endpoint, ok := initial.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("broker listener has unexpected address type: %T", initial.Addr())
	}
	cfg := natsutil.ClientConfig{Servers: []string{initial.ClientURL()}, Namespace: "wake-review", TimeoutMS: 1500}
	ad, err := NewNatsAdapter(NatsOptions{Agent: "reader-session", Principal: "reader", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if ad.Name() != "nats" || ad.Type() != "nats" || ad.Agent() != "reader-session" ||
		ad.Principal() != "reader" || !ad.Capabilities().Wake {
		t.Fatalf("unexpected wake descriptor: %q %q %q %q", ad.Name(), ad.Type(), ad.Agent(), ad.Principal())
	}
	t.Cleanup(func() { _ = ad.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wake := make(chan struct{}, 8)
	stop, err := SubscribeInboxWake(ctx, ad, HistoryFilter{Address: "reader-session"}, func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := ad.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publish := func(principal string) {
		t.Helper()
		if err := client.Conn.Publish(ad.paths.Wake+natsutil.AgentToken(principal), nil); err != nil {
			t.Fatal(err)
		}
		if err := client.Conn.FlushTimeout(2 * time.Second); err != nil {
			t.Fatal(err)
		}
	}
	expectWake := func(stage string) {
		t.Helper()
		select {
		case <-wake:
		case <-time.After(4 * time.Second):
			t.Fatalf("no wake for %s", stage)
		}
	}
	expectQuiet := func(stage string) {
		t.Helper()
		select {
		case <-wake:
			t.Fatalf("unexpected wake for %s", stage)
		case <-time.After(75 * time.Millisecond):
		}
	}
	publish("reader-session")
	expectQuiet("endpoint alias outside principal subject")
	publish("reader")
	expectWake("authorized principal before disconnect")

	reconnecting := client.Conn.StatusChanged(nats.RECONNECTING)
	defer client.Conn.RemoveStatusListener(reconnecting)
	initial.Shutdown()
	initial.WaitForShutdown()
	select {
	case <-reconnecting:
	case <-time.After(3 * time.Second):
		t.Fatal("test connection did not detect the broker shutdown")
	}
	_ = startBroker(endpoint.Port)
	expectWake("reconnect without publication")
	if err := client.Conn.FlushTimeout(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	publish("reader")
	expectWake("re-subscribed principal after reconnect")
	stop()
	stop()
	publish("reader")
	expectQuiet("explicitly stopped listener")
	if err := ad.Close(); err != nil {
		t.Fatal(err)
	}
	if stop, err := ad.SubscribeWake(ctx, func() {}); stop != nil || !buserr.HasCode(err, "nats_unavailable") {
		t.Fatalf("closed adapter could subscribe: %v", err)
	}
}
