package mcp

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
)

func TestRoomMembershipResourceNotifiesAfterMutation(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	ctx := t.Context()
	writer, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	updates := make(chan string, 1)
	sub := newSubManager(ctx, cwd, func(uri string) { updates <- uri }, nil)
	t.Cleanup(sub.CloseAll)
	if err := sub.Subscribe(ctx, URIRoomMembership, env); err != nil {
		t.Fatal(err)
	}

	res := srv.HandleRequest(ctx, RPCRequest{
		JSONRPC: "2.0", ID: 1, Method: "tools/call",
		Params: map[string]any{"name": "room_create", "arguments": map[string]any{"room": "review"}},
	}, env, nil)
	if _, failed := res["error"]; failed {
		t.Fatalf("room_create: %v", res)
	}

	select {
	case uri := <-updates:
		if uri != URIRoomMembership {
			t.Fatalf("unexpected resource update: %s", uri)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("room membership update not received")
	}
	data, _, _, err := srv.Resources.ReadResource(ctx, env, URIRoomMembership)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot roomMembershipSnapshot
	if err := json.Unmarshal([]byte(data), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Rooms) != 1 || snapshot.Rooms[0].Name != "review" ||
		len(snapshot.Rooms[0].Members) != 1 || snapshot.Rooms[0].Members[0].Address != writer.Endpoint {
		t.Fatalf("unexpected membership: %+v", snapshot)
	}
}

func TestRoomMembershipResourceFollowsPrivateRoomAccessAndArchive(t *testing.T) {
	cwd, _, ownerEnv := setupMCPEnv(t)
	ctx := t.Context()
	open := func(env map[string]string) *bus.Context {
		t.Helper()
		connection, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = connection.Close() })
		return connection
	}
	guestEnv := maps.Clone(ownerEnv)
	guestEnv["AGENT_BUS_AGENT"] = "review-guest"
	guestEnv["AGENT_BUS_SESSION_ID"] = "guest-room-session"
	outsiderEnv := maps.Clone(ownerEnv)
	outsiderEnv["AGENT_BUS_AGENT"] = "review-outsider"
	outsiderEnv["AGENT_BUS_SESSION_ID"] = "outside-room-session"
	owner, guest := open(ownerEnv), open(guestEnv)
	_ = open(outsiderEnv)

	const room = "release-review"
	private := true
	if _, err := owner.Router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: room}, &private); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(ServerOptions{CWD: cwd, Env: ownerEnv})
	read := func(env map[string]string) roomMembershipSnapshot {
		t.Helper()
		data, mime, code, err := srv.Resources.ReadResource(ctx, env, URIRoomMembership)
		if err != nil || code != 0 || mime != "application/json" {
			t.Fatalf("read room membership: MIME=%q code=%d error=%v", mime, code, err)
		}
		var view roomMembershipSnapshot
		if err := json.Unmarshal([]byte(data), &view); err != nil || view.Rooms == nil {
			t.Fatalf("invalid room membership snapshot: %s (%v)", data, err)
		}
		return view
	}
	assertHidden := func(env map[string]string) {
		t.Helper()
		if result := read(env); len(result.Rooms) != 0 {
			t.Fatalf("private room visible to an unauthorized session: %+v", result)
		}
	}
	assertMember := func(view roomMembershipSnapshot, address, status string) {
		t.Helper()
		if len(view.Rooms) != 1 || view.Rooms[0].Name != room {
			t.Fatalf("expected only room %s: %+v", room, view)
		}
		for _, member := range view.Rooms[0].Members {
			if member.Address == address && member.Status == status {
				return
			}
		}
		t.Fatalf("missing %s in status %s: %+v", address, status, view)
	}

	assertHidden(guestEnv)
	assertHidden(outsiderEnv)
	assertMember(read(ownerEnv), owner.Endpoint, "member")
	if _, err := owner.Router.Rooms.Invite(ctx, room, []string{guest.Endpoint}); err != nil {
		t.Fatal(err)
	}
	assertMember(read(ownerEnv), guest.Endpoint, "invited")
	assertMember(read(guestEnv), guest.Endpoint, "invited")
	assertHidden(outsiderEnv)
	if _, err := guest.Router.Rooms.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	assertMember(read(guestEnv), guest.Endpoint, "member")
	assertMember(read(ownerEnv), guest.Endpoint, "member")
	if _, err := owner.Router.Rooms.Archive(ctx, room); err != nil {
		t.Fatal(err)
	}
	assertHidden(ownerEnv)
	assertHidden(guestEnv)
}
