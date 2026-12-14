package config

import (
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestTrustedPathsResolveFromTheirLayerWhileEnvironmentOverridesUseWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	settings := filepath.Join(home, "settings")
	work := filepath.Join(home, "work")
	base := writeJSON(t, filepath.Join(settings, "config.json"), `{
		"profile": "team",
		"poll_ms": 2200,
		"protocol": {"public_key_file":"keys/public.pem","signing_key_file":"keys/signing.pem","registry":{"directory":"protocol"}},
		"record": {"queue_dir":"queue"},
		"adapters": {"local":{"type":"local","root":"mail"}}
	}`)
	profile := writeJSON(t, filepath.Join(settings, "profiles", "team.json"), `{
		"adapters":{"primary":{"type":"nats","creds_file":"broker.creds","enrollment_credentials_dir":"fixture","tls":{"ca_file":"ca.pem","cert_file":"client.pem","key_file":"client-key.pem","creds_file":"local.creds"}}},
		"extensions": {"observer":{"type":"wiretap","sink":"archive/events.ndjson","checkpoint_file":"archive/position"}}
	}`)
	project := writeJSON(t, filepath.Join(work, ProjectFile), `{"poll_ms":1500,"plain_language":{"mode":"off"}}`)
	env := map[string]string{
		"HOME": home, "AGENT_BUS_CONFIG": base, "AGENT_BUS_AGENT": "local-fixture",
		"AGENT_BUS_ROOT": "runtime", "AGENT_BUS_NO_PROJECT_CONFIG": "1", "AGENT_BUS_PLAIN_LANGUAGE": " WARN ",
	}
	cfg, err := LoadConfig(LoadOptions{CWD: work, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Profile != "team" || cfg.Agent() != "local-fixture" || cfg.Root() != filepath.Join(work, "runtime") ||
		cfg.PollMS() != 2200 || cfg.PlainLanguagePolicy().Mode != "warn" || len(cfg.ProjectIgnored) != 0 {
		t.Fatalf("unexpected trusted overrides: profile=%q agent=%q root=%q poll=%d policy=%v",
			cfg.Profile, cfg.Agent(), cfg.Root(), cfg.PollMS(), cfg.PlainLanguagePolicy())
	}

	protocol := cfg.Raw["protocol"].(map[string]any)
	registry := protocol["registry"].(map[string]any)
	adapters := cfg.Raw["adapters"].(map[string]any)
	nats := adapters["primary"].(map[string]any)
	tls := nats["tls"].(map[string]any)
	extension := cfg.Raw["extensions"].(map[string]any)["observer"].(map[string]any)
	profileDir := filepath.Dir(profile)
	for _, tc := range []struct {
		label string
		path  any
		want  string
	}{
		{"record queue", cfg.RecordQueueDir(), filepath.Join(settings, "queue")},
		{"protocol public key", protocol["public_key_file"], filepath.Join(settings, "keys", "public.pem")},
		{"protocol signing key", protocol["signing_key_file"], filepath.Join(settings, "keys", "signing.pem")},
		{"protocol registry", registry["directory"], filepath.Join(settings, "protocol")},
		{"local adapter root", adapters["local"].(map[string]any)["root"], filepath.Join(settings, "mail")},
		{"broker credentials", nats["creds_file"], filepath.Join(profileDir, "broker.creds")},
		{"enrollment directory", nats["enrollment_credentials_dir"], filepath.Join(profileDir, "fixture")},
		{"TLS CA", tls["ca_file"], filepath.Join(profileDir, "ca.pem")},
		{"TLS certificate", tls["cert_file"], filepath.Join(profileDir, "client.pem")},
		{"TLS key", tls["key_file"], filepath.Join(profileDir, "client-key.pem")},
		{"TLS credentials", tls["creds_file"], filepath.Join(profileDir, "local.creds")},
		{"observer sink", extension["sink"], filepath.Join(profileDir, "archive", "events.ndjson")},
		{"observer checkpoint", extension["checkpoint_file"], filepath.Join(profileDir, "archive", "position")},
	} {
		if tc.path != tc.want {
			t.Errorf("%s resolved to %v, want %q", tc.label, tc.path, tc.want)
		}
	}
	delete(env, "AGENT_BUS_NO_PROJECT_CONFIG")
	cfg, err = LoadConfig(LoadOptions{CWD: work, Env: env, Scope: "exact"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollMS() != 1500 || cfg.Provenance["poll_ms"] != project || cfg.PlainLanguagePolicy().Mode != "warn" ||
		len(cfg.ProjectIgnored) != 1 || cfg.ProjectIgnored[0].File != project {
		t.Fatalf("project scope did not preserve ownership boundaries: %+v", cfg.ProjectIgnored)
	}
}

func TestUnreadableConfigurationLayersFailInsteadOfFallingBack(t *testing.T) {
	for _, scenario := range []struct {
		path string
		text string
	}{
		{"registry.json", "["},
		{"config.json", "null"},
		{"explicit.json", "false"},
		{"profiles/team.json", "unexpected"},
		{"profiles/registries/team.json", "[]"},
		{ProjectFile, "{"},
	} {
		t.Run(scenario.path, func(t *testing.T) {
			dir := t.TempDir()
			config := writeJSON(t, filepath.Join(dir, "config.json"), `{"registry_file":"explicit.json"}`)
			opts := LoadOptions{CWD: dir, Env: map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": config}}
			if scenario.path == "profiles/team.json" || scenario.path == "profiles/registries/team.json" {
				opts.Profile = "team"
				writeJSON(t, filepath.Join(dir, "profiles", "team.json"), "{}")
			}
			writeJSON(t, filepath.Join(dir, scenario.path), scenario.text)
			if cfg, err := LoadConfig(opts); cfg != nil || !buserr.HasCode(err, "bad_config") {
				t.Fatalf("damaged layer silently replaced: config=%v, error=%v", cfg != nil, err)
			}
		})
	}
}
