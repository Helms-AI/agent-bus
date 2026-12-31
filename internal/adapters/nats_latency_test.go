package adapters

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// Capture only the test client's side of a disposable loopback connection so
// we can check the sequence of protocol commands without timing the machine.
type rpcTraceDialer struct {
	net.Dialer
	mu     sync.Mutex
	writes bytes.Buffer
}

type rpcTraceConn struct {
	net.Conn
	trace *rpcTraceDialer
}

func (d *rpcTraceDialer) Dial(network, address string) (net.Conn, error) {
	conn, err := d.Dialer.Dial(network, address)
	if err != nil {
		return nil, err
	}
	return &rpcTraceConn{Conn: conn, trace: d}, nil
}

func (c *rpcTraceConn) Write(p []byte) (int, error) {
	c.trace.mu.Lock()
	c.trace.writes.Write(p)
	c.trace.mu.Unlock()
	return c.Conn.Write(p)
}

func (d *rpcTraceDialer) take() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.writes.String()
	d.writes.Reset()
	return s
}

func TestNatsRPCConnectedReadRoundTrips(t *testing.T) {
	url, stop := startAdapterTestNATS(t)
	t.Cleanup(stop)
	ad, err := NewNatsAdapter(NatsOptions{Agent: "reader", WireCodec: wireCodecJSONV1})
	if err != nil {
		t.Fatal(err)
	}
	trace := &rpcTraceDialer{}
	nc, err := nats.Connect(url, nats.SetCustomDialer(trace), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	ad.js = &natsutil.JSClient{Conn: nc}
	ad.release = nc.Close
	t.Cleanup(func() { _ = ad.Close() })
	if _, err := nc.Subscribe(ad.paths.RPC+"*", func(m *nats.Msg) {
		if err := m.Respond([]byte(`{"v":1,"result":{"ok":true}}`)); err != nil {
			t.Errorf("reply: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	// A flush after publishing is independent of the preflight PING.
	for _, tc := range []struct {
		ops       []string
		preflight bool
	}{
		{[]string{"history", "members", "lookup", "list", "tail", "archived_history", "health"}, false},
		{[]string{"send", "join", "leave", "protocol_barrier", "room_seen", "room_reactions", "unknown"}, true},
	} {
		for _, op := range tc.ops {
			trace.take()
			if _, err := ad.RPC(t.Context(), op, struct{}{}); err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			before, _, issued := strings.Cut(trace.take(), "PUB "+ad.paths.RPC)
			if !issued || strings.Contains(before, "PING\r\n") != tc.preflight {
				t.Errorf("%s: published=%t, expected preflight=%t", op, issued, tc.preflight)
			}
		}
	}
	before := nc.Stats().OutMsgs
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ad.Members(ctx, "review"); !buserr.HasCode(err, "nats_unavailable") || nc.Stats().OutMsgs != before {
		t.Fatalf("canceled read should fail without publishing: %v", err)
	}
}

func TestNatsRPCReadDuringReconnectDoesNotQueue(t *testing.T) {
	url, stop := startAdapterTestNATS(t)
	t.Cleanup(stop)
	ad, err := NewNatsAdapter(NatsOptions{Agent: "reader", Config: natsutil.ClientConfig{Servers: []string{url}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ad.Close() })
	client, err := ad.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	disconnected := client.Conn.StatusChanged(nats.RECONNECTING)
	defer client.Conn.RemoveStatusListener(disconnected)
	stop()
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not observe broker shutdown")
	}
	before := client.Conn.Stats().OutMsgs
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := ad.Members(ctx, "review"); !buserr.HasCode(err, "nats_unavailable") || client.Conn.Stats().OutMsgs != before {
		t.Fatalf("disconnected read should fail without publishing: %v", err)
	}
}
