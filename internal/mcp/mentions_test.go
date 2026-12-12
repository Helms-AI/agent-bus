package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/envelope"
)

type mcpRoomPost struct {
	Envelope envelope.Envelope `json:"envelope"`
	envelope.Attention
}

type mcpRoomAlert struct {
	ID             string `json:"id"`
	Mentioned      bool   `json:"mentioned"`
	ReplyRequested bool   `json:"reply_requested"`
	envelope.Attention
}

type mcpRoomWait struct {
	Message  mcpRoomAlert `json:"message"`
	TimedOut bool         `json:"timed_out"`
}

func TestMCPRoomMentionsAndDirectedReplies(t *testing.T) {
	cwd, _, alpha := setupMCPEnv(t)
	beta := maps.Clone(alpha)
	beta["AGENT_BUS_SESSION_ID"] = "session-beta"
	beta["AGENT_BUS_AGENT"] = "agent-beta"
	gamma := maps.Clone(alpha)
	gamma["AGENT_BUS_SESSION_ID"] = "session-gamma"
	gamma["AGENT_BUS_AGENT"] = "agent-gamma"
	srv := NewServer(ServerOptions{CWD: cwd, Env: alpha})

	call := func(env map[string]string, tool, raw string, wantError bool) string {
		t.Helper()
		// The JSON-RPC boundary validates these arguments against the tool schema.
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		text, failed, rpcErr := callToolJSON(t, srv, env, tool, args)
		if wantError != failed {
			t.Fatalf("%s %s: %s %+v", tool, raw, text, rpcErr)
		}
		return text
	}
	call(alpha, "room_create", `{"room":"review","private":false}`, false)
	call(beta, "room_join", `{"room":"review"}`, false)
	call(gamma, "room_join", `{"room":"review"}`, false)
	for _, invalid := range []string{
		`"mentions":["*"]`, `"responders":[true]`, `"responders":"agent-beta"`,
		`"mentions":["agent-beta"],"needs":"answer"`, `"responders":["agent-beta"],"needs":"none"`,
		`"mentions":[` + strings.Repeat(`"agent-beta",`, envelope.MaxAttention) + `"agent-gamma"]`,
	} {
		call(alpha, "send", `{"to":"review","marker":"QUESTION","subject":"Check","body":"Check this.",`+invalid+`}`, true)
	}
	call(alpha, "send", `{"to":"review","marker":"PROGRESS","subject":"Room context","body":"The build is ready."}`, false)
	raw := call(alpha, "send", `{"to":"review","marker":"QUESTION","subject":"Checkpoint review","body":"Verify the checkpoints and reply here.","mentions":["@agent-gamma"],"responders":["agent-beta"]}`, false)
	var post mcpRoomPost
	if err := json.Unmarshal([]byte(raw), &post); err != nil || post.Envelope.Needs != "answer" ||
		len(post.Mentions) != 2 || len(post.Responders) != 1 || !slices.Contains(post.Mentions, post.Responders[0]) {
		t.Fatalf("send: %s (%v)", raw, err)
	}
	raw = call(beta, "wait", `{"timeout_seconds":0,"mentioned_only":true}`, false)
	var wait mcpRoomWait
	if err := json.Unmarshal([]byte(raw), &wait); err != nil || wait.TimedOut || !wait.Message.Mentioned || !wait.Message.ReplyRequested || wait.Message.ID != post.Envelope.ID ||
		!slices.Equal(wait.Message.Responders, post.Responders) || strings.Contains(raw, post.Envelope.Body) {
		t.Fatalf("wait: %s (%v)", raw, err)
	}
	raw = call(gamma, "inbox", `{"peek":true,"mentioned_only":true}`, false)
	var alerts []mcpRoomAlert
	if err := json.Unmarshal([]byte(raw), &alerts); err != nil || len(alerts) != 1 || !alerts[0].Mentioned || alerts[0].ReplyRequested ||
		alerts[0].ID != post.Envelope.ID || !slices.Equal(alerts[0].Mentions, post.Mentions) {
		t.Fatalf("inbox: %s (%v)", raw, err)
	}
	raw = call(beta, "reply", fmt.Sprintf(`{"id":%q,"body":"Verified. Can you confirm?","mentions":["agent-gamma"],"responders":["agent-alpha"]}`, post.Envelope.ID), false)
	var reply mcpRoomPost
	if err := json.Unmarshal([]byte(raw), &reply); err != nil || reply.Envelope.ReplyTo == nil || *reply.Envelope.ReplyTo != post.Envelope.ID ||
		reply.Envelope.Thread != post.Envelope.Thread || len(reply.Mentions) != 2 || !slices.Equal(reply.Responders, []string{post.Envelope.From}) {
		t.Fatalf("reply: %s (%v)", raw, err)
	}
}
