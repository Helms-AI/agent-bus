package natsutil

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"testing"
	"time"
)

func TestMailboxProbeCancellationClosesHandshake(t *testing.T) {
	// Accept the socket but never send the NATS greeting. Cancellation must
	// interrupt this handshake without waiting for the transport timeout.
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pw := rand.Text()
	done := make(chan error, 1)
	go func() {
		done <- ProbeMailbox(ctx, MailboxProbe{
			Server: "tls://" + listener.Addr().String(), User: "alice", Agent: "reviewer", Password: pw,
		})
	}()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("probe lost cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe left an active broker connection")
	}
}
