package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type operatorStorageRace struct {
	target string
}

func (f operatorStorageRace) MarshalJSON() ([]byte, error) {
	if err := os.Mkdir(f.target, 0o700); err != nil {
		return nil, err
	}
	return []byte(`"fixture"`), nil
}

func TestOperatorSaveRejectsCompetingConfigCreation(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "config.json")
	env := map[string]string{"HOME": base, "AGENT_BUS_CONFIG": target}
	operator := map[string]any{"handle": operatorStorageRace{target: target}, "name": "Fixture"}
	if _, err := SaveUserOperator(env, "", operator); !buserr.HasCode(err, "io_error") {
		t.Fatalf("competing config creation did not return commit error: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		t.Fatalf("another writer's entry was replaced: %v", err)
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) != 1 {
		t.Fatalf("staging file was retained: %v, %v", entries, err)
	}
}

func TestConfigurationWriterDropsStagingAfterEncodingOrPathFailure(t *testing.T) {
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := writeUserConfig(root, "config.json", json.RawMessage("invalid JSON"), false); err == nil {
		t.Fatal("invalid JSON was published")
	}
	if err := writeUserConfig(root, filepath.Join("missing", "config.json"), initialConfig{}, false); err == nil {
		t.Fatal("config written beneath a missing directory")
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 0 {
		t.Fatalf("failed writes left temporary files: %v, %v", entries, err)
	}
}

func TestUnexpectedOptionalLayerShapesDoNotChangeTrustedRouting(t *testing.T) {
	dir := t.TempDir()
	base := writeJSON(t, filepath.Join(dir, "config.json"), `{
		"record": null,
		"protocol": {"registry": true},
		"adapters": {"local": {"type":"local", "tls":true}, "unrouted_fixture":false},
		"extensions": {"unrouted_fixture":false}
	}`)
	root := filepath.Join(dir, "state")
	cfg, err := LoadConfig(LoadOptions{CWD: dir, Env: map[string]string{
		"HOME": dir, "AGENT_BUS_CONFIG": base, "AGENT_BUS_ROOT": root,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent() == "unrouted_fixture" || cfg.RecordQueueDir() != filepath.Join(root, "records") ||
		len(cfg.Routes()) != 1 || cfg.Routes()[0] != "local" {
		t.Fatalf("unrouted or optional shapes interfered with local fallback: %v", cfg.Routes())
	}
}

func TestProjectBoundsRejectNumberAndNameFieldsOfTheWrongType(t *testing.T) {
	filtered, ignored := FilterProjectLayer(map[string]any{
		"rooms":  map[string]any{"max_open": false, "name_prefix": 1},
		"limits": map[string]any{"max_body_bytes": "1024"},
	})
	if len(filtered) != 0 || len(ignored) != 3 {
		t.Fatalf("untrusted project types were coerced: %v, %v", filtered, ignored)
	}
}
