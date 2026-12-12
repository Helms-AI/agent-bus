package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/onboarding/host"
)

func sample() binding {
	return binding{Login: "guest", Deadline: time.Now().Add(time.Minute), Device: device{
		User: 99, StableID: "one", Name: "test", MachineAuthorized: true, Machine: strings.Repeat("a", 40), Addresses: []netip.Prefix{netip.MustParsePrefix("192.0.2.3/32")},
	}}
}

func TestBinding(t *testing.T) {
	g := sample()
	ip := netip.MustParseAddr("192.0.2.3")
	var w identity
	w.Node = g.Device
	w.UserProfile.ID = 99
	if !g.match(ip, w) {
		t.Fatal("pinned peer rejected")
	}
	if g.match(ip.Next(), w) {
		t.Fatal("other IP admitted")
	}
	for _, edit := range []func(*identity){func(a *identity) { a.Node.StableID = "changed" },
		func(a *identity) { a.Node.Machine = "other" },
		func(a *identity) { a.Node.MachineAuthorized = false },
		func(a *identity) { a.UserProfile.ID++ },
		func(a *identity) { a.Node.User++ }} {
		other := w
		edit(&other)
		if g.match(ip, other) {
			t.Fatal("changed device admitted")
		}
	}
}

func TestSingleUse(t *testing.T) {
	g := sample()
	root := privateRoot(t)
	p := &pickup{root: root, host: "host.test", authority: "host.test:4443", issued: func(login string) bool { return login == "guest" }, validate: func(_ context.Context, peer netip.Addr) (binding, error) {
		if !g.Device.allowed(peer) {
			return binding{}, denied
		}
		return g, nil
	}}
	pass := rand.Text()
	if err := exclusive(root, "broker.env", []byte("NATS_PASS_GUEST="+pass+"\n")); err != nil {
		t.Fatal(err)
	}
	req := func() *http.Request {
		r := httptest.NewRequest("POST", "https://host.test:4443/pickup", nil)
		r.Header.Set("X-Agent-Bus-Claim", g.Login)
		r.RemoteAddr = "192.0.2.3:32123"
		r.TLS = &tls.ConnectionState{ServerName: "host.test"}
		return r
	}
	for _, edit := range []func(*http.Request){
		func(r *http.Request) { r.RemoteAddr = "192.0.2.9:32123" },
		func(r *http.Request) { r.TLS = nil },
		func(r *http.Request) { r.Method = "GET" },
		func(r *http.Request) { r.Header.Del("X-Agent-Bus-Claim") },
		func(r *http.Request) { r.Header.Set("X-Agent-Bus-Claim", "other") },
		func(r *http.Request) { r.Host = "other" },
		func(r *http.Request) { r.URL.RawQuery = "extra=1" },
		func(r *http.Request) { r.Header.Set("Origin", "https://other.test") },
	} {
		w := httptest.NewRecorder()
		r := req()
		edit(r)
		p.ServeHTTP(w, r)
		if w.Code == 200 || strings.Contains(w.Body.String(), pass) {
			t.Fatal("unauthorized delivery")
		}
	}
	now := g.Deadline
	g.Deadline = time.Now().Add(-time.Second)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req())
	if w.Code == 200 {
		t.Fatal("expired")
	}
	g.Deadline = now
	var group sync.WaitGroup
	var hits atomic.Int32
	for range 18 {
		group.Go(func() {
			w := httptest.NewRecorder()
			p.ServeHTTP(w, req())
			if w.Code == 200 && w.Body.String() == pass && w.Header().Get("Cache-Control") == "no-store" {
				hits.Add(1)
			}
		})
	}
	group.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected exactly one delivery, got %d", hits.Load())
	}
	if _, e := root.Stat(consumedPath(g.Login)); e != nil {
		t.Fatal("missing claim marker")
	}
}

