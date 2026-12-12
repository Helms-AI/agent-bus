package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/mcp"
)

type launchIdentity struct {
	ActorKind string `json:"actor_kind"`
	Principal string `json:"principal"`
	Session   string `json:"session"`
	Mailbox   string `json:"mailbox"`
	Host      string `json:"host"`
}

type launchContent struct {
	Text string `json:"text"`
}

type launchResult struct {
	IsError  bool            `json:"isError"`
	Content  []launchContent `json:"content"`
	Contents []launchContent `json:"contents"`
}

type launchResponse struct {
	Result launchResult `json:"result"`
}

type launchStatus struct {
	Identity launchIdentity `json:"identity"`
}

func mcpLaunchReply(t *testing.T, env map[string]string, frame string, flags ...string) launchResult {
	t.Helper()
	before := maps.Clone(env)
	code, out, stderr := runCLITest(t, env["HOME"], env, frame+"\n", append(flags, "mcp")...)
	var reply launchResponse
	if code != ExitOK || stderr != "" || json.Unmarshal([]byte(out), &reply) != nil || !maps.Equal(env, before) {
		t.Fatalf("MCP launch failed or mutated host environment: %d %q %q", code, out, stderr)
	}
	return reply.Result
}

func TestMCPHostActorMatchesCLISession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      string
		flags     []string
		principal string
	}{
		{"linked operator", "", []string{"--as-operator", "--agent", "reviewer"}, "reviewer"},
		{"operator in host environment", "operator", []string{"--agent", "reviewer"}, "reviewer"},
		{"explicit actor kind", "agent", []string{"--actor-kind", "operator", "--agent", "reviewer"}, "reviewer"},
		{"standalone operator", "", []string{"--as-operator"}, ""},
		{"standalone operator in host environment", "operator", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			env := map[string]string{
				"HOME": home, "AGENT_BUS_ROOT": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json"),
				"AGENT_BUS_AGENT": "configured-agent", "AGENT_BUS_ACTOR_KIND": tc.kind,
				"AGENT_BUS_HOST": "old-host", "AGENT_BUS_SESSION_ID": "old-session",
			}
			if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(`{"routes":["local"],"identity":{"collision_policy":"name"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			flags := append(tc.flags, "--host", "codex", "--session", "linked-human", "--operator-handle", "riley", "--operator-name", "Riley")
			code, out, stderr := runCLITest(t, home, env, "", append(flags, "identity", "show", "--json")...)
			var want launchIdentity
			if code != ExitOK || json.Unmarshal([]byte(out), &want) != nil || want.ActorKind != "operator" || want.Principal != tc.principal || want.Session == "" || want.Host != "codex" {
				t.Fatalf("direct CLI identity: %d %q %q", code, out, stderr)
			}
			tool := mcpLaunchReply(t, env, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"identity_ensure","arguments":{}}}`, flags...)
			var got launchIdentity
			if tool.IsError || len(tool.Content) != 1 || json.Unmarshal([]byte(tool.Content[0].Text), &got) != nil || got != want {
				t.Fatalf("tool did not resume %+v, got %+v", want, tool)
			}
			resource := mcpLaunchReply(t, env, `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"agent-bus://status"}}`, flags...)
			var status launchStatus
			if resource.IsError || len(resource.Contents) != 1 || json.Unmarshal([]byte(resource.Contents[0].Text), &status) != nil || status.Identity != want {
				t.Fatalf("resource did not resume %+v, got %+v", want, resource)
			}
		})
	}
}

func TestMCPHostActorReadsLinkedOperatorMentions(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{
		"HOME": home, "AGENT_BUS_ROOT": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json"),
		"AGENT_BUS_AGENT": "writer", "AGENT_BUS_SESSION_ID": "writer-session",
		"AGENT_BUS_OPERATOR_HANDLE": "riley", "AGENT_BUS_OPERATOR_NAME": "Riley",
	}
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(`{"routes":["local"],"identity":{"collision_policy":"name"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) {
		t.Helper()
		if code, _, stderr := runCLITest(t, home, env, "", args...); code != ExitOK {
			t.Fatalf("CLI %v: %s", args, stderr)
		}
	}
	flags := []string{"--as-operator", "--agent", "reviewer", "--session", "linked-human"}
	call("room", "create", "review", "--public")
	call(append(flags, "room", "join", "review")...)
	const body = "@operator The review is ready."
	call("send", "review", "PROGRESS", "Review update", body)
	const frame = `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"agent-bus://inbox/mentions"}}`
	for range 2 {
		got := mcpLaunchReply(t, env, frame, flags...)
		var posts []mcp.PersonalMention
		if got.IsError || len(got.Contents) != 1 || json.Unmarshal([]byte(got.Contents[0].Text), &posts) != nil || len(posts) != 1 || posts[0].Body != body {
			t.Fatalf("missing linked operator alert: %+v", got)
		}
	}
	if writer := mcpLaunchReply(t, env, frame); writer.IsError || len(writer.Contents) != 1 || writer.Contents[0].Text != "[]" {
		t.Fatalf("agent inherited a human operator alert: %+v", writer)
	}
}

func TestMCPHostActorCannotBeReboundByTool(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENT_BUS_ROOT": home, "AGENT_BUS_OPERATOR_HANDLE": "riley", "AGENT_BUS_OPERATOR_NAME": "Riley"}
	for _, tc := range []struct {
		flags []string
		frame string
	}{
		{[]string{"--agent", "reviewer"}, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"identity_ensure","arguments":{"actor_kind":"operator"}}}`},
		{[]string{"--as-operator", "--agent", "reviewer"}, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"identity_set_presence","arguments":{"actor_kind":"agent"}}}`},
	} {
		got := mcpLaunchReply(t, env, tc.frame, tc.flags...)
		if !got.IsError || len(got.Content) != 1 || !strings.Contains(got.Content[0].Text, "conflicts with the host connection") {
			t.Fatalf("allowed tool-controlled identity change: %+v", got)
		}
	}
}
