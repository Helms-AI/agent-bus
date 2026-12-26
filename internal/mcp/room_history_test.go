package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
)

func TestMCPRoomHistoryAndJoinReplay(t *testing.T) {
	cwd, _, ownerEnv := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: ownerEnv})
	owner := workflowTool{t: t, server: server, env: ownerEnv}

	guestEnv := maps.Clone(ownerEnv)
	guestEnv["AGENT_BUS_AGENT"] = "hist-guest"
	guestEnv["AGENT_BUS_SESSION_ID"] = "hist-guest-session"
	guest := workflowTool{t: t, server: server, env: guestEnv}

	const pubRoom = "mcp-pub-hist"
	owner.success("room_create", map[string]any{"room": pubRoom, "private": false, "purpose": "History test"})
	for i := 1; i <= 5; i++ {
		owner.success("send", map[string]any{
			"to":      pubRoom,
			"room":    pubRoom,
			"marker":  "PROGRESS",
			"subject": "MCP history",
			"body":    fmt.Sprintf("MCP message %d.", i),
		})
	}

	// Join public room with replay_last=2 -> returns room + last 2 replayed rows.
	joinRaw := guest.success("room_join", map[string]any{"room": pubRoom, "replay_last": 2})
	var jres adapters.JoinRoomResult
	if err := json.Unmarshal([]byte(joinRaw), &jres); err != nil {
		t.Fatalf("unmarshal JoinRoomResult: %v (%s)", err, joinRaw)
	}
	if jres.Room.Name != pubRoom || len(jres.Replayed) != 2 {
		t.Fatalf("unexpected join replay result: %+v", jres)
	}
	if jres.Replayed[0].Envelope.Body != "MCP message 4." || jres.Replayed[1].Envelope.Body != "MCP message 5." {
		t.Fatalf("replayed bodies = [%q, %q]; want 4, 5", jres.Replayed[0].Envelope.Body, jres.Replayed[1].Envelope.Body)
	}

	// Read bounded room_history page backward.
	p1Raw := guest.success("room_history", map[string]any{"room": pubRoom, "limit": 2})
	var p1 adapters.RoomHistoryPage
	if err := json.Unmarshal([]byte(p1Raw), &p1); err != nil {
		t.Fatalf("unmarshal page 1: %v", err)
	}
	if len(p1.Rows) != 2 || !p1.HasMore || p1.NextBefore == 0 {
		t.Fatalf("page 1 = %+v; want 2 rows, has_more=true", p1)
	}

	p2Raw := guest.success("room_history", map[string]any{"room": pubRoom, "before_seq": p1.NextBefore, "limit": 2})
	var p2 adapters.RoomHistoryPage
	if err := json.Unmarshal([]byte(p2Raw), &p2); err != nil {
		t.Fatalf("unmarshal page 2: %v", err)
	}
	if len(p2.Rows) != 2 || !p2.HasMore || p2.Rows[0].Envelope.Body != "MCP message 2." {
		t.Fatalf("page 2 = %+v; want msgs 2..3", p2)
	}

	// Private room rejects replay_last > 0 by default.
	const privRoom = "mcp-priv-hist"
	owner.success("room_create", map[string]any{"room": privRoom, "private": true, "purpose": "Private history test"})
	var guestID struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal([]byte(guest.success("identity_ensure", nil)), &guestID); err != nil {
		t.Fatal(err)
	}
	owner.success("room_invite", map[string]any{"room": privRoom, "agent": guestID.Address})
	_, denied, rpcErr := callToolJSON(t, server, guestEnv, "room_join", map[string]any{"room": privRoom, "replay_last": 5})
	if !denied || rpcErr != nil {
		t.Fatalf("expected private room replay_last=5 refusal, denied=%v rpcErr=%+v", denied, rpcErr)
	}
}
