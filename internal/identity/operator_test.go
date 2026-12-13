package identity

import (
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestValidateOperatorAndNormalization(t *testing.T) {
	if got, err := NormalizeActorKind(""); err != nil || got != ActorKindAgent {
		t.Fatalf("empty actor_kind = %q err=%v, want agent", got, err)
	}
	if got, err := NormalizeActorKind("human"); err != nil || got != ActorKindOperator {
		t.Fatalf("human actor_kind = %q err=%v, want operator", got, err)
	}
	if _, err := NormalizeActorKind("bot"); !buserr.HasCode(err, "usage") {
		t.Fatalf("invalid actor_kind err = %v, want usage", err)
	}

	if got, err := NormalizePresence("observing"); err != nil || got != PresenceViewing {
		t.Fatalf("observing presence = %q err=%v, want viewing", got, err)
	}
	if _, err := NormalizePresence("sleeping"); !buserr.HasCode(err, "usage") {
		t.Fatalf("invalid presence err = %v, want usage", err)
	}

	// Valid operator without email (default privacy)
	op, err := ValidateOperator(&OperatorInfo{Handle: "  Jane-Doe ", Name: " Jane Doe "})
	if err != nil {
		t.Fatalf("valid operator failed: %v", err)
	}
	if op.Handle != "jane-doe" || op.Name != "Jane Doe" || op.Email != "" || op.Source != "explicit" {
		t.Fatalf("unexpected normalized operator: %+v", op)
	}

	// Valid operator with opt-in email
	opEmail, err := ValidateOperator(&OperatorInfo{Handle: "jane.doe", Name: "Jane Doe", Email: "jane@example.test", Source: "git"})
	if err != nil || opEmail.Email != "jane@example.test" || opEmail.Source != "git" {
		t.Fatalf("valid operator with email failed: %+v err=%v", opEmail, err)
	}

	// Invalid handle, empty name, control chars, bad email, secret-shaped name
	badCases := []*OperatorInfo{
		{Handle: "", Name: "Jane"},
		{Handle: "has space", Name: "Jane"},
		{Handle: "-leading-dash", Name: "Jane"},
		{Handle: "jane", Name: ""},
		{Handle: "jane", Name: "Jane\nInjected"},
		{Handle: "jane", Name: "Jane", Email: "not-an-email"},
		{Handle: "jane", Name: "Jane", Email: "bad@localhost"},
		{Handle: "jane", Name: "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"},
	}
	for i, tc := range badCases {
		if _, err := ValidateOperator(tc); err == nil {
			t.Fatalf("case %d (%+v): expected validation error, got nil", i, tc)
		}
	}
}

func TestInferOperatorFromGit(t *testing.T) {
	tmp := t.TempDir()
	gitCfg := filepath.Join(tmp, "gitconfig")
	if err := os.WriteFile(gitCfg, []byte("[user]\n\tname = Ada Lovelace\n\temail = ada@analytical.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"PATH":              os.Getenv("PATH"),
		"HOME":              tmp,
		"GIT_CONFIG_GLOBAL": gitCfg,
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	got := InferOperatorFromGit(tmp, env)
	if !got.HasGitName || got.Name != "Ada Lovelace" {
		t.Fatalf("expected inferred git name, got %+v", got)
	}
	if !got.HasGitEmail || got.Email != "ada@analytical.example" {
		t.Fatalf("expected inferred git email, got %+v", got)
	}
	if got.Handle != "ada-lovelace" {
		t.Fatalf("expected derived handle ada-lovelace, got %q", got.Handle)
	}

	// Empty git config returns zero values without error.
	emptyCfg := filepath.Join(tmp, "empty-gitconfig")
	_ = os.WriteFile(emptyCfg, []byte(""), 0o600)
	env["GIT_CONFIG_GLOBAL"] = emptyCfg
	empty := InferOperatorFromGit(tmp, env)
	if empty.HasGitName || empty.HasGitEmail || empty.Handle != "" {
		t.Fatalf("expected empty git inference, got %+v", empty)
	}
}

func TestOperatorSessionLifecycleAttributionAndPresence(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	_ = os.MkdirAll(work, 0o755)
	dir := NewFileDirectory(filepath.Join(base, "dir"))

	// 1. Operator session without validated operator identity must fail cleanly with operator_required.
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root:      filepath.Join(base, "op-missing"),
		CWD:       work,
		ActorKind: ActorKindOperator,
		Directory: dir,
	}); !buserr.HasCode(err, "operator_required") {
		t.Fatalf("expected operator_required when operator is unset, got %v", err)
	}

	op := &OperatorInfo{Handle: "ada", Name: "Ada Lovelace", Source: "explicit"}

	// 2. Agent session launched by operator carries signed operator attribution.
	agentSess, err := EnsureIdentity(ctx, EnsureOptions{
		Root:      filepath.Join(base, "agent1"),
		CWD:       work,
		Host:      "claude",
		Session:   "agent-s1",
		Operator:  op,
		Directory: dir,
	})
	if err != nil {
		t.Fatalf("agent EnsureIdentity failed: %v", err)
	}
	if agentSess.ActorKind != ActorKindAgent || agentSess.Operator == nil || agentSess.Operator.Handle != "ada" {
		t.Fatalf("expected agent with operator attribution, got kind=%q op=%+v", agentSess.ActorKind, agentSess.Operator)
	}

	// 3. Operator viewer session registers actor_kind=operator, presence=viewing, viewing_room.
	opSess, err := EnsureIdentity(ctx, EnsureOptions{
		Root:        filepath.Join(base, "op1"),
		CWD:         work,
		ActorKind:   ActorKindOperator,
		Operator:    op,
		Presence:    PresenceViewing,
		ViewingRoom: "design-review",
		Directory:   dir,
	})
	if err != nil {
		t.Fatalf("operator EnsureIdentity failed: %v", err)
	}
	if opSess.ActorKind != ActorKindOperator || opSess.Presence != PresenceViewing || opSess.ViewingRoom != "design-review" {
		t.Fatalf("unexpected operator session: kind=%q pres=%q room=%q", opSess.ActorKind, opSess.Presence, opSess.ViewingRoom)
	}

	// 4. ListSessions filters by actor_kind, operator handle, and viewing_room.
	opsOnly, err := ListSessions(ctx, dir, ListOptions{ActorKind: ActorKindOperator})
	if err != nil || len(opsOnly) != 1 || opsOnly[0].Address != opSess.Address || opsOnly[0].ViewingRoom != "design-review" {
		t.Fatalf("operator filter got %+v err=%v", opsOnly, err)
	}
	byAda, err := ListSessions(ctx, dir, ListOptions{Operator: "ada"})
	if err != nil || len(byAda) != 2 {
		t.Fatalf("operator=ada filter want 2 (agent+operator), got %+v err=%v", byAda, err)
	}
	viewing, err := ListSessions(ctx, dir, ListOptions{ViewingRoom: "design-review"})
	if err != nil || len(viewing) != 1 || viewing[0].Address != opSess.Address {
		t.Fatalf("viewing_room filter got %+v err=%v", viewing, err)
	}

	// 5. SetPresence switches cleanly to active and clears viewing_room.
	if err := opSess.SetPresence(ctx, PresenceActive, ""); err != nil {
		t.Fatalf("SetPresence failed: %v", err)
	}
	viewingAfter, err := ListSessions(ctx, dir, ListOptions{ViewingRoom: "design-review"})
	if err != nil || len(viewingAfter) != 0 {
		t.Fatalf("expected 0 viewers after clearing viewing_room, got %+v err=%v", viewingAfter, err)
	}
}
