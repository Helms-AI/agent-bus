package service

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

type failedPromptInput struct{ err error }

func (r failedPromptInput) Read(_ []byte) (int, error) { return 0, r.err }

func newOperatorSetupFixture(t *testing.T) (cli.Runtime, map[string]string, string) {
	t.Helper()
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	gitConfig := filepath.Join(dir, "isolated-gitconfig")
	if err := os.WriteFile(gitConfig, []byte("[user]\n name = Fixture Person\n email = fixture@example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, "XDG_CONFIG_HOME": config, "GIT_CONFIG_GLOBAL": gitConfig,
		"GIT_CONFIG_NOSYSTEM": "1"}
	return cli.Runtime{CWD: dir, Env: env}, env, filepath.Join(config, "agent-bus", "config.json")
}

func TestOperatorSetupInterruptionsNeverPersistPartialIdentity(t *testing.T) {
	interrupted := errors.New("fixture prompt input was interrupted")
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"display name", ""},
		{"handle", "New Reviewer\n"},
		{"sharing decision", "New Reviewer\nnew-reviewer\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, env, path := newOperatorSetupFixture(t)
			rt.Stdin = io.MultiReader(strings.NewReader(tc.input), failedPromptInput{interrupted})
			result, err := configureOperatorDuringSetup(&rt, env, cli.ParsedFlags{}, io.Discard)
			if result != nil || !errors.Is(err, interrupted) {
				t.Fatalf("operator setup swallowed read failure: %+v (%v)", result, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("partial input persisted an identity or created a profile: %v", err)
			}
		})
	}
}

func TestOperatorSetupDistinguishesExplicitIdentityFromEmailSharing(t *testing.T) {
	for _, tc := range []struct {
		name, email, source string
		flags               cli.ParsedFlags
		input               string
	}{
		{name: "explicit name without consent", source: "explicit",
			flags: cli.ParsedFlags{Values: map[string][]string{"operator-name": {"New Reviewer"}},
				Explicit: map[string]bool{"operator-name": true}}},
		{name: "explicit name and git email consent", source: "explicit", email: "fixture@example.test",
			flags: cli.ParsedFlags{Values: map[string][]string{"operator-name": {"New Reviewer"}},
				Explicit: map[string]bool{"operator-name": true}, Bools: map[string]bool{"share-email": true}}},
		{name: "git defaults without consent", source: "git",
			flags: cli.ParsedFlags{Bools: map[string]bool{"operator-from-git": true}}},
		{name: "interactive alternate name and consent", source: "explicit", email: "fixture@example.test",
			input: "Alternative Reviewer\nalt-reviewer\nyes\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, env, path := newOperatorSetupFixture(t)
			rt.Stdin = strings.NewReader(tc.input)
			op, err := configureOperatorDuringSetup(&rt, env, tc.flags, io.Discard)
			if err != nil || op == nil || op.Handle == "" || op.Email != tc.email || op.Source != tc.source {
				t.Fatalf("operator source or consent not preserved: %+v (%v)", op, err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var saved struct {
				Operator identity.OperatorInfo `json:"operator"`
			}
			if err := json.Unmarshal(data, &saved); err != nil || saved.Operator != *op {
				t.Fatalf("persisted operator disagrees with setup: %+v (%v)", saved.Operator, err)
			}
			// An ordinary rerun reuses the trusted operator without consulting stdin.
			rt.Stdin = failedPromptInput{errors.New("unwanted operator prompt")}
			reused, err := configureOperatorDuringSetup(&rt, env, cli.ParsedFlags{}, io.Discard)
			if err != nil || reused == nil || *reused != *op {
				t.Fatalf("existing trusted operator was not reused: %+v (%v)", reused, err)
			}
		})
	}
}

func TestOperatorSetupInvalidExplicitUpdateKeepsTrustedConfiguration(t *testing.T) {
	rt, env, path := newOperatorSetupFixture(t)
	valid := cli.ParsedFlags{Values: map[string][]string{"operator-name": {"Fixture Reviewer"}},
		Explicit: map[string]bool{"operator-name": true}}
	if _, err := configureOperatorDuringSetup(&rt, env, valid, io.Discard); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	invalid := cli.ParsedFlags{
		Values:   map[string][]string{"operator-name": {"Fixture Reviewer"}, "operator-handle": {"not a handle"}},
		Explicit: map[string]bool{"operator-name": true, "operator-handle": true},
	}
	if op, err := configureOperatorDuringSetup(&rt, env, invalid, io.Discard); err == nil || op != nil {
		t.Fatalf("invalid update accepted: %+v (%v)", op, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatalf("invalid update touched trusted profile: %v", err)
	}
}