func TestRestrictedRelay(t *testing.T) {
	listen := func() net.Listener {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	front, back := listen(), listen()
	var calls atomic.Int32
	gate := relay{front, t.Context(), func(context.Context, netip.Addr) (binding, error) {
		if calls.Add(1) == 1 {
			return binding{}, denied
		}
		return sample(), nil
	}, false}
	go func() {
		c, e := gate.Accept()
		if e == nil {
			forward(gate.ctx, c, back.Addr().String(), gate.authorize)
		}
	}()
	go func() {
		c, e := back.Accept()
		if e == nil {
			defer c.Close()
			_, _ = io.Copy(c, c)
		}
	}()
	for i := range 2 {
		conn, e := net.DialTimeout("tcp4", front.Addr().String(), 2*time.Second)
		if e != nil {
			t.Fatal(e)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = conn.Write([]byte("test"))
		b := make([]byte, 4)
		_, e = io.ReadFull(conn, b)
		_ = conn.Close()
		if i == 0 && e == nil || i == 1 && (e != nil || string(b) != "test") {
			t.Fatal("unexpected relay result")
		}
	}
}

func privateRoot(t *testing.T) *os.Root {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := root.Mkdir("devices", 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

type fakeDirectory struct{ user identity }

func (f fakeDirectory) status(context.Context) (network, error) {
	var n network
	n.BackendState = "Running"
	n.Self.DNSName = "host.test."
	return n, nil
}
func (f fakeDirectory) lookup(context.Context, netip.Addr) (identity, error) { return f.user, nil }

func TestPairScopeAndReplay(t *testing.T) {
	root := privateRoot(t)
	var f fakeDirectory
	d := sample().Device
	f.user.Node = d
	f.user.UserProfile.ID = d.User
	f.user.UserProfile.LoginName = "visitor@example.test"
	cfg := host.Config{Name: "sample", StateDir: root.Name(), ServerName: "host.test", Owner: "owner", Listen: "127.0.0.1:4499", Namespace: "team", Room: "release", LocalAgents: []string{"reviewer"}}
	type inventory struct {
		Host   host.Config  `json:"host"`
		Guests []host.Guest `json:"guests"`
	}
	doc, err := json.Marshal(inventory{cfg, []host.Guest{{Login: "guest", Agents: []string{"guest", "tester"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = exclusive(root, "guests.json", doc); err != nil {
		t.Fatal(err)
	}
	pw := rand.Text()
	if err = exclusive(root, "broker.env", []byte("NATS_PASS_GUEST="+pw+"\n")); err != nil {
		t.Fatal(err)
	}
	s := service{registry{root, f}, cfg, "4499", "4443"}
	req := pairRequest{"guest", "visitor@example.test", "test", d.Addresses[0].Addr(), false}
	for _, edit := range []func(*pairRequest){
		func(r *pairRequest) { r.login = "owner" },
		func(r *pairRequest) { r.login = "reviewer" },
		func(r *pairRequest) { r.login = "ops" },
		func(r *pairRequest) { r.device = "unconfirmed" },
		func(r *pairRequest) { r.account = "visitor" },
		func(r *pairRequest) { r.address = r.address.Next() },
	} {
		other := req
		edit(&other)
		if _, err = s.prepare(t.Context(), other, nil); err == nil {
			t.Fatal("invalid destination permitted")
		}
	}
	plan, err := s.prepare(t.Context(), req, nil)
	if err != nil || plan.Paired || plan.Created || plan.Expires != nil {
		t.Fatalf("invalid dry run %v", err)
	}
	if _, err = s.verify(t.Context(), req.address); err == nil {
		t.Fatal("preview authorized access")
	}
	req.apply = true
	first, err := s.prepare(t.Context(), req, nil)
	if err != nil || !first.Paired || !first.Created || first.Consumed || first.Expires == nil || first.Invitation.Room != cfg.Room {
		t.Fatalf("pair %v", err)
	}
	if _, err = s.verify(t.Context(), req.address); err != nil {
		t.Fatal(err)
	}
	if err = exclusive(root, consumedPath(req.login), nil); err != nil {
		t.Fatal(err)
	}
	again, err := s.prepare(t.Context(), req, nil)
	if err != nil || again.Created || !again.Consumed || again.Expires == nil || !again.Expires.Equal(*first.Expires) {
		t.Fatal("repeat issued new pickup")
	}
	data, err := json.Marshal(again)
	if err != nil || strings.Contains(string(data), pw) || strings.Contains(string(data), d.Machine) {
		t.Fatal("private material returned")
	}
}
