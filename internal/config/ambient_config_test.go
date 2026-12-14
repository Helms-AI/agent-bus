package config

import (
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestLoadConfigReadsOnlySelectedAmbientOverrides(t *testing.T) {
	dir := t.TempDir()
	path := writeJSON(t, filepath.Join(dir, "config.json"), `{
		"plain_language":null,"project_scope":"","wire_codec":null,"agent":"from-file"
	}`)
	t.Setenv("AGENT_BUS_CONFIG", path)
	t.Setenv("AGENT_BUS_AGENT", "from-environment")
	t.Setenv("AGENT_BUS_ROOT", filepath.Join(dir, "root"))
	t.Setenv("AGENT_BUS_PLAIN_LANGUAGE", "warn")
	t.Setenv("AGENT_BUS_NO_PROJECT_CONFIG", "1")
	t.Setenv("AGENT_BUS_WIRE_CODEC", "")
	t.Setenv("AGENT_BUS_PROFILE", "")
	cfg, err := LoadConfig(LoadOptions{Home: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0] != path || cfg.Agent() != "from-environment" ||
		cfg.PlainLanguagePolicy().Mode != "warn" || cfg.Raw["wire_codec"] != "auto" {
		t.Fatalf("trusted ambient layers were not applied: sources=%v agent=%q policy=%v codec=%v",
			cfg.Sources, cfg.Agent(), cfg.PlainLanguagePolicy(), cfg.Raw["wire_codec"])
	}
	var absent *Config
	if absent.OperatorMap() != nil {
		t.Fatal("missing config reported an operator")
	}
}

func TestConfigReportsBrokenProfileSymlinkAndUnreadableRegistry(t *testing.T) {
	dir := t.TempDir()
	path := writeJSON(t, filepath.Join(dir, "config.json"), "{}")
	profiles := filepath.Join(dir, "profiles")
	if err := os.Mkdir(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(profiles, "absent.json"), filepath.Join(profiles, "fixture.json")); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": path}
	if _, err := LoadConfig(LoadOptions{CWD: dir, Env: env, Profile: "fixture"}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("broken symbolic link was silently ignored: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "registry.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(LoadOptions{CWD: dir, Env: env}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unreadable registry was silently ignored: %v", err)
	}
}
