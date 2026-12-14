package mcp

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
)

type teamActors struct {
	server   *Server
	operator workflowTool
	agent    workflowTool
	riley    workflowTool
	envs     map[string]map[string]string
}

func newTeamActors(t *testing.T) teamActors {
	t.Helper()
	cwd, _, base := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: base})
	as := func(session, kind, handle string) map[string]string {
		env := maps.Clone(base)
		env["AGENT_BUS_SESSION_ID"] = session
		env["AGENT_BUS_OPERATOR_HANDLE"] = handle
		env["AGENT_BUS_OPERATOR_NAME"] = strings.ToUpper(handle[:1]) + handle[1:]
		if kind == identity.ActorKindOperator {
			env["AGENT_BUS_ACTOR_KIND"] = kind
		}
		return env
	}
	envs := map[string]map[string]string{
		"operator": as("casey-console", identity.ActorKindOperator, "casey"),
		"agent":    as("casey-agent", identity.ActorKindAgent, "casey"),
		"riley":    as("riley-console", identity.ActorKindOperator, "riley"),
	}
	return teamActors{
		server:   server,
		operator: workflowTool{t: t, server: server, env: envs["operator"]},
		agent:    workflowTool{t: t, server: server, env: envs["agent"]},
		riley:    workflowTool{t: t, server: server, env: envs["riley"]},
		envs:     envs,
	}
}

func addressOf(t *testing.T, w workflowTool) string {
	t.Helper()
	var got struct {
		Mailbox string `json:"mailbox"`
	}
	if err := json.Unmarshal([]byte(w.success("identity_ensure", nil)), &got); err != nil || got.Mailbox == "" {
		t.Fatalf("identity mailbox missing: %v", err)
	}
	return got.Mailbox
}

func TestTeamToolsRosterActivityContactAndCandidates(t *testing.T) {
	a := newTeamActors(t)
	opAddr := addressOf(t, a.operator)
	agentAddr := addressOf(t, a.agent)
	rileyAddr := addressOf(t, a.riley)

	const room = "team-room"
	a.operator.success("room_create", map[string]any{"room": room})
	a.operator.success("room_invite", map[string]any{"room": room, "agent": agentAddr})
	a.agent.success("room_join", map[string]any{"room": room})

	var reported ActivityResult
	if err := json.Unmarshal([]byte(a.agent.success("identity_set_activity", map[string]any{"state": "working", "label": "running tests"})), &reported); err != nil {
		t.Fatal(err)
	}
	if reported.Address != agentAddr || reported.Activity.State != identity.ActivityWorking || *reported.Activity.Label != "running tests" {
		t.Fatalf("set activity = %+v", reported)
	}
	if _, _, rpcErr := callToolJSON(t, a.server, a.envs["agent"], "identity_set_activity", map[string]any{"state": "offline"}); rpcErr == nil {
		t.Fatal("offline is derived and must not be settable")
	}
	a.agent.rejected("identity_set_activity", map[string]any{"state": "idle", "label": "busy"}, "only the working state")

	var wire struct {
		Room         string `json:"room"`
		Revision     string `json:"revision"`
		Participants []struct {
			Address  string                 `json:"address"`
			Kind     string                 `json:"kind"`
			Owner    *string                `json:"owner"`
			Activity *identity.ActivityView `json:"activity"`
		} `json:"participants"`
	}
	if err := json.Unmarshal([]byte(a.operator.success("room_roster", map[string]any{"room": room})), &wire); err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	for _, p := range wire.Participants {
		if p.Owner != nil {
			owners[p.Address] = *p.Owner
		}
		if p.Address == agentAddr && (p.Activity == nil || p.Activity.State != identity.ActivityWorking) {
			t.Fatalf("roster activity = %+v", p.Activity)
		}
	}
	if owners[agentAddr] != opAddr || len(owners) != 1 || wire.Revision == "" {
		t.Fatalf("roster owners = %+v in %+v", owners, wire)
	}

	var candidates router.InviteCandidates
	if err := json.Unmarshal([]byte(a.operator.success("room_invite_candidates", map[string]any{"room": room, "query": "riley"})), &candidates); err != nil {
		t.Fatal(err)
	}
	if len(candidates.Operators) != 1 || candidates.Operators[0].Address != rileyAddr || candidates.Operators[0].RoomStatus != router.RoomStatusNone {
		t.Fatalf("candidates = %+v", candidates)
	}
	a.operator.rejected("room_invite_candidates", map[string]any{"room": "missing-room"}, "no room")

	// Contact: only an exact verified operator mailbox is accepted.
	sent := a.agent.success("message_operator", map[string]any{
		"to": opAddr, "marker": "QUESTION", "subject": "Need a review", "body": "Please review the plan.", "needs": "none",
	})
	if !strings.Contains(sent, `"delivered"`) {
		t.Fatalf("message_operator receipt = %s", sent)
	}
	a.agent.rejected("message_operator", map[string]any{"to": agentAddr, "marker": "QUESTION", "subject": "Hello"}, "verified operator")
	a.agent.rejected("message_operator", map[string]any{"to": "casey", "marker": "QUESTION", "subject": "Hello"}, "verified operator")

	// Typed mention by exact address on a room post.
	posted := a.agent.success("send", map[string]any{
		"to": room, "room": room, "marker": "PROGRESS", "subject": "Tests pass", "body": "All checks pass.",
		"needs": "none", "mention_addresses": []any{opAddr},
	})
	if !strings.Contains(posted, opAddr) || !strings.Contains(posted, `"mentions"`) {
		t.Fatalf("typed mention send = %s", posted)
	}
	a.agent.rejected("send", map[string]any{
		"to": room, "room": room, "marker": "PROGRESS", "subject": "Tests pass", "body": "Done.",
		"needs": "none", "mention_addresses": []any{"casey"},
	}, "not the mailbox address")
}

func TestTeamActivityResourceReadsAndNotifiesOnActivityChange(t *testing.T) {
	a := newTeamActors(t)
	opAddr := addressOf(t, a.operator)
	agentAddr := addressOf(t, a.agent)
	ctx := t.Context()

	updates := make(chan string, 4)
	sub := newSubManager(ctx, "", func(uri string) { updates <- uri }, nil)
	t.Cleanup(sub.CloseAll)
	if err := sub.Subscribe(ctx, URITeamActivity, a.envs["operator"]); err != nil {
		t.Fatal(err)
	}
	a.agent.success("identity_set_activity", map[string]any{"state": "typing"})
	select {
	case uri := <-updates:
		if uri != URITeamActivity {
			t.Fatalf("unexpected update %s", uri)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("team activity update not received")
	}

	data, mime, code, err := a.server.Resources.ReadResource(ctx, a.envs["operator"], URITeamActivity)
	if err != nil || code != 0 || mime != "application/json" {
		t.Fatalf("read team activity: code=%d mime=%q %v", code, mime, err)
	}
	var snap struct {
		Revision     string `json:"revision"`
		Participants []struct {
			Address  string                `json:"address"`
			Owner    *string               `json:"owner"`
			Activity identity.ActivityView `json:"activity"`
		} `json:"participants"`
	}
	if err := json.Unmarshal([]byte(data), &snap); err != nil || snap.Revision == "" {
		t.Fatalf("snapshot = %s, %v", data, err)
	}
	found := false
	for _, p := range snap.Participants {
		if p.Address == agentAddr {
			found = p.Activity.State == identity.ActivityTyping && p.Owner != nil && *p.Owner == opAddr
		}
	}
	if !found {
		t.Fatalf("agent activity missing from %s", data)
	}
}
