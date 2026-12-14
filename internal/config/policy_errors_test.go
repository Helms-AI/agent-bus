package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/plainenglish"
)

func TestTrustedConfigRejectsInvalidPolicyTypesAndValues(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"agent", "two words"},
		{"project_scope", "external"},
		{"routes", []any{}},
		{"routes", []any{false}},
		{"plain_language", false},
		{"plain_language", map[string]any{"mode": 1}},
		{"plain_language", map[string]any{"mode": "strictest"}},
		{"update", map[string]any{"policy": "always"}},
		{"operator", "opaque"},
		{"operator", map[string]any{"handle": "fixture", "name": "Fixture", "email": 12}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			cfg := BuiltinDefaults()
			cfg[tc.field] = tc.value
			if err := ValidateConfig(cfg); !buserr.HasCode(err, "bad_config") {
				t.Fatalf("invalid %s passed validation: %v", tc.field, err)
			}
		})
	}
}

func TestRuntimeAccessorsUseSafeFallbacksForMissingOptionalSettings(t *testing.T) {
	root := t.TempDir()
	var absent *Config
	if absent.PlainLanguagePolicy().Mode != plainenglish.DefaultPolicy().Mode || absent.WireCodec() != "auto" {
		t.Fatal("nil config lost default wire or language policy")
	}
	cfg := &Config{Raw: map[string]any{
		"root": root, "routes": []any{"local", 1}, "wire_codec": "unsupported",
		"record": map[string]any{"queue_dir": true},
		"limits": map[string]any{"max_body_bytes": -10},
	}}
	if cfg.RecordQueueDir() != filepath.Join(root, "records") || cfg.WireCodec() != "auto" ||
		cfg.PollMS() != 30000 || cfg.MaxBodyBytes() != 16384 || len(cfg.Routes()) != 1 ||
		cfg.Routes()[0] != "local" || cfg.UpdatePolicy().Policy != "notify" {
		t.Fatal("incomplete config did not use safe defaults")
	}
	cfg.Raw["limits"] = map[string]any{"max_body_bytes": json.Number("256")}
	if cfg.MaxBodyBytes() != 256 {
		t.Fatalf("valid body size override ignored: %d", cfg.MaxBodyBytes())
	}
}

func TestSaveUserOperatorKeepsUnreadableAndUnrelatedConfigIntact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": path}
	operator := map[string]any{"handle": "fixture", "name": "Fixture Operator"}
	for _, raw := range []string{"null", "not JSON", "[]"} {
		writeJSON(t, path, raw)
		if _, err := SaveUserOperator(env, "", operator); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("malformed config accepted: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != raw {
			t.Fatalf("malformed configuration overwritten: %v", err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := SaveUserOperator(env, "", operator); err != nil || got != path {
		t.Fatalf("create user configuration: %q, %v", got, err)
	}
	writeJSON(t, path, `{"newer_shape":9007199254740993,"operator":{"handle":"fixture","name":"Fixture Operator"}}`)
	if got, err := SaveUserOperator(env, "", nil); err != nil || got != path {
		t.Fatalf("remove operator config: %q, %v", got, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "operator") || !strings.Contains(string(data), "9007199254740993") {
		t.Fatalf("removal changed unrelated settings: %v", err)
	}
}
