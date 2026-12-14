package mcp

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestMailboxDispositionResourceIsScopedAndNotifiesOnCommittedChange(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	ctx := t.Context()
	writer, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	otherEnv := maps.Clone(env)
	otherEnv["AGENT_BUS_AGENT"] = "agent-beta"
	otherEnv["AGENT_BUS_SESSION_ID"] = "other-resource-session"
	other, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: otherEnv})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if writer.Router.Self == other.Router.Self {
		t.Fatal("fixture mailboxes must be distinct")
	}

	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	read := func(env map[string]string) string {
		t.Helper()
		data, mime, code, err := srv.Resources.ReadResource(ctx, env, URIMailboxDispositions)
		if err != nil || code != 0 || mime != "application/json" {
			t.Fatalf("read disposition revision: MIME=%q code=%d error=%v", mime, code, err)
		}
		var result revisionResource
		if err := json.Unmarshal([]byte(data), &result); err != nil || result.Revision == "" {
			t.Fatalf("invalid disposition revision: %s (%v)", data, err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &keys); err != nil || len(keys) != 1 || keys["revision"] == nil {
			t.Fatalf("disposition resource exposed fields beyond the revision: %s (%v)", data, err)
		}
		return result.Revision
	}
	before := read(env)
	otherBefore := read(otherEnv)

	notifications := make(chan string, 4)
	sub := newSubManager(ctx, cwd, func(uri string) { notifications <- uri }, nil)
	t.Cleanup(sub.CloseAll)
	for range 2 {
		if err := sub.Subscribe(ctx, URIMailboxDispositions, env); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := other.State.MarkHandled(ctx, other.Router.Self, "other-envelope", "ack"); err != nil || !changed {
		t.Fatalf("commit other mailbox disposition: changed=%v error=%v", changed, err)
	}
	if read(env) != before || read(otherEnv) == otherBefore {
		t.Fatal("other mailbox write changed the wrong revision")
	}
	if changed, err := writer.State.MarkHandled(ctx, writer.Router.Self, "own-envelope", "ack"); err != nil || !changed {
		t.Fatalf("commit own mailbox disposition: changed=%v error=%v", changed, err)
	}
	select {
	case uri := <-notifications:
		if uri != URIMailboxDispositions || read(env) == before {
			t.Fatalf("incorrect resource notification: %s", uri)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("mailbox change did not issue a resource notification")
	}
	sub.CloseAll()
	select {
	case uri := <-notifications:
		t.Fatalf("unexpected second notification after resubscribing: %s", uri)
	default:
	}
}

func TestMailboxDispositionResourceRejectsUnboundMailbox(t *testing.T) {
	revision, err := mailboxDispositionRevision(t.Context(), &bus.Context{})
	if revision != "" || !buserr.HasCode(err, "forbidden") {
		t.Fatalf("unbound mailbox returned a revision or unexpected error: %v", err)
	}
}
