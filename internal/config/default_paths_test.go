package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestInitializeUsesXDGPathsAndLocalDefaults(t *testing.T) {
	dir := t.TempDir()
	configHome := filepath.Join(dir, "config")
	stateHome := filepath.Join(dir, "state")
	env := map[string]string{"XDG_CONFIG_HOME": configHome, "XDG_STATE_HOME": stateHome}
	result, err := Initialize(InitOptions{CWD: dir, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != filepath.Join(configHome, "agent-bus", "config.json") ||
		result.Root != filepath.Join(stateHome, "agent-bus") || !result.Created || result.Agent != "agent-alpha" {
		t.Fatalf("unexpected XDG defaults: %+v", result)
	}
	cfg, err := LoadConfig(LoadOptions{CWD: dir, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent() != result.Agent || cfg.Root() != result.Root {
		t.Fatalf("initialized defaults did not reload: agent=%q root=%q", cfg.Agent(), cfg.Root())
	}
}

func TestInitAndSaveRefuseNonDirectoriesWithoutReplacingFiles(t *testing.T) {
	dir := t.TempDir()
	plain := writeJSON(t, filepath.Join(dir, "plain"), "fixture")
	cfgPath := filepath.Join(plain, "config.json")
	env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": cfgPath}
	if _, err := Initialize(InitOptions{CWD: dir, Env: env}); err == nil {
		t.Fatal("initialized beneath a regular file")
	}
	if _, err := SaveUserOperator(env, "", nil); err == nil {
		t.Fatal("saved beneath a regular file")
	}
	content, err := os.ReadFile(plain)
	if err != nil || string(content) != "fixture" {
		t.Fatalf("blocked operation altered the original file: %v", err)
	}

	profiles := filepath.Join(dir, "profiles")
	if err := os.Mkdir(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	normal := writeJSON(t, filepath.Join(dir, "config.json"), "{}")
	target := filepath.Join(profiles, "fixture.json")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	env["AGENT_BUS_CONFIG"] = normal
	if _, err := SaveUserOperator(env, "fixture", nil); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("non-regular profile did not return bad_config: %v", err)
	}
	if _, err := SaveUserOperator(env, "", map[string]any{"handle": func() {}}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("non-serializable operator configuration: %v", err)
	}
}

func TestConfigEnvironmentCanLimitProjectScope(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "project")
	inner := filepath.Join(outer, "child")
	project := writeJSON(t, filepath.Join(outer, ProjectFile), `{"poll_ms":1800}`)
	writeJSON(t, filepath.Join(inner, ProjectFile), `{"poll_ms":1700}`)
	env := map[string]string{"HOME": base, "AGENT_BUS_PROJECT_SCOPE": "ancestors"}
	cfg, err := LoadConfig(LoadOptions{CWD: inner, Env: env, Scope: "global"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollMS() != 1700 || cfg.Provenance["project_scope"] != "environment" || !strings.HasSuffix(cfg.Provenance["poll_ms"], filepath.Join("child", ProjectFile)) {
		t.Fatalf("ancestor scope did not use child precedence: %+v", cfg.Provenance)
	}
	env["AGENT_BUS_PROJECT_SCOPE"] = "exact"
	cfg, err = LoadConfig(LoadOptions{CWD: outer, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollMS() != 1800 || cfg.Provenance["poll_ms"] != project || len(cfg.Sources) != 1 {
		t.Fatalf("exact scope did not use only the selected directory: %v", cfg.Sources)
	}
}
