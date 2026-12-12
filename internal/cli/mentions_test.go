package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/envelope"
)

type cliRoomPost struct {
	Envelope envelope.Envelope `json:"envelope"`
	envelope.Attention
}

type cliRoomAlert struct {
	ID        string `json:"id"`
	Mentioned bool   `json:"mentioned"`
	envelope.Attention
}

func TestCLIWatchMentionAcrossReconnect(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(agent string, args ...string) string {
		t.Helper()
		env := map[string]string{
			"HOME": home, "AGENT_BUS_ROOT": home, "AGENT_BUS_CONFIG": cfg,
			"AGENT_BUS_AGENT": agent, "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": agent,
		}
		code, out, stderr := runCLITest(t, home, env, "", args...)
		if code != ExitOK || stderr != "" {
			t.Fatalf("%s %v: exit=%d %s %s", agent, args, code, out, stderr)
		}
		return out
	}
	call("alpha", "room", "create", "messaging", "--public")
	for _, peer := range []string{"beta", "gamma", "delta"} {
		call(peer, "room", "join", "messaging")
	}
	call("alpha", "send", "messaging", "PROGRESS", "Room context", "A note for everyone.")
	args := []string{"send", "messaging", "QUESTION", "Verify checkpoints", "Verify the checkpoints and reply here.",
		"--mention", "@gamma", "--mention", "beta", "--responder", "beta", "--submission-id", "checkpoints", "--json"}
	var post cliRoomPost
	if err := json.Unmarshal([]byte(call("alpha", args...)), &post); err != nil {
		t.Fatal(err)
	}
	if post.Envelope.Needs != "answer" || post.Envelope.SessionAuth == nil || len(post.Mentions) != 2 || len(post.Responders) != 1 {
		t.Fatalf("wrong directed post: %+v", post)
	}
	for _, args := range [][]string{{"inbox", "--peek"}, {"inbox", "--metadata-only"}, {"wait", "--timeout", "0"}} {
		raw := call("beta", append(args, "--mentioned-only", "--json")...)
		var alerts []cliRoomAlert
		if err := json.Unmarshal([]byte(raw), &alerts); err != nil || len(alerts) != 1 || !alerts[0].Mentioned ||
			alerts[0].ID != post.Envelope.ID || !slices.Equal(alerts[0].Responders, post.Responders) || !slices.Equal(alerts[0].Mentions, post.Mentions) {
			t.Fatalf("%v failed: %s (%v)", args, raw, err)
		}
	}
	if got := call("delta", "inbox", "--mentioned-only", "--peek", "--json"); strings.TrimSpace(got) != "[]" {
		t.Fatalf("unmentioned room member received alert: %s", got)
	}
	if got := call("gamma", "inbox", "--peek"); !strings.Contains(got, "[mentioned]") || strings.Contains(got, "[reply requested]") {
		t.Fatalf("incorrect human-readable FYI alert: %s", got)
	}
	if got := call("gamma", "inbox", "--peek", "--needs", "answer", "--json"); strings.TrimSpace(got) != "[]" {
		t.Fatalf("FYI displayed as a request: %s", got)
	}
	if got := call("beta", "inbox", "--peek", "--needs", "answer"); !strings.Contains(got, "[mentioned] [reply requested]") {
		t.Fatalf("missing human-readable response request: %s", got)
	}
	var watch watchLine
	raw := call("gamma", "watch", "--mentioned-only", "--once", "--timeout", "0", "--json")
	if err := json.Unmarshal([]byte(raw), &watch); err != nil || watch.Envelope == nil || watch.Envelope.ID != post.Envelope.ID ||
		!watch.Mentioned || !slices.Equal(watch.Responders, post.Responders) || !slices.Equal(watch.Mentions, post.Mentions) {
		t.Fatalf("watch returned %s (%v)", raw, err)
	}
	watchEvents := []string{"spi", "watch-events", "--mentioned-only", "--timeout", "0", "--limit", "1"}
	raw = call("beta", watchEvents...)
	var event receivedEvent
	if err := json.Unmarshal([]byte(raw), &event); err != nil || event.Type != "message.received" || event.ID != post.Envelope.ID ||
		strings.Contains(raw, post.Envelope.Body) || strings.Contains(raw, "responders") {
		t.Fatalf("expected one metadata-only event, got %s (%v)", raw, err)
	}
	call("alpha", args...)
	for _, peer := range []string{"beta", "gamma", "delta"} {
		if raw := call(peer, watchEvents...); raw != "" {
			t.Fatalf("unexpected alert to %s after retry: %s", peer, raw)
		}
	}
	var reply cliRoomPost
	raw = call("beta", "reply", post.Envelope.ID, "Confirmed.", "--mention", "delta", "--responder", "alpha", "--json")
	if err := json.Unmarshal([]byte(raw), &reply); err != nil || reply.Envelope.ReplyTo == nil || *reply.Envelope.ReplyTo != post.Envelope.ID ||
		len(reply.Mentions) != 2 || !slices.Equal(reply.Responders, []string{post.Envelope.From}) {
		t.Fatalf("wrong nested ask: %s (%v)", raw, err)
	}
}

