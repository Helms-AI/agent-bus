package live

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

func readRawEvent(t *testing.T, conn *websocket.Conn, wantReq string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read event (wantReq=%q): %v", wantReq, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal event: %v (%s)", err, raw)
		}
		if wantReq == "" || m["request"] == wantReq {
			return m
		}
	}
}

func writeRawEvent(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("write event: %v", err)
	}
}

func TestViewerPassCannotSendReplyAckOrJoin(t *testing.T) {
	f := newFixture(t, false, nil)
	ctx := t.Context()
	f.room(t, "ops", false)

	// Host posts an initial message so history and watch have content.
	opts := f.open
	opts.Agent, opts.Host, opts.Session, opts.IdentityWrite, opts.NeedProtocol = "host", "test", "host", true, true
	hostBus, err := bus.Open(ctx, opts)
	if err != nil {
		t.Fatalf("bus.Open(host): %v", err)
	}
	defer func() { _ = hostBus.Close() }()
	sent, err := hostBus.SendTyped(ctx, bus.SendOptions{
		To:      "ops",
		Room:    "ops",
		Marker:  "PROGRESS",
		Subject: "Initial",
		Body:    "Hello viewers.",
	})
	if err != nil {
		t.Fatalf("host send: %v", err)
	}

	_, secret, err := f.passes.Create(PassRequest{
		Role:     PassRoleViewer,
		Agent:    "viewer-bot",
		Rooms:    []string{"ops"},
		Lifetime: time.Hour,
	})
	if err != nil {
		t.Fatalf("create viewer pass: %v", err)
	}

	conn, _, err := websocket.Dial(ctx, strings.Replace(f.server.URL, "http", "ws", 1)+Path, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	writeRawEvent(t, conn, map[string]any{"op": "hello", "pass": secret})
	ready := readRawEvent(t, conn, "")
	if ready["event"] != "ready" {
		t.Fatalf("expected ready, got %+v", ready)
	}
	if ready["role"] != string(PassRoleViewer) {
		t.Fatalf("ready.role = %v; want %q", ready["role"], PassRoleViewer)
	}
	if sid, _ := ready["session_id"].(string); sid == "" {
		t.Fatalf("ready.session_id must be non-empty, got %+v", ready)
	}

	// Viewer must NOT be added to room.members.
	members, err := hostBus.Router.Rooms.Members(ctx, "ops")
	if err != nil {
		t.Fatalf("members: %v", err)
	}
	for _, m := range members {
		if strings.Contains(m.Address, "viewer-bot") {
			t.Fatalf("viewer must never join room.members, found %+v", m)
		}
	}

	// Viewer CAN call history on an allowed room.
	writeRawEvent(t, conn, map[string]any{"op": "history", "id": "req-hist", "room": "ops", "limit": 10})
	hist := readRawEvent(t, conn, "req-hist")
	if hist["event"] != "history" {
		t.Fatalf("expected history event, got %+v", hist)
	}
	msgs, _ := hist["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 history message, got %d (%+v)", len(msgs), hist)
	}

	// Viewer MUST reject send, reply, ack, and join with not_allowed.
	for _, tc := range []struct {
		name string
		req  map[string]any
	}{
		{"send", map[string]any{"op": "send", "id": "req-send", "room": "ops", "marker": "PROGRESS", "subject": "No", "body": "Blocked"}},
		{"reply", map[string]any{"op": "reply", "id": "req-reply", "message": sent.Envelope.ID, "body": "Blocked"}},
		{"ack", map[string]any{"op": "ack", "id": "req-ack", "message": sent.Envelope.ID}},
		{"join", map[string]any{"op": "join", "id": "req-join", "room": "ops"}},
	} {
		writeRawEvent(t, conn, tc.req)
		ev := readRawEvent(t, conn, tc.req["id"].(string))
		if ev["event"] != "error" || ev["code"] != "not_allowed" {
			t.Errorf("%s: got %+v; want error with code=not_allowed", tc.name, ev)
		}
	}
}

