package live

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dialWithProxyRemote(t *testing.T, g *Gateway, remoteAddr string, headers http.Header) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		g.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.Dial(t.Context(), strings.Replace(srv.URL, "http", "ws", 1)+Path, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func assertClosed4401(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if websocket.CloseStatus(err) != closeUnauthorized {
		t.Fatalf("expected close status 4401, got %v", err)
	}
}

func TestRule2ProxySubjectRejectsUntrustedRemoteIP(t *testing.T) {
	f := newFixture(t, false, func(opts *Options) {
		opts.BehindProxy = true
		opts.TrustProxyCIDRs = []string{"10.0.0.0/8"}
		opts.ProxyUserHeader = "X-Forwarded-User"
	})
	f.room(t, "ops", false)

	_, secret, err := f.passes.Create(PassRequest{
		Role:         PassRoleOperator,
		Agent:        "casey",
		Rooms:        []string{"ops"},
		ProxySubject: "casey@example.com",
		Lifetime:     time.Hour,
	})
	if err != nil {
		t.Fatalf("create pass: %v", err)
	}

	hdr := http.Header{"X-Forwarded-User": []string{"casey@example.com"}}
	conn := dialWithProxyRemote(t, f.gateway, "198.51.100.10:40000", hdr)
	writeRawEvent(t, conn, map[string]any{"op": "hello", "id": "h1", "pass": secret})
	ev := readRawEvent(t, conn, "h1")
	if ev["event"] != "error" || ev["code"] != "unauthorized" {
		t.Fatalf("expected unauthorized error, got %+v", ev)
	}
	assertClosed4401(t, conn)
}

func TestRule2ProxySubjectRejectsUnsetCIDR(t *testing.T) {
	f := newFixture(t, false, func(opts *Options) {
		opts.BehindProxy = true
		// TrustProxyCIDRs intentionally unset -> must fail closed!
		opts.ProxyUserHeader = "X-Forwarded-User"
	})
	f.room(t, "ops", false)

	_, secret, err := f.passes.Create(PassRequest{
		Role:         PassRoleViewer,
		Agent:        "viewer",
		Rooms:        []string{"ops"},
		ProxySubject: "viewer@example.com",
		Lifetime:     time.Hour,
	})
	if err != nil {
		t.Fatalf("create pass: %v", err)
	}

	hdr := http.Header{"X-Forwarded-User": []string{"viewer@example.com"}}
	conn := dialWithProxyRemote(t, f.gateway, "127.0.0.1:40000", hdr)
	writeRawEvent(t, conn, map[string]any{"op": "hello", "id": "h1", "pass": secret})
	ev := readRawEvent(t, conn, "h1")
	if ev["event"] != "error" || ev["code"] != "unauthorized" {
		t.Fatalf("expected unauthorized error, got %+v", ev)
	}
	assertClosed4401(t, conn)
}

func TestRule2ProxySubjectRejectsMismatchedHeader(t *testing.T) {
	f := newFixture(t, false, func(opts *Options) {
		opts.BehindProxy = true
		opts.TrustProxyCIDRs = []string{"10.0.0.0/8"}
		opts.ProxyUserHeader = "X-Forwarded-User"
	})
	f.room(t, "ops", false)

	_, secret, err := f.passes.Create(PassRequest{
		Role:         PassRoleOperator,
		Agent:        "casey",
		Rooms:        []string{"ops"},
		ProxySubject: "casey@example.com",
		Lifetime:     time.Hour,
	})
	if err != nil {
		t.Fatalf("create pass: %v", err)
	}

	hdr := http.Header{"X-Forwarded-User": []string{"mallory@example.com"}}
	conn := dialWithProxyRemote(t, f.gateway, "10.1.2.3:40000", hdr)
	writeRawEvent(t, conn, map[string]any{"op": "hello", "id": "h1", "pass": secret})
	ev := readRawEvent(t, conn, "h1")
	if ev["event"] != "error" || ev["code"] != "unauthorized" {
		t.Fatalf("expected unauthorized error, got %+v", ev)
	}
	assertClosed4401(t, conn)
}

func TestRule2ProxySubjectAllowsTrustedCIDRMatch(t *testing.T) {
	f := newFixture(t, false, func(opts *Options) {
		opts.BehindProxy = true
		opts.TrustProxyCIDRs = []string{"10.0.0.0/8"}
		opts.ProxyUserHeader = "X-Forwarded-User"
	})
	f.room(t, "ops", false)

	_, secret, err := f.passes.Create(PassRequest{
		Role:         PassRoleOperator,
		Agent:        "casey",
		Rooms:        []string{"ops"},
		ProxySubject: "casey@example.com",
		Lifetime:     time.Hour,
	})
	if err != nil {
		t.Fatalf("create pass: %v", err)
	}

	hdr := http.Header{"X-Forwarded-User": []string{"casey@example.com"}}
	conn := dialWithProxyRemote(t, f.gateway, "10.1.2.3:40000", hdr)
	writeRawEvent(t, conn, map[string]any{"op": "hello", "id": "h1", "pass": secret})
	ev := readRawEvent(t, conn, "")
	if ev["event"] != "ready" || ev["role"] != string(PassRoleOperator) {
		t.Fatalf("expected ready event, got %+v", ev)
	}
}
