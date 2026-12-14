package gateway

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestBrokerRelayEnforcesCapacityAndShutsDownForwardedConnections(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("test broker not ready")
	}
	target, err := url.Parse(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := service{cfg: host.Config{Listen: target.Host}}
	capacity := make(chan struct{}, 1)
	capacity <- struct{}{}
	result := make(chan error, 1)
	go func() { result <- s.serveBroker(ctx, listener, capacity) }()
	dial := func() net.Conn {
		t.Helper()
		connection, err := net.DialTimeout("tcp4", listener.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = connection.Close() })
		if err := connection.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return connection
	}
	read := func(connection net.Conn) (string, error) {
		t.Helper()
		return bufio.NewReader(connection).ReadString('\n')
	}
	if line, err := read(dial()); err == nil || line != "" {
		t.Fatalf("relay at capacity disclosed a broker greeting: %q, %v", line, err)
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("relay at capacity failed to close the connection")
	}
	<-capacity

	admitted := dial()
	if line, err := read(admitted); err != nil || !strings.HasPrefix(line, "INFO ") {
		t.Fatalf("open slot did not forward the broker greeting: %q, %v", line, err)
	}
	cancel()
	if _, err := read(admitted); err == nil {
		t.Fatal("forwarding continued after dispatcher cancellation")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("cancelled forwarder did not close the admitted connection")
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("listener close returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("broker relay failed to exit after listener close")
	}
}