func TestViewerPassSupportsConcurrentMultiDeviceConnections(t *testing.T) {
	f := newFixture(t, false, nil)
	ctx := t.Context()
	f.room(t, "ops", false)

	opts := f.open
	opts.Agent, opts.Host, opts.Session, opts.IdentityWrite, opts.NeedProtocol = "host", "test", "host", true, true
	hostBus, err := bus.Open(ctx, opts)
	if err != nil {
		t.Fatalf("bus.Open(host): %v", err)
	}
	defer func() { _ = hostBus.Close() }()

	_, secret, err := f.passes.Create(PassRequest{
		Role:     PassRoleViewer,
		Agent:    "viewer-multi",
		Rooms:    []string{"ops"},
		Lifetime: time.Hour,
	})
	if err != nil {
		t.Fatalf("create viewer pass: %v", err)
	}

	wsURL := strings.Replace(f.server.URL, "http", "ws", 1) + Path
	c1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	defer c1.CloseNow()
	writeRawEvent(t, c1, map[string]any{"op": "hello", "pass": secret})
	r1 := readRawEvent(t, c1, "")
	if r1["event"] != "ready" {
		t.Fatalf("tab1 ready: %+v", r1)
	}

	c2, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.CloseNow()
	writeRawEvent(t, c2, map[string]any{"op": "hello", "pass": secret})
	r2 := readRawEvent(t, c2, "")
	if r2["event"] != "ready" {
		t.Fatalf("tab2 ready: %+v", r2)
	}
	if r1["session_id"] == "" || r2["session_id"] == "" || r1["session_id"] == r2["session_id"] {
		t.Fatalf("expected distinct non-empty session_ids, got %v and %v", r1["session_id"], r2["session_id"])
	}

	// Post a live message; BOTH concurrent viewer connections must receive it.
	if _, err := hostBus.SendTyped(ctx, bus.SendOptions{
		To:      "ops",
		Room:    "ops",
		Marker:  "PROGRESS",
		Subject: "Live broadcast",
		Body:    "Multi-device payload.",
	}); err != nil {
		t.Fatalf("host send: %v", err)
	}

	ev1 := readRawEvent(t, c1, "")
	ev2 := readRawEvent(t, c2, "")
	if ev1["event"] != "message" || ev1["body"] != "Multi-device payload." {
		t.Fatalf("tab1 message: %+v", ev1)
	}
	if ev2["event"] != "message" || ev2["body"] != "Multi-device payload." {
		t.Fatalf("tab2 message: %+v", ev2)
	}
	if ev1["position"] != ev2["position"] {
		t.Fatalf("expected identical monotonic position across devices, got %v vs %v", ev1["position"], ev2["position"])
	}
}

