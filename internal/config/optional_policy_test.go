package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestEmptyOptionalPoliciesPreserveDefaultBehavior(t *testing.T) {
	for _, fields := range []map[string]any{
		{"wire_codec": nil, "plain_language": nil, "update": nil, "operator": nil},
		{"plain_language": map[string]any{}, "update": map[string]any{"policy": ""}, "operator": map[string]any{}},
		{"plain_language": map[string]any{"mode": nil}, "operator": map[string]any{"handle": "fixture", "name": "Fixture"}},
		{"operator": map[string]any{"handle": "fixture", "name": "Fixture", "email": nil}},
		{"operator": map[string]any{"handle": "fixture", "name": "Fixture", "email": " "}},
	} {
		raw := BuiltinDefaults()
		for key, value := range fields {
			raw[key] = value
		}
		if err := ValidateConfig(raw); err != nil {
			t.Fatalf("an omitted optional value prevented startup: %v", err)
		}
	}
	for _, cases := range []struct {
		key   string
		value any
	}{
		{"routes", "local"},
		{"operator", map[string]any{"handle": "fixture", "name": "Fixture", "email": strings.Repeat("a", 255) + "@example.test"}},
	} {
		raw := BuiltinDefaults()
		raw[cases.key] = cases.value
		if err := ValidateConfig(raw); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("malformed optional setting accepted: %s %v", cases.key, err)
		}
	}
	cfg := &Config{Raw: map[string]any{
		"root":   t.TempDir(),
		"update": map[string]any{"policy": "", "channel": "", "repo": "", "check_interval_hours": 0},
	}}
	if got := cfg.UpdatePolicy(); got.Policy != "notify" || got.Channel != "stable" || got.CheckIntervalHours != 24 || got.Repo == "" {
		t.Fatalf("explicit empty preferences did not use updater defaults: %+v", got)
	}
	if cfg.MaxBodyBytes() != 16384 || cfg.RecordQueueDir() != filepath.Join(cfg.Root(), "records") {
		t.Fatal("missing records or limits object did not use safe defaults")
	}
}

func TestRegularBlankUserConfigCanRecordOperator(t *testing.T) {
	dir := t.TempDir()
	base := writeJSON(t, filepath.Join(dir, "config.json"), "\n ")
	env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": base}
	op := map[string]any{"handle": "fixture", "name": "Fixture"}
	if saved, err := SaveUserOperator(env, "", op); err != nil || saved != base {
		t.Fatalf("blank config was not safe to initialize: %q, %v", saved, err)
	}
	if _, err := SaveUserOperator(env, "../invalid", op); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("invalid profile name reached storage: %v", err)
	}
}

func TestLinkedProfileMayResolveWithinTheSamePrivateProfilesDirectory(t *testing.T) {
	dir := t.TempDir()
	base := writeJSON(t, filepath.Join(dir, "config.json"), "{}")
	real := writeJSON(t, filepath.Join(dir, "profiles", "real.json"), `{"agent":"fixture"}`)
	alias := filepath.Join(filepath.Dir(real), "alias.json")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(LoadOptions{CWD: dir, Env: map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": base}, Profile: "alias"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent() != "fixture" || cfg.Profile != "alias" || cfg.Provenance["agent"] != alias {
		t.Fatalf("linked profile was not attributed to its selected name: agent=%q profile=%q provenance=%q",
			cfg.Agent(), cfg.Profile, cfg.Provenance["agent"])
	}
}
