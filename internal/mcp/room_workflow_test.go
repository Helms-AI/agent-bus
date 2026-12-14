package mcp

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
)

func TestMCPRoomMembershipUpdateLeaveAndArchive(t *testing.T) {
	cwd, _, ownerEnv := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: ownerEnv})
	owner := workflowTool{t: t, server: server, env: ownerEnv}
	guestEnv := maps.Clone(ownerEnv)
	guestEnv["AGENT_BUS_AGENT"] = "room-guest"
	guestEnv["AGENT_BUS_SESSION_ID"] = "room-guest-session"
	guest := workflowTool{t: t, server: server, env: guestEnv}

	const room = "fixture-review"
	const reference = "https://docs.example.test/review"
	roomArgs := map[string]any{"room": room}
	owner.success("room_create", map[string]any{
		"room": room, "private": true, "subject": "Release review", "purpose": "Initial purpose",
	})
	addr := func(agent workflowTool) string {
		t.Helper()
		var got struct {
			Address string `json:"address"`
		}
		if err := json.Unmarshal([]byte(agent.success("identity_ensure", nil)), &got); err != nil || got.Address == "" {
			t.Fatalf("identity address missing: %v", err)
		}
		return got.Address
	}
	guestAddress := addr(guest)
	_, denied, rpcErr := callToolJSON(t, server, guestEnv, "room_join", roomArgs)
	if !denied || rpcErr != nil {
		t.Fatalf("private room admitted uninvited guest: tool error=%v RPC error=%+v", denied, rpcErr)
	}

	owner.success("room_invite", map[string]any{"room": room, "agent": guestAddress, "agents": []any{guestAddress}})
	guest.success("room_join", roomArgs)
	checkMembership := func(present bool) {
		t.Helper()
		snapshot, mime, code, err := server.Resources.ReadResource(t.Context(), ownerEnv, URIRoomMembership)
		if err != nil || code != 0 || mime != "application/json" {
			t.Fatalf("membership resource failed: code=%d MIME=%q %v", code, mime, err)
		}
		var view roomMembershipSnapshot
		if err := json.Unmarshal([]byte(snapshot), &view); err != nil || len(view.Rooms) != 1 || view.Rooms[0].Name != room {
			t.Fatalf("invalid room membership snapshot: %s", snapshot)
		}
		found := false
		for _, member := range view.Rooms[0].Members {
			if member.Address == guestAddress && member.Status == "member" {
				found = true
			}
		}
		if found != present {
			t.Fatalf("guest membership = %v, want %v", found, present)
		}
	}
	checkMembership(true)
	guest.success("room_leave", roomArgs)
	checkMembership(false)

	updated := owner.success("room_update", map[string]any{
		"room": room, "purpose": "Updated purpose", "subject": "Final review", "refs": []any{reference},
	})
	var info adapters.Room
	if err := json.Unmarshal([]byte(updated), &info); err != nil || info.Purpose != "Updated purpose" ||
		info.Subject == nil || *info.Subject != "Final review" || !slices.Equal(info.Refs, []string{reference}) {
		t.Fatalf("room update lost metadata: %s", updated)
	}
	owner.success("room_update", map[string]any{"room": room, "clear_refs": true})
	shown := owner.success("room_show", roomArgs)
	if strings.Contains(shown, reference) || !strings.Contains(shown, "Updated purpose") {
		t.Fatalf("room still has cleared reference or lost purpose: %s", shown)
	}
	owner.success("room_sync", roomArgs)
	owner.success("room_members", roomArgs)

	visible, mime, code, err := server.Resources.ReadResource(t.Context(), ownerEnv, "agent-bus://rooms/"+room)
	if err != nil || code != 0 || mime != "application/json" || !strings.Contains(visible, "Updated purpose") {
		t.Fatalf("room template returned %q, %s, %d, %v", visible, mime, code, err)
	}
	if _, _, code, err := server.Resources.ReadResource(t.Context(), ownerEnv, "agent-bus://rooms/%20"); code != -32602 || err == nil {
		t.Fatalf("room template accepted an invalid name: code=%d err=%v", code, err)
	}
	if _, _, code, err := server.Resources.ReadResource(t.Context(), ownerEnv, "agent-bus://rooms/%invalid"); code != -32002 || err == nil {
		t.Fatalf("room template accepted a malformed URL escape: code=%d err=%v", code, err)
	}
	archived := owner.success("room_archive", roomArgs)
	if !strings.Contains(archived, `"state":"archived"`) {
		t.Fatalf("archive did not set its lifecycle state: %s", archived)
	}
	open := owner.success("room_list", map[string]any{"state": "open", "no_register": true})
	if strings.Contains(open, room) {
		t.Fatalf("archived room still appears in the open room list: %s", open)
	}
}
