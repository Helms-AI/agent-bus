package identity

import (
	"testing"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

func TestHumanMailboxCannotBeSharedWithAnotherActor(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	human := EnsureOptions{
		Root: root, CWD: root, Host: "codex", Session: "person", CollisionPolicy: "shared",
		ActorKind: ActorKindOperator, Operator: &OperatorInfo{Handle: "casey", Name: "Casey"},
	}
	owner, err := EnsureIdentity(ctx, human)
	if err != nil {
		t.Fatal(err)
	}
	candidate := human
	candidate.Join = owner.Address
	candidate.Session = "other-person"
	candidate.Operator = &OperatorInfo{Handle: "kim", Name: "Kim"}
	if _, err := EnsureIdentity(ctx, candidate); !buserr.HasCode(err, "shared_forbidden") {
		t.Fatalf("second operator joined the first operator's mailbox: %v", err)
	}
	candidate.Session = "agent"
	candidate.ActorKind = ActorKindAgent
	candidate.Operator = human.Operator
	if _, err := EnsureIdentity(ctx, candidate); !buserr.HasCode(err, "shared_forbidden") {
		t.Fatalf("attribution let agent join a human mailbox: %v", err)
	}
	candidate.Join = ""
	agent, err := EnsureIdentity(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	candidate = human
	candidate.Session = "another-harness"
	candidate.Join = agent.Address
	if _, err := EnsureIdentity(ctx, candidate); !buserr.HasCode(err, "shared_forbidden") {
		t.Fatalf("human joined an agent mailbox: %v", err)
	}
	candidate.Join = owner.Address
	sibling, err := EnsureIdentity(ctx, candidate)
	if err != nil || sibling.Mailbox != owner.Mailbox {
		t.Fatalf("same operator could not explicitly share: %v", err)
	}

	for _, passive := range []bool{true, false} {
		reused := human
		reused.ExistingOnly = passive
		reused.ActorKind = ActorKindAgent
		if _, err := EnsureIdentity(ctx, reused); !buserr.HasCode(err, "shared_forbidden") {
			t.Fatalf("agent reused human session (passive=%v): %v", passive, err)
		}
		reused.ActorKind = ActorKindOperator
		reused.Operator = &OperatorInfo{Handle: "kim", Name: "Kim"}
		if _, err := EnsureIdentity(ctx, reused); !buserr.HasCode(err, "shared_forbidden") {
			t.Fatalf("different handle reused human session (passive=%v): %v", passive, err)
		}
	}
}

func TestNamedMailboxKeepsHumanOwnershipAcrossLeaseExpiry(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	now := int64(1000)
	human := EnsureOptions{
		Root: root, CWD: root, Host: "codex", Session: "casey-desktop",
		ActorKind: ActorKindOperator, Operator: &OperatorInfo{Handle: "casey", Name: "Casey"},
		Principal: "personal", CollisionPolicy: "name", Now: func() int64 { return now },
	}
	if _, err := EnsureIdentity(ctx, human); err != nil {
		t.Fatal(err)
	}
	now += DefaultLeaseTTLMS + 1
	agent := human
	agent.ActorKind = ActorKindAgent
	agent.Session = "another-session"
	if _, err := EnsureIdentity(ctx, agent); !buserr.HasCode(err, "shared_forbidden") {
		t.Fatalf("agent acquired offline operator's named mailbox: %v", err)
	}
	// A standalone legacy client also uses its principal as its delivery address.
	agent.CollisionPolicy = "separate"
	agent.Session = ""
	if _, err := EnsureIdentity(ctx, agent); !buserr.HasCode(err, "shared_forbidden") {
		t.Fatalf("legacy session acquired offline mailbox: %v", err)
	}
}
