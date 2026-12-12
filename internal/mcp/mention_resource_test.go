package mcp

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/bus"
)

func TestOperatorHarnessPrivateMentionSubscription(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	env["AGENT_BUS_OPERATOR_HANDLE"] = "casey"
	env["AGENT_BUS_OPERATOR_NAME"] = "Casey"
	human := maps.Clone(env)
	human["AGENT_BUS_ACTOR_KIND"] = "operator"
	human["AGENT_BUS_SESSION_ID"] = "operator"
	open := func(e map[string]string) *bus.Context {
		t.Helper()
		bc, err := bus.Open(t.Context(), bus.OpenOptions{CWD: cwd, Env: e, NeedProtocol: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bc.Close() })
		return bc
	}
	lead, operator := open(env), open(human)
	private := false
	if _, err := lead.Router.Rooms.Create(t.Context(), adapters.CreateRoomInput{Name: "review"}, &private); err != nil {
		t.Fatal(err)
	}
	if _, err := operator.Router.Rooms.Join(t.Context(), "review"); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerOptions{CWD: cwd, Env: human})
	updates := make(chan string, 4)
	sub := newSubManager(t.Context(), cwd, func(uri string) { updates <- uri }, nil)
	if err := sub.Subscribe(t.Context(), URIInboxMentions, human); err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe(URIInboxMentions)
	post := bus.SendOptions{To: "review", Room: "review", Marker: "PROGRESS", Subject: "Checkpoints", Body: "Room context only."}
	if _, err := lead.SendTyped(t.Context(), post); err != nil {
		t.Fatal(err)
	}
	post.Body = "@operator The first two checkpoints match. See the third."
	post.SubmissionID = "first"
	for range 2 {
		if _, err := lead.SendTyped(t.Context(), post); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case uri := <-updates:
		if uri != URIInboxMentions {
			t.Fatal("incorrect notification")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no update for human harness")
	}
	for range 2 {
		text, _, _, err := srv.Resources.ReadResource(t.Context(), human, URIInboxMentions)
		var rows []PersonalMention
		if err != nil || json.Unmarshal([]byte(text), &rows) != nil || len(rows) != 1 || rows[0].Body != post.Body ||
			rows[0].ReplyRequested || rows[0].From != lead.Endpoint || rows[0].Room != "review" {
			t.Fatalf("operator read: %s %v", text, err)
		}
	}
	text, _, _, err := srv.Resources.ReadResource(t.Context(), env, URIInboxMentions)
	if err != nil || text != "[]" {
		t.Fatalf("agent inherited a human's alerts: %s %v", text, err)
	}
	select {
	case uri := <-updates:
		t.Fatalf("duplicate update %s", uri)
	case <-time.After(150 * time.Millisecond):
	}
}
