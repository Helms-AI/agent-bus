package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/mcp-kit-go/guards"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestRoomUpdatesFromSubscribedNATSMailbox(t *testing.T) {
	t.Run("account", func(t *testing.T) { checkRoomSubscription(t, false) })
	t.Run("paired", func(t *testing.T) { checkRoomSubscription(t, true) })
}

func checkRoomSubscription(t *testing.T, paired bool) {
	broker, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	defer broker.Shutdown()
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("local broker unavailable")
	}
	client := natsutil.ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: "updates", Provision: true}
	js, err := natsutil.OpenJetStream(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	directory, err := identity.OpenNatsDirectory(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	ready := make(chan struct{})
	auth, err := authority.New(js, authority.Options{Client: client, Directory: directory, Provision: true, OnReady: func() { close(ready) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- auth.Serve(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authority not ready")
	}
	connection := fmt.Sprintf(`{"type":"nats","servers":[%q],"namespace":"updates","provision":true}`, broker.ClientURL())
	cfg := fmt.Sprintf(`{"routes":["nats"],"identity":{"collision_policy":"name"},"adapters":{"nats":%[1]s},"directory":%[1]s,"mailbox":%[1]s}`, connection)
	participant := func(name string) workflowTool {
		home := t.TempDir()
		path := filepath.Join(home, "config.json")
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"HOME": home, "AGENT_BUS_CONFIG": path, "AGENT_BUS_ROOT": filepath.Join(home, "state"), "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": "test-" + name, "AGENT_BUS_AGENT": name, "AGENT_BUS_ACTOR_KIND": "operator", "AGENT_BUS_OPERATOR_HANDLE": name, "AGENT_BUS_OPERATOR_NAME": name}
		if paired && name == "reader" {
			profiles := filepath.Join(home, "profiles")
			if err := os.Mkdir(profiles, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(profiles, "paired.json"), []byte(`{"isolated":true,`+cfg[1:]), 0600); err != nil {
				t.Fatal(err)
			}
			env["AGENT_BUS_PROFILE"] = "paired"
			env["AGENT_BUS_INVITE_SERVER"] = broker.ClientURL()
		}
		return workflowTool{t: t, server: NewServer(ServerOptions{CWD: home, Env: env}), env: env}
	}
	owner, reader := participant("owner"), participant("reader")
	room := map[string]any{"room": "review"}
	owner.success("room_create", map[string]any{"room": "review", "private": true})
	reader.success("identity_ensure", nil)
	owner.success("room_invite", map[string]any{"room": "review", "agent": "reader"})
	reader.success("room_join", room)
	var caps struct {
		Updates bool `json:"room_updates"`
	}
	if raw := reader.success("status", map[string]any{"transport_only": true}); json.Unmarshal([]byte(raw), &caps) != nil || !caps.Updates {
		t.Fatal("NATS subscription capability missing")
	}
	notices := make(chan string, 4)
	sub := newSubManager(ctx, reader.env["HOME"], func(uri string) {
		select {
		case notices <- uri:
		default:
		}
	}, nil)
	defer sub.CloseAll()
	if err := sub.Subscribe(ctx, URIInboxUnread, reader.env); err != nil {
		t.Fatal(err)
	}
	def, ok := reader.server.Tools.Get("room_updates")
	if !ok {
		t.Fatal("missing room_updates")
	}
	read := func(after string, limit int, success bool) roomUpdatePage {
		t.Helper()
		result, _, err := def.Handler(sub.bindRoomFeed(ctx, reader.env), reader.env, map[string]any{"room": "review", "after": after, "limit": limit})
		if (err == nil) != success {
			t.Fatalf("update read success=%t err=%v", success, err)
		}
		if !success {
			return roomUpdatePage{}
		}
		page, ok := result.(roomUpdatePage)
		if !ok {
			t.Fatal("unexpected response type")
		}
		return page
	}
	start := read("", 100, true)
	send := func(id string) {
		owner.success("send", map[string]any{"room": "review", "to": "review", "marker": "PROGRESS", "needs": "none", "subject": "Testing", "body": "Review this change.", "submission_id": id})
	}
	send("first")
	select {
	case <-notices:
	case <-time.After(6 * time.Second):
		t.Fatal("no subscription notification")
	}
	next := read(start.Cursor, 100, true)
	if next.Reset || len(next.Posts) != 1 || next.Posts[0].Subject != "Testing" || !next.Posts[0].SignatureVerified || len(next.Members) != 2 {
		t.Fatalf("unexpected page: %+v", next)
	}
	if dupe := read(next.Cursor, 100, true); dupe.Reset || len(dupe.Posts) != 0 || dupe.Cursor != next.Cursor {
		t.Fatal("unexpected duplicate")
	}
	send("second")
	send("third")
	if overflow := read(next.Cursor, 1, true); !overflow.Reset || len(overflow.Posts) > 0 || overflow.Cursor != next.Cursor {
		t.Fatal("overflow must not advance cursor")
	}
	if burst := read(next.Cursor, 100, true); burst.Reset || len(burst.Posts) != 2 || burst.Posts[0].Cursor >= burst.Posts[1].Cursor {
		t.Fatal("burst order")
	}
	if sub.bindRoomFeed(ctx, owner.env).Value(roomFeedKey{}) != nil {
		t.Fatal("subscription escaped the session")
	}
	// An operator posting through the subscribed MCP session must keep the
	// broker connection, and still honor write guards and room revocation.
	connections := func() uint64 {
		t.Helper()
		stats, err := broker.Varz(nil)
		if err != nil {
			t.Fatal(err)
		}
		return stats.TotalConnections
	}
	post := func(id string, readOnly, allowed bool) string {
		t.Helper()
		args := map[string]any{"room": "review", "to": "review", "marker": "PROGRESS", "needs": "none", "subject": "A note", "body": "Please read this note.", "submission_id": id}
		params := map[string]any{"name": "send", "arguments": args}
		if readOnly {
			params["_meta"] = map[string]any{"headers": map[string]any{guards.ReadOnlyHeader: "true"}}
		}
		response := reader.server.HandleRequest(ctx, RPCRequest{JSONRPC: "2.0", ID: 1, Method: "tools/call", Params: params}, reader.env, sub)
		result, ok := response["result"].(map[string]any)
		if !ok || result["isError"] == allowed {
			t.Fatalf("send allowed=%v: %v", allowed, response)
		}
		if !allowed {
			return ""
		}
		var ack struct {
			Envelope struct {
				ID string `json:"id"`
			} `json:"envelope"`
		}
		raw := result["content"].([]map[string]any)[0]["text"].(string)
		if err := json.Unmarshal([]byte(raw), &ack); err != nil || ack.Envelope.ID == "" {
			t.Fatalf("missing sender receipt %s", raw)
		}
		return ack.Envelope.ID
	}
	// A room switch and the idle roster check use the same subscription.
	for _, check := range []struct {
		tool string
		args map[string]any
	}{
		{"room_list", map[string]any{}},
		{"room_members", room},
		{"room_roster", room},
		{"room_invite_candidates", room},
		{"inbox", map[string]any{"room": "review", "peek": true, "all": true, "latest": true, "limit": 50}},
		{"reactions", room},
		{"identity_list", map[string]any{"actor_kind": "operator"}},
	} {
		before := connections()
		response := reader.server.HandleRequest(ctx, RPCRequest{JSONRPC: "2.0", ID: 3, Method: "tools/call", Params: map[string]any{"name": check.tool, "arguments": check.args}}, reader.env, sub)
		result, ok := response["result"].(map[string]any)
		if !ok || result["isError"] != false {
			t.Fatalf("%s failed: %v", check.tool, response)
		}
		if got := connections(); got != before {
			t.Errorf("%s opened %d extra connections during refresh", check.tool, got-before)
		}
	}
	count := connections()
	post("blocked", true, false)
	firstID := post("warm", false, true)
	if id := post("warm", false, true); id != firstID {
		t.Fatal("one submission produced two messages")
	}
	if got := connections(); got != count {
		t.Errorf("two subscribed note sends opened %d extra broker connections", got-count)
	}
	for _, readback := range []struct {
		name string
		args map[string]any
	}{
		{"room_sent", map[string]any{"room": "review", "limit": float64(1)}},
		{"room_submission_status", map[string]any{"room": "review", "to": "review", "marker": "PROGRESS", "needs": "none", "subject": "A note", "body": "Please read this note.", "submission_id": "warm"}},
	} {
		response := reader.server.HandleRequest(ctx, RPCRequest{JSONRPC: "2.0", ID: 2, Method: "tools/call", Params: map[string]any{"name": readback.name, "arguments": readback.args}}, reader.env, sub)
		res, ok := response["result"].(map[string]any)
		if !ok || res["isError"] != false || !strings.Contains(res["content"].([]map[string]any)[0]["text"].(string), firstID) {
			t.Fatalf("%s did not recover the note: %v", readback.name, response)
		}
		if got := connections(); got != count {
			t.Errorf("%s opened another connection", readback.name)
			count = got
		}
	}
	registry := filepath.Join(reader.env["HOME"], "registry.json")
	if paired {
		registry = filepath.Join(reader.env["HOME"], "profiles", "registries", "paired.json")
		if err := os.MkdirAll(filepath.Dir(registry), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(registry, []byte(`{"agents":{"other":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	post("stale", false, false)
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	reader.success("room_leave", room)
	post("revoked", false, false)
	read(next.Cursor, 100, false)
	sub.Unsubscribe(URIInboxUnread)
	read(next.Cursor, 100, false)
}
