package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// transportWords must never reach an agent, whatever carries the messages.
var transportWords = regexp.MustCompile(`(?i)nats|jetstream|tls://|127\.0\.0\.1|/state/`)

type fixture struct {
	gateway *Gateway
	server  *httptest.Server
	passes  *PassStore
	open    bus.OpenOptions
	stop    func() // stops the message store, when there is one to stop
}

func startNATS(t *testing.T) (map[string]any, func()) {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("message server not ready")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	block := map[string]any{"type": "nats", "servers": []string{ns.ClientURL()}, "namespace": "livetest", "provision": true}
	cc := natsutil.ClientConfig{Servers: []string{ns.ClientURL()}, Namespace: "livetest", Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cc, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { js.Close() })
	dir, err := identity.OpenNatsDirectory(ctx, cc, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	ready := make(chan struct{}, 1)
	auth, err := authority.New(js, authority.Options{Client: cc, Provision: true, Directory: dir, OnReady: func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	if err := auth.Setup(ctx, true); err != nil {
		t.Fatal(err)
	}
	go func() { _ = auth.Serve(ctx) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authority not ready")
	}
	return block, ns.Shutdown
}

func newFixture(t *testing.T, distributed bool, change func(*Options)) *fixture {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "state")
	cfg := map[string]any{"root": root, "routes": []string{"local"}}
	stop := func() {}
	if distributed {
		var block map[string]any
		block, stop = startNATS(t)
		cfg["routes"], cfg["directory"], cfg["mailbox"] = []string{"nats"}, block, block
		cfg["adapters"] = map[string]any{"nats": block}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	open := bus.OpenOptions{CWD: home, Home: home, Env: map[string]string{
		"HOME": home, "AGENT_BUS_CONFIG": path, "AGENT_BUS_ROOT": root,
		// The gateway must not pass its operator's own session on to agents.
		"AGENT_BUS_AGENT": "gateway-operator", "AGENT_BUS_SESSION_ID": "operator-session",
	}}
	opts := Options{Root: root, Open: open, CheckEvery: 100 * time.Millisecond, Log: func(line string) { t.Log(line) }}
	if change != nil {
		change(&opts)
	}
	g := NewGateway(opts)
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	return &fixture{gateway: g, server: server, passes: g.passes, open: open, stop: stop}
}

func (f *fixture) allow(t *testing.T, agent string, direct bool, rooms ...string) (Pass, string) {
	t.Helper()
	p, text, err := f.passes.Create(PassRequest{Agent: agent, Rooms: rooms, Direct: direct, Lifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return p, text
}

// room creates a room as a separate operator session on the same bus.
func (f *fixture) room(t *testing.T, name string, private bool, invite ...string) {
	t.Helper()
	opts := f.open
	opts.Agent, opts.Host, opts.Session, opts.IdentityWrite, opts.NeedProtocol = "host", "test", "host", true, true
	bc, err := bus.Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if _, err := bc.Router.Rooms.Create(t.Context(), adapters.CreateRoomInput{Name: name, Purpose: "test room", Private: private}, &private); err != nil {
		t.Fatal(err)
	}
	if len(invite) > 0 {
		if _, err := bc.Router.Rooms.Invite(t.Context(), name, invite); err != nil {
			t.Fatal(err)
		}
	}
}

// event holds the fields that tests read from any gateway event.
type event struct {
	Event, Request, Message, Code, ID, From, Room, Body, Address, Text string
	Position                                                           uint64
	Verified, Retryable                                                bool
	Rooms                                                              []RoomState
}

type agent struct {
	t      *testing.T
	conn   *websocket.Conn
	events chan event
	closed chan websocket.StatusCode
	ready  event
	held   []event
}

func (f *fixture) dial(t *testing.T) *agent {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), strings.Replace(f.server.URL, "http", "ws", 1)+Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := &agent{t: t, conn: conn, events: make(chan event, 1000), closed: make(chan websocket.StatusCode, 1)}
	t.Cleanup(func() { _ = conn.CloseNow() })
	go func() {
		for {
			_, raw, err := conn.Read(context.Background())
			if err != nil {
				a.closed <- websocket.CloseStatus(err)
				close(a.events)
				return
			}
			if transportWords.Match(raw) {
				t.Errorf("transport detail reached an agent: %s", raw)
			}
			var e event
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Errorf("bad event: %v", err)
			}
			a.events <- e
		}
	}()
	return a
}

func (f *fixture) connect(t *testing.T, pass string, after uint64) *agent {
	t.Helper()
	a := f.dial(t)
	a.send(Request{Op: "hello", Pass: pass, After: after})
	a.ready = a.until(func(e event) bool { return e.Event == "ready" })
	return a
}

func (a *agent) send(r Request) {
	a.t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.conn.Write(a.t.Context(), websocket.MessageText, raw); err != nil {
		a.t.Fatal(err)
	}
}

// until returns the first matching event and keeps the others for later calls.
func (a *agent) until(match func(event) bool) event {
	a.t.Helper()
	for i, e := range a.held {
		if match(e) {
			a.held = append(a.held[:i], a.held[i+1:]...)
			return e
		}
	}
	timeout := time.After(20 * time.Second)
	for {
		select {
		case e, ok := <-a.events:
			if !ok {
				a.t.Fatal("connection closed early")
			}
			if match(e) {
				return e
			}
			a.held = append(a.held, e)
		case <-timeout:
			a.t.Fatalf("event did not arrive, held %+v", a.held)
		}
	}
}

func (a *agent) request(r Request) event {
	a.t.Helper()
	a.send(r)
	return a.until(func(e event) bool { return (e.Event == "done" || e.Event == "error") && e.Request == r.ID })
}

func (a *agent) ok(r Request) event {
	a.t.Helper()
	e := a.request(r)
	if e.Event != "done" {
		a.t.Fatalf("%s failed: %+v", r.ID, e)
	}
	return e
}

func (a *agent) refused(r Request, code string) {
	a.t.Helper()
	if e := a.request(r); e.Event != "error" || e.Code != code {
		a.t.Fatalf("%s: got %+v, want error %s", r.ID, e, code)
	}
}

func (a *agent) message() event {
	a.t.Helper()
	return a.until(func(e event) bool { return e.Event == "message" })
}

func (a *agent) quiet(d time.Duration) {
	a.t.Helper()
	for _, e := range a.held {
		if e.Event == "message" {
			a.t.Fatalf("unexpected message %+v", e)
		}
	}
	timer := time.After(d)
	for {
		select {
		case e := <-a.events:
			if e.Event == "message" {
				a.t.Fatalf("unexpected message %+v", e)
			}
		case <-timer:
			return
		}
	}
}

func (a *agent) closeCode() websocket.StatusCode {
	a.t.Helper()
	select {
	case code := <-a.closed:
		return code
	case <-time.After(10 * time.Second):
		a.t.Fatal("connection stayed open")
		return 0
	}
}

func post(id, room, body string) Request {
	return Request{Op: "send", ID: id, Room: room, Marker: "PROGRESS", Subject: "Test note", Body: body}
}

// The same behavior is required with and without the distributed store. That
// is what keeps the store replaceable and invisible.
func TestGateway(t *testing.T) {
	for _, store := range []struct {
		name        string
		distributed bool
	}{{"files", false}, {"distributed", true}} {
		t.Run(store.name, func(t *testing.T) {
			f := newFixture(t, store.distributed, nil)
			f.room(t, "ticket-42", false)
			f.room(t, "secret-plans", false)
			_, claudePass := f.allow(t, "claude", false, "ticket-42")
			_, codexPass := f.allow(t, "codex", true, "ticket-42")
			_, outsiderPass := f.allow(t, "outsider", true, "secret-plans")
			claude, codex, outsider := f.connect(t, claudePass, 0), f.connect(t, codexPass, 0), f.connect(t, outsiderPass, 0)
			if len(claude.ready.Rooms) != 1 || !claude.ready.Rooms[0].Joined {
				t.Fatalf("claude did not join its room: %+v", claude.ready)
			}

			var last event
			for i := range 10 {
				claude.ok(post(fmt.Sprintf("m-%d", i), "ticket-42", fmt.Sprintf("Note %d.", i)))
				last = codex.message()
				if last.Position != uint64(i+1) || last.Body != fmt.Sprintf("Note %d.", i) || !last.Verified || last.From != claude.ready.Address || last.Room != "ticket-42" {
					t.Fatalf("message %d: %+v", i, last)
				}
			}

			t.Run("limits", func(t *testing.T) {
				claude.refused(post("x-1", "secret-plans", "Let me in."), "room_not_allowed")
				claude.refused(Request{Op: "join", ID: "x-2", Room: "secret-plans"}, "room_not_allowed")
				claude.refused(Request{Op: "send", ID: "x-3", To: codex.ready.Address, Marker: "PROGRESS", Subject: "Hi", Body: "Hello."}, "direct_not_allowed")
				codex.refused(Request{Op: "send", ID: "x-4", To: "secret-plans", Marker: "PROGRESS", Subject: "Hi", Body: "Hello."}, "unknown_agent")
				outsider.refused(Request{Op: "ack", ID: "x-5", Message: last.ID}, "unknown_message")
				outsider.refused(Request{Op: "reply", ID: "x-6", Message: last.ID, Marker: "ANSWER", Body: "Hello."}, "unknown_message")
				codex.refused(Request{Op: "steal", ID: "x-7"}, "usage")
				codex.refused(Request{Op: "send", ID: "x-8", Room: "ticket-42", Marker: "PROGRESS"}, "invalid_envelope")
				outsider.quiet(300 * time.Millisecond)
			})

			t.Run("retry", func(t *testing.T) {
				first := claude.ok(post("again", "ticket-42", "Only once."))
				second := claude.ok(post("again", "ticket-42", "Only once."))
				if first.Message != second.Message {
					t.Fatalf("a retry created a second message: %s and %s", first.Message, second.Message)
				}
				last = codex.message()
				codex.quiet(1500 * time.Millisecond)
				claude.refused(post("again", "ticket-42", "Something else."), "submission_conflict")
			})

			t.Run("reply", func(t *testing.T) {
				codex.ok(Request{Op: "reply", ID: "r-1", Message: last.ID, Marker: "ANSWER", Body: "Understood."})
				if got := claude.message(); got.Body != "Understood." || got.From != codex.ready.Address {
					t.Fatalf("reply: %+v", got)
				}
				// A pass without direct messages never delivers one.
				codex.ok(Request{Op: "send", ID: "d-1", To: claude.ready.Address, Marker: "PROGRESS", Subject: "Private", Body: "Just you."})
				claude.quiet(1500 * time.Millisecond)
			})

			t.Run("catch up", func(t *testing.T) {
				_ = codex.conn.CloseNow()
				for i := range 5 {
					claude.ok(post(fmt.Sprintf("late-%d", i), "ticket-42", fmt.Sprintf("Late %d.", i)))
				}
				back := f.connect(t, codexPass, last.Position)
				if back.ready.Address != codex.ready.Address {
					t.Fatalf("address changed from %s to %s", codex.ready.Address, back.ready.Address)
				}
				var missed event
				for i := range 5 {
					missed = back.message()
					if missed.Body != fmt.Sprintf("Late %d.", i) || missed.Position != last.Position+uint64(i)+1 {
						t.Fatalf("missed %d: %+v", i, missed)
					}
				}
				back.ok(Request{Op: "ack", ID: "a-1", Message: missed.ID})
				// Without a checkpoint, only messages still open come back, with their old numbers.
				again := f.connect(t, codexPass, 0)
				if code := back.closeCode(); code != closeReplaced {
					t.Fatalf("older connection closed with %d", code)
				}
				if got := again.message(); got.Position != 1 {
					t.Fatalf("replay started at %+v", got)
				}
				for got := again.message(); got.Position < missed.Position-1; got = again.message() {
				}
				again.quiet(1500 * time.Millisecond)
			})
		})
	}
}

func TestGatewayPrivateRoomNeedsAnInvitation(t *testing.T) {
	f := newFixture(t, false, nil)
	f.room(t, "client", true)
	_, text := f.allow(t, "codex", false, "client")
	a := f.connect(t, text, 0)
	if a.ready.Rooms[0].Joined {
		t.Fatal("a pass opened a private room without an invitation")
	}
	a.refused(post("p-1", "client", "Hello."), "not_member")
	f.room(t, "client", true, a.ready.Address)
	a.ok(Request{Op: "join", ID: "p-2", Room: "client"})
	a.ok(post("p-3", "client", "Hello."))
}

func TestGatewayEndsAccessWithThePass(t *testing.T) {
	f := newFixture(t, false, nil)
	f.room(t, "ops", false)
	for _, hello := range []Request{{Op: "hello", Pass: "abl_0011223344556677_guess"}, {Op: "hello"}, {Op: "send", ID: "s", Room: "ops"}} {
		a := f.dial(t)
		a.send(hello)
		if code := a.closeCode(); code != closeUnauthorized {
			t.Fatalf("%+v closed with %d", hello, code)
		}
	}
	pass, old := f.allow(t, "codex", false, "ops")
	a := f.connect(t, old, 0)
	_, renewed, err := f.passes.Renew(pass.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if code := a.closeCode(); code != closeUnauthorized {
		t.Fatalf("renewed pass closed with %d", code)
	}
	b := f.connect(t, renewed, 0)
	if a.ready.Address != b.ready.Address {
		t.Fatal("renewing a pass changed the agent's address")
	}
	if err := f.passes.Revoke(pass.ID); err != nil {
		t.Fatal(err)
	}
	if code := b.closeCode(); code != closeUnauthorized {
		t.Fatalf("revoked pass closed with %d", code)
	}
}

func TestGatewayHidesAnOutage(t *testing.T) {
	f := newFixture(t, true, nil)
	f.room(t, "ops", false)
	_, text := f.allow(t, "codex", false, "ops")
	a := f.connect(t, text, 0)
	f.stop()
	a.send(post("down", "ops", "Anyone there?"))
	got := a.until(func(e event) bool { return e.Event == "error" })
	if !got.Retryable || got.Code != "unavailable" {
		t.Fatalf("outage reported as %+v", got)
	}
}

func TestGatewayBounds(t *testing.T) {
	f := newFixture(t, false, func(o *Options) { o.MaxConnections = 1 })
	f.room(t, "ops", false)
	_, text := f.allow(t, "codex", false, "ops")
	a := f.connect(t, text, 0)
	if _, res, err := websocket.Dial(t.Context(), strings.Replace(f.server.URL, "http", "ws", 1)+Path, nil); err == nil || res == nil || res.StatusCode != 503 {
		t.Fatalf("second connection: %v %v", res, err)
	}
	limited := false
	for i := range 100 {
		a.send(Request{Op: "nothing", ID: fmt.Sprintf("n-%d", i)})
	}
	for range 100 {
		e := a.until(func(e event) bool { return e.Event == "error" })
		limited = limited || e.Code == "too_many_requests"
	}
	if !limited {
		t.Fatal("no request limit")
	}
}

func TestGatewayRefusesOtherWebsites(t *testing.T) {
	f := newFixture(t, false, func(o *Options) { o.Origins = []string{"hq.example.com"} })
	for origin, want := range map[string]int{"https://evil.example.com": 403, "https://hq.example.com": 101} {
		conn, res, _ := websocket.Dial(t.Context(), strings.Replace(f.server.URL, "http", "ws", 1)+Path, &websocket.DialOptions{HTTPHeader: map[string][]string{"Origin": {origin}}})
		if res == nil || res.StatusCode != want {
			t.Fatalf("%s: %v", origin, res)
		}
		if conn != nil {
			_ = conn.CloseNow()
		}
	}
}
