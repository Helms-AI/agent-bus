package router

import (
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
)

func TestMentionRejectsPreviouslyMixedMailbox(t *testing.T) {
	// Combine two valid, separately signed rows to simulate a directory
	// created before actor isolation, including an offline agent.
	ctx := t.Context()
	root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	dir := identity.NewFileDirectory(first)
	human := identity.EnsureOptions{
		Root: root, CWD: root, Directory: dir, Host: "codex", Session: "person",
		Principal: "combined", CollisionPolicy: "name", ActorKind: identity.ActorKindOperator,
		Operator: &identity.OperatorInfo{Handle: "casey", Name: "Casey"},
	}
	operator, err := identity.EnsureIdentity(ctx, human)
	if err != nil {
		t.Fatal(err)
	}
	agent := human
	agent.Session = "attributed-agent"
	agent.Directory = identity.NewFileDirectory(second)
	agent.ActorKind = identity.ActorKindAgent
	agent.Now = func() int64 { return 1000 }
	other, err := identity.EnsureIdentity(ctx, agent)
	if err != nil {
		t.Fatal(err)
	}
	record := "sessions." + other.ID
	if err := os.Rename(filepath.Join(second, record), filepath.Join(first, record)); err != nil {
		t.Fatal(err)
	}
	sender, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: root, CWD: root, Directory: dir, Host: "codex", Session: "sender", Operator: human.Operator,
	})
	if err != nil {
		t.Fatal(err)
	}
	router := &Router{Identity: sender}
	directory, err := router.mentionDirectory(ctx, []string{operator.Mailbox})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"@casey", "@operator", operator.Address, other.Address, operator.Mailbox} {
		if _, err := directory.resolve(name); !buserr.HasCode(err, "unknown_recipient") {
			t.Errorf("mixed mailbox accepted %q: %v", name, err)
		}
	}
	for _, passive := range []bool{true, false} {
		human.ExistingOnly = passive
		if _, err := identity.EnsureIdentity(ctx, human); !buserr.HasCode(err, "shared_forbidden") {
			t.Errorf("resumed mixed mailbox (passive=%v): %v", passive, err)
		}
	}
}
