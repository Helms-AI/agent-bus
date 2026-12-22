package identity

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

func TestStandaloneMailboxSurvivesAnotherSessionWithItsAgentName(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	ensure := func(session string) *Session {
		t.Helper()
		s, err := EnsureIdentity(context.Background(), EnsureOptions{Root: root, CWD: work, Principal: "shared-pane", Host: "claude", Session: session})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := ensure("")
	if !first.Legacy {
		t.Fatal("the first standalone session should own its agent name")
	}
	ensure("other-session")
	if again := ensure(""); again.Legacy != first.Legacy || again.Mailbox != first.Mailbox || again.Address != first.Address {
		t.Fatalf("mailbox switched: legacy %v -> %v, %s -> %s", first.Legacy, again.Legacy, first.Mailbox, again.Mailbox)
	}
}

func TestSelectAnAddressHeldOnThisDevice(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	dir := NewFileDirectory(filepath.Join(root, "identity", "directory"))
	base := EnsureOptions{Root: root, CWD: work, Directory: dir}
	member := base
	member.Principal, member.Host, member.Session = "worker", "claude", "original"
	want, err := EnsureIdentity(context.Background(), member)
	if err != nil {
		t.Fatal(err)
	}

	selected := base
	selected.Address, selected.CWD = want.Address, t.TempDir()
	got, err := EnsureIdentity(context.Background(), selected)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Address != want.Address || got.Principal != "worker" || got.Host != "claude" {
		t.Fatalf("selected %+v, want %s", got, want.Address)
	}

	later := selected
	later.Now = func() int64 { return time.Now().Add(48 * time.Hour).UnixMilli() }
	if got, err = EnsureIdentity(context.Background(), later); err != nil || got.Address != want.Address {
		t.Fatalf("an expired lease must not lose the address: %v", err)
	}

	stranger := selected
	stranger.Root = t.TempDir() // same directory, but no private key here
	if _, err = EnsureIdentity(context.Background(), stranger); !errors.HasCode(err, "unknown_sender") {
		t.Fatalf("selected an address without its key: %v", err)
	}
	human := selected
	human.ActorKind, human.Operator = ActorKindOperator, &OperatorInfo{Handle: "reviewer", Name: "Reviewer"}
	if _, err = EnsureIdentity(context.Background(), human); !errors.HasCode(err, "shared_forbidden") {
		t.Fatalf("selection changed the actor kind: %v", err)
	}
}

func TestLaunchIdentityPrefersTheSelectedHarness(t *testing.T) {
	env := map[string]string{"AGENT_BUS_HOST": "codex", "CODEX_THREAD_ID": "codex-thread", "CLAUDE_CODE_SESSION_ID": "claude-session"}
	for range 40 {
		if got := LaunchIdentity(LaunchOptions{Env: env}); got.SessionID != "codex-thread" {
			t.Fatalf("used the session of another harness: %+v", got)
		}
	}
	delete(env, "AGENT_BUS_HOST")
	want := LaunchIdentity(LaunchOptions{Env: env})
	for range 40 {
		if got := LaunchIdentity(LaunchOptions{Env: env}); got.Host != want.Host || got.SessionID != want.SessionID {
			t.Fatalf("identity changed between calls: %+v, %+v", want, got)
		}
	}
}