func TestAgentPassStillEnforces4409Takeover(t *testing.T) {
	f := newFixture(t, false, nil)
	ctx := t.Context()
	f.room(t, "ops", false)

	// Default role (omitted) must behave as PassRoleAgent with strict 4409 takeover.
	p, secret := f.allow(t, "worker", false, "ops")
	if p.EffectiveRole() != PassRoleAgent {
		t.Fatalf("EffectiveRole = %q; want %q", p.EffectiveRole(), PassRoleAgent)
	}

	wsURL := strings.Replace(f.server.URL, "http", "ws", 1) + Path
	c1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	defer c1.CloseNow()
	writeRawEvent(t, c1, map[string]any{"op": "hello", "pass": secret})
	r1 := readRawEvent(t, c1, "")
	if r1["event"] != "ready" || r1["role"] != string(PassRoleAgent) {
		t.Fatalf("agent ready: %+v", r1)
	}

	c1Closed := make(chan websocket.StatusCode, 1)
	go func() {
		_, _, rerr := c1.Read(context.Background())
		c1Closed <- websocket.CloseStatus(rerr)
	}()

	c2, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer c2.CloseNow()
	writeRawEvent(t, c2, map[string]any{"op": "hello", "pass": secret})
	r2 := readRawEvent(t, c2, "")
	if r2["event"] != "ready" {
		t.Fatalf("agent 2 ready: %+v", r2)
	}

	select {
	case code := <-c1Closed:
		if code != closeReplaced {
			t.Fatalf("first agent connection closed with %d; want 4409", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first agent connection 4409 close")
	}
}

func TestOperatorPassRejectsLifetimeOver24h(t *testing.T) {
	store := NewPassStore(t.TempDir(), nil)

	if _, _, err := store.Create(PassRequest{
		Role:     PassRoleOperator,
		Agent:    "alice",
		Rooms:    []string{"ops"},
		Lifetime: MaxOperatorPassLifetime + time.Second,
	}); err == nil {
		t.Fatal("expected operator pass creation with >24h TTL to fail")
	}

	if _, _, err := store.Create(PassRequest{
		Role:     PassRoleViewer,
		Agent:    "bob",
		Rooms:    []string{"ops"},
		Lifetime: MaxViewerPassLifetime + time.Second,
	}); err == nil {
		t.Fatal("expected viewer pass creation with >30d TTL to fail")
	}

	// Valid operator pass cannot be renewed past 24h.
	opPass, _, err := store.Create(PassRequest{
		Role:     PassRoleOperator,
		Agent:    "alice",
		Rooms:    []string{"ops"},
		Lifetime: 12 * time.Hour,
	})
	if err != nil {
		t.Fatalf("create valid operator pass: %v", err)
	}
	if _, _, err := store.Renew(opPass.ID, MaxOperatorPassLifetime+time.Minute); err == nil {
		t.Fatal("expected operator pass renew >24h to fail")
	}

	// Invalid role must be rejected.
	if _, _, err := store.Create(PassRequest{
		Role:     PassRole("superadmin"),
		Agent:    "mallory",
		Rooms:    []string{"ops"},
		Lifetime: time.Hour,
	}); err == nil {
		t.Fatal("expected unknown role to fail")
	}
}

func TestOperatorPassAttributesVerifiedPersonKind(t *testing.T) {
	f := newFixture(t, false, nil)
	ctx := t.Context()
	f.room(t, "ops", false)

	// Connect an observing agent to verify the operator's message attribution.
	_, agentSecret := f.allow(t, "worker", false, "ops")
	wsURL := strings.Replace(f.server.URL, "http", "ws", 1) + Path
	agentConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial agent: %v", err)
	}
	defer agentConn.CloseNow()
	writeRawEvent(t, agentConn, map[string]any{"op": "hello", "pass": agentSecret})
	_ = readRawEvent(t, agentConn, "")

	opPass, opSecret, err := f.passes.Create(PassRequest{
		Role:     PassRoleOperator,
		Agent:    "casey",
		Rooms:    []string{"ops"},
		Lifetime: 2 * time.Hour,
	})
	if err != nil {
		t.Fatalf("create operator pass: %v", err)
	}

	// Open TWO concurrent operator connections (multi-device).
	op1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial op1: %v", err)
	}
	defer op1.CloseNow()
	writeRawEvent(t, op1, map[string]any{"op": "hello", "pass": opSecret})
	r1 := readRawEvent(t, op1, "")
	if r1["event"] != "ready" || r1["role"] != string(PassRoleOperator) {
		t.Fatalf("op1 ready: %+v", r1)
	}

	op2, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial op2: %v", err)
	}
	defer op2.CloseNow()
	writeRawEvent(t, op2, map[string]any{"op": "hello", "pass": opSecret})
	r2 := readRawEvent(t, op2, "")
	if r2["event"] != "ready" || r2["role"] != string(PassRoleOperator) {
		t.Fatalf("op2 ready: %+v", r2)
	}

	// Verify directory session records operator ActorKind and pass_id audit metadata.
	opts := f.open
	opts.Agent, opts.Host, opts.Session, opts.NoRegister, opts.ReadOnly = "inspector", "test", "inspector", true, true
	inspBus, err := bus.Open(ctx, opts)
	if err != nil {
		t.Fatalf("bus.Open(inspector): %v", err)
	}
	defer func() { _ = inspBus.Close() }()
	sessions, err := identity.ListSessions(ctx, inspBus.Directory, identity.ListOptions{ActorKind: identity.ActorKindOperator})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	foundAudit := false
	for _, s := range sessions {
		if s.Metadata["pass_id"] == opPass.ID && s.ActorKind == identity.ActorKindOperator {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected operator session with metadata pass_id=%q, got %+v", opPass.ID, sessions)
	}

	// Operator sends a message into ops; worker must see sender_kind=="person" and verified==true.
	writeRawEvent(t, op1, map[string]any{
		"op":      "send",
		"id":      "op-msg-1",
		"room":    "ops",
		"marker":  "PROGRESS",
		"subject": "Ship it",
		"body":    "Approved by human operator.",
	})
	done := readRawEvent(t, op1, "op-msg-1")
	if done["event"] != "done" {
		t.Fatalf("expected done, got %+v", done)
	}

	msg := readRawEvent(t, agentConn, "")
	if msg["event"] != "message" {
		t.Fatalf("expected message event, got %+v", msg)
	}
	if msg["sender_kind"] != "person" {
		t.Fatalf("sender_kind = %v; want %q", msg["sender_kind"], "person")
	}
	if msg["verified"] != true {
		t.Fatalf("verified = %v; want true", msg["verified"])
	}
}

func TestOperatorPassRefusesPlainNonLoopbackHTTP(t *testing.T) {
	f := newFixture(t, false, func(opts *Options) {
		opts.BehindProxy = false
	})
	ctx := t.Context()
	f.room(t, "ops", false)

	_, opSecret, err := f.passes.Create(PassRequest{
		Role:     PassRoleOperator,
		Agent:    "casey",
		Rooms:    []string{"ops"},
		Lifetime: time.Hour,
	})
	if err != nil {
		t.Fatalf("create operator pass: %v", err)
	}

	// Wrap gateway so RemoteAddr looks like a non-loopback plain HTTP client.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "198.51.100.42:54321"
		f.gateway.ServeHTTP(w, r)
	}))
	defer srv.Close()

	conn, _, err := websocket.Dial(ctx, strings.Replace(srv.URL, "http", "ws", 1)+Path, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	writeRawEvent(t, conn, map[string]any{"op": "hello", "id": "h1", "pass": opSecret})
	ev := readRawEvent(t, conn, "h1")
	if ev["event"] != "error" || ev["code"] != "unauthorized" {
		t.Fatalf("expected unauthorized error on plain non-loopback HTTP, got %+v", ev)
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _, err = conn.Read(readCtx)
	if websocket.CloseStatus(err) != closeUnauthorized {
		t.Fatalf("expected close 4401, got %v", err)
	}
}
