package router

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

func TestRoomAttentionResolvesEligiblePeopleAndAgentsFromSignedDirectory(t *testing.T) {
	ctx := t.Context()
	dir := identity.NewFileDirectory(t.TempDir())
	ensure := func(options identity.EnsureOptions) *identity.Session {
		t.Helper()
		options.Root, options.Directory, options.Host = t.TempDir(), dir, "codex"
		options.CWD = options.Root
		session, err := identity.EnsureIdentity(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	person := &identity.OperatorInfo{Handle: "casey", Name: "Casey"}
	operator := ensure(identity.EnsureOptions{
		Session: "supervisor", Principal: "supervisor", ActorKind: identity.ActorKindOperator, Operator: person,
	})
	agent := ensure(identity.EnsureOptions{Session: "agent-member", Principal: "reviewer", Rename: "review-alias"})
	viewer := ensure(identity.EnsureOptions{
		Session: "viewer", Principal: "viewer", ActorKind: identity.ActorKindOperator,
		Operator: &identity.OperatorInfo{Handle: "viewer", Name: "Viewer"}, Presence: identity.PresenceViewing,
		ViewingRoom: "fixture", HasViewingRoom: true,
	})
	outsider := ensure(identity.EnsureOptions{Session: "outsider", Principal: "outsider"})
	sender := ensure(identity.EnsureOptions{
		Session: "sender", Principal: "sender", ActorKind: identity.ActorKindAgent, Operator: person,
	})
	router := &Router{Identity: sender}
	eligible := []string{operator.Mailbox, agent.Mailbox, viewer.Mailbox}
	d, err := router.mentionDirectory(ctx, eligible)
	if err != nil {
		t.Fatal(err)
	}
	for mention, mailbox := range map[string]string{
		"@CASEY": operator.Mailbox, "@operator": operator.Mailbox,
		"@reviewer": agent.Mailbox, "@review-alias": agent.Mailbox, agent.Address: agent.Mailbox,
	} {
		if got, err := d.resolve(mention); err != nil || got != mailbox {
			t.Errorf("resolve %q = %q, %v, want %q", mention, got, err, mailbox)
		}
	}
	for _, excluded := range []string{viewer.Address, outsider.Address} {
		if _, err := d.resolve(excluded); !buserr.HasCode(err, "unknown_recipient") {
			t.Errorf("resolved an ineligible session %s: %v", excluded, err)
		}
	}
	room := "fixture"
	e := &envelope.Envelope{Room: &room, To: room, From: sender.Mailbox, Marker: "QUESTION", Needs: "none"}
	req := SendRequest{Body: "Please check, @review-alias", Responders: []string{"@operator"}}
	if err := router.prepareAttention(ctx, req, e, eligible, nil); err != nil {
		t.Fatal(err)
	}
	parsed := envelope.AttentionFor(e)
	if e.Needs != "answer" || len(parsed.Mentions) != 2 || len(parsed.Responders) != 1 || parsed.Responders[0] != operator.Mailbox {
		t.Fatalf("room attention did not bind eligible recipient mailboxes: %+v", parsed)
	}
}
