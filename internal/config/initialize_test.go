package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestInitializeCreatesPrivateProfileAndHonorsForce(t *testing.T) {
	cwd := t.TempDir()
	env := map[string]string{
		"HOME":              cwd,
		"AGENT_BUS_CONFIG":  "settings/config.json",
		"AGENT_BUS_PROFILE": "team",
		"AGENT_BUS_AGENT":   "fixture-agent",
		"XDG_STATE_HOME":    filepath.Join(cwd, "state"),
	}
	opts := InitOptions{Env: env, CWD: cwd}
	wantPath := filepath.Join(cwd, "settings", "profiles", "team.json")
	wantRoot := filepath.Join(cwd, "state", "agent-bus", "profiles", "team")
	created, err := Initialize(opts)
	if err != nil || created != (InitResult{Path: wantPath, Created: true, Root: wantRoot, Agent: "fixture-agent"}) {
		t.Fatalf("initialize: %+v, %v", created, err)
	}
	info, err := os.Stat(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("profile shared with other users: %v", info.Mode().Perm())
	}

	opts.Agent, opts.Root = "replacement", "custom-state"
	retained, err := Initialize(opts)
	if err != nil || retained != (InitResult{Path: wantPath}) {
		t.Fatalf("non-forced initialize: %+v, %v", retained, err)
	}
	loadEnv := map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": filepath.Join(cwd, "settings", "config.json")}
	current, err := LoadConfig(LoadOptions{CWD: cwd, Env: loadEnv, Profile: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if current.Agent() != "fixture-agent" || current.Root() != wantRoot {
		t.Fatalf("unexpected profile contents: agent %q, root %q", current.Agent(), current.Root())
	}

	opts.Force = true
	replaced, err := Initialize(opts)
	if err != nil || !replaced.Created || replaced.Path != wantPath {
		t.Fatalf("forced initialize: %+v, %v", replaced, err)
	}
	current, err = LoadConfig(LoadOptions{CWD: cwd, Env: loadEnv, Profile: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if current.Agent() != opts.Agent || current.Root() != filepath.Join(cwd, opts.Root) ||
		!slices.Equal(current.Routes(), []string{"local"}) {
		t.Fatalf("unexpected replacement: agent %q, root %q, routes %v", current.Agent(), current.Root(), current.Routes())
	}
	entries, err := os.ReadDir(filepath.Dir(wantPath))
	if err != nil || len(entries) != 1 || entries[0].Name() != "team.json" {
		t.Fatalf("unexpected files after replacement: %v, %v", entries, err)
	}
}

func TestInitializeRejectsInvalidTargets(t *testing.T) {
	cwd := t.TempDir()
	for _, scenario := range []string{"invalid profile", "profile directory is a file", "config is a directory", "state root is a file"} {
		t.Run(scenario, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, "config.json")
			opts := InitOptions{CWD: cwd, Env: map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": path}, Force: true}
			switch scenario {
			case "invalid profile":
				opts.Profile = "../outside"
			case "profile directory is a file":
				opts.Profile = "team"
				writeJSON(t, filepath.Join(base, "profiles"), "existing data")
			case "config is a directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "state root is a file":
				opts.Root = writeJSON(t, filepath.Join(base, "state"), "existing data")
			}
			if result, err := Initialize(opts); err == nil || result.Created {
				t.Fatalf("unexpected initialization for %s: %+v %v", scenario, result, err)
			} else if scenario != "state root is a file" && !buserr.HasCode(err, "bad_config") {
				t.Fatalf("expected a configuration error: %v", err)
			}
		})
	}
}
