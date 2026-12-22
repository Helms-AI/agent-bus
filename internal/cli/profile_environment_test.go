package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const launchFixtureValue = "fixture-value-never-printed"

type launchFixture struct {
	home, work, root string
	env              map[string]string
}

func newLaunchFixture(t *testing.T) launchFixture {
	t.Helper()
	home := t.TempDir()
	f := launchFixture{
		home: home, work: filepath.Join(home, "work"), root: filepath.Join(home, "team-root"),
		env: map[string]string{
			"HOME": home, "AGENT_BUS_AGENT": "inherited-pane", "AGENT_BUS_ROOT": filepath.Join(home, "inherited-root"),
		},
	}
	dir := filepath.Join(home, ".config", "agent-bus")
	writeJSON := func(path string, value map[string]any) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(f.work, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSON(filepath.Join(dir, "config.json"), map[string]any{"agent": "default-agent"})
	writeJSON(filepath.Join(dir, "profiles", "team-bus.json"), map[string]any{"routes": []string{"local"}, "poll_ms": 4321})
	writeJSON(filepath.Join(dir, "profiles", "reviewer.json"), map[string]any{"env": map[string]any{
		"AGENT_BUS_CONFIG": "team-bus.json", "AGENT_BUS_ROOT": f.root, "AGENT_BUS_AGENT": "reviewer",
		"AGENT_BUS_SESSION_ID": "reviewer-pinned", "TEAM_BUS_TOKEN": launchFixtureValue,
	}})
	writeJSON(filepath.Join(dir, "profiles", "unsafe.json"), map[string]any{"env": map[string]any{"PATH": "/elsewhere"}})
	return f
}

func (f launchFixture) run(t *testing.T, extra map[string]string, args ...string) (int, string, string) {
	t.Helper()
	env := copyEnv(f.env)
	for k, v := range extra {
		env[k] = v
	}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), args, Runtime{CWD: f.work, Env: env, Stdout: &out, Stderr: &errOut})
	return code, out.String(), errOut.String()
}

func TestSelectedProfileAppliesItsEnvironment(t *testing.T) {
	for name, tc := range map[string]struct {
		extra map[string]string
		args  []string
	}{
		"flag":        {args: []string{"config", "explain", "--json", "--profile", "reviewer"}},
		"environment": {extra: map[string]string{"AGENT_BUS_PROFILE": "reviewer"}, args: []string{"config", "explain", "--json"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLaunchFixture(t)
			code, out, errOut := f.run(t, tc.extra, tc.args...)
			if code != ExitOK {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			var got struct {
				Effective struct {
					Agent  string  `json:"agent"`
					Root   string  `json:"root"`
					PollMS float64 `json:"poll_ms"`
				} `json:"effective"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			if got.Effective.Agent != "reviewer" || got.Effective.Root != f.root || got.Effective.PollMS != 4321 {
				t.Fatalf("profile environment not applied: %+v", got.Effective)
			}
			if strings.Contains(out+errOut, launchFixtureValue) {
				t.Fatal("config explain printed a profile environment value")
			}
		})
	}
}

func TestProfileEnvironmentGivesASessionItsOwnIdentity(t *testing.T) {
	f := newLaunchFixture(t)
	address := func(extra map[string]string, args ...string) (string, string) {
		t.Helper()
		code, out, errOut := f.run(t, extra, append([]string{"identity", "ensure", "--json"}, args...)...)
		if code != ExitOK {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		var got struct {
			Address string `json:"address"`
			Agent   string `json:"agent"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		return got.Address, got.Agent
	}
	first, agent := address(map[string]string{"AGENT_BUS_PROFILE": "reviewer", "CLAUDE_CODE_SESSION_ID": "one"})
	restarted, _ := address(map[string]string{"AGENT_BUS_PROFILE": "reviewer", "CLAUDE_CODE_SESSION_ID": "two"})
	if agent != "reviewer" || first != restarted {
		t.Fatalf("restart changed the pinned identity: agent=%s %s -> %s", agent, first, restarted)
	}
	if _, agent = address(nil, "--profile", "reviewer", "--agent", "explicit"); agent != "explicit" {
		t.Fatalf("an explicit flag must win over the profile, got %s", agent)
	}
}

func TestProfileEnvironmentRejectsProcessControlNames(t *testing.T) {
	f := newLaunchFixture(t)
	code, _, errOut := f.run(t, nil, "config", "explain", "--profile", "unsafe")
	if code == ExitOK || !strings.Contains(errOut, "PATH") {
		t.Fatalf("unsafe name accepted: exit %d %s", code, errOut)
	}
	if code, _, errOut = f.run(t, nil, "config", "explain", "--profile", "missing"); code == ExitOK || !strings.Contains(errOut, "not found") {
		t.Fatalf("missing profile: exit %d %s", code, errOut)
	}
}
