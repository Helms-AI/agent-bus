package config

import "testing"

func TestCompatibilityDefaultsForOlderConfigFiles(t *testing.T) {
	raw := BuiltinDefaults()
	for _, key := range []string{"wire_codec", "plain_language", "operator"} {
		delete(raw, key)
	}
	if err := ValidateConfig(raw); err != nil {
		t.Fatalf("older configuration requires newly optional keys: %v", err)
	}
	cfg := &Config{Raw: map[string]any{
		"update": map[string]any{
			"policy": false, "channel": 1, "repo": []string{"local"}, "check_interval_hours": "unknown",
		},
		"limits": map[string]any{"max_body_bytes": "unknown"},
	}}
	update := cfg.UpdatePolicy()
	if update.Policy != "notify" || update.Channel != "stable" || update.CheckIntervalHours != 24 ||
		update.Repo == "" || cfg.MaxBodyBytes() != 16384 {
		t.Fatalf("incompatible optional values were not replaced by defaults: %+v", update)
	}
}
