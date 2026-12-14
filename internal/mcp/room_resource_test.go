package mcp

import (
	"encoding/json"
	"testing"
	"time"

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