func TestOperatorWatchKeepsJoinedMailboxEligible(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "config.json")
	if err := os.WriteFile(config, []byte(`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	agent := map[string]string{
		"HOME": home, "AGENT_BUS_ROOT": home, "AGENT_BUS_CONFIG": config, "AGENT_BUS_AGENT": "alpha",
		"AGENT_BUS_OPERATOR_HANDLE": "casey", "AGENT_BUS_OPERATOR_NAME": "Casey",
		"AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": "alpha",
	}
	operator := copyEnv(agent)
	operator["AGENT_BUS_SESSION_ID"] = "operator"
	call := func(env map[string]string, args ...string) string {
		t.Helper()
		code, out, stderr := runCLITest(t, home, env, "", args...)
		if code != ExitOK || stderr != "" {
			t.Fatalf("%v: exit=%d %s %s", args, code, out, stderr)
		}
		return out
	}
	call(agent, "room", "create", "review", "--public")
	call(operator, "room", "join", "review", "--as-operator")
	rt := Runtime{CWD: home, Env: operator}
	for _, argv := range [][]string{{"watch", "--as-operator", "--room", "review"}, {"wait", "--as-operator", "--mentioned-only"}} {
		_, flags, err := parseCLIArgs(argv)
		if err != nil {
			t.Fatal(err)
		}
		bc, err := rt.openBus(t.Context(), flags, true, true, false)
		if err != nil {
			t.Fatal(err)
		}
		restore := observeRoom(t.Context(), bc, flags)
		if bc.Identity.Presence != "active" || bc.Identity.ViewingRoom != "" {
			t.Fatalf("%v disabled personal alerts", argv)
		}
		restore()
		_ = bc.Close()
	}
	for _, asFlag := range []bool{true, false} {
		raw := call(agent, "send", "review", "PROGRESS", "Room update", "@casey please see this note.", "--json")
		var post cliRoomPost
		if err := json.Unmarshal([]byte(raw), &post); err != nil || len(post.Mentions) != 1 {
			t.Fatalf("operator alert failed: %s (%v)", raw, err)
		}
		args := []string{"spi", "watch-events", "--mentioned-only", "--timeout", "0", "--limit", "1"}
		if asFlag {
			args = append(args, "--as-operator")
		} else {
			operator["AGENT_BUS_ACTOR_KIND"] = "operator"
		}
		raw = call(operator, args...)
		var event receivedEvent
		if err := json.Unmarshal([]byte(raw), &event); err != nil || event.ID != post.Envelope.ID {
			t.Fatalf("operator missed event: %s (%v)", raw, err)
		}
		if status := call(operator, "identity", "show", "--as-operator", "--json"); !strings.Contains(status, `"presence": "active"`) {
			t.Fatalf("operator watch changed presence: %s", status)
		}
	}
}
