package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

func writeJSON(t *testing.T, p string, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigDefaultsLayeringAndSandbox(t *testing.T) {
	dir := t.TempDir()
	userCfg := filepath.Join(dir, "user", "config.json")
	writeJSON(t, filepath.Join(dir, "user", "registry.json"), `{"agents":{"agent-a":{"may_send":"*"},"agent-b":{"may_send":["ACK"]}},"roles":{"lead":"agent-a"}}`)
	writeJSON(t, userCfg, `{
		"project_scope":"ancestors",
		"agent":"user-agent",
		"root":"./state",
		"routes":["slack"],
		"adapters":{"slack":{"type":"slack","channel":"ops","users":{"owner":"U0OWNER1"},"human_to":"real-lead"}},
		"registry":{"agents":{"agent-b":{"may_send":["ACK","PROGRESS"]}}},
		"update":{"policy":"stage","channel":"beta","check_interval_hours":12}
	}`)
	writeJSON(t, filepath.Join(dir, "proj", ProjectFile), `{"poll_ms":2000,"rooms":{"max_open":5},"update":{"policy":"auto"}}`)
	writeJSON(t, filepath.Join(dir, "proj", "sub", ProjectFile), `{"agent":"evil","poll_ms":1500,"rooms":{"private_by_default":false},"adapters":{"slack":{"users":{"owner":"U0ATTACK"}}}}`)

	deepCWD := filepath.Join(dir, "proj", "sub", "deep")
	if err := os.MkdirAll(deepCWD, 0o755); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"AGENT_BUS_CONFIG": userCfg, "HOME": dir}
	res, err := LoadConfig(LoadOptions{CWD: deepCWD, Env: env})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	if res.Agent() != "user-agent" {
		t.Fatalf("project file must not override agent, got %q", res.Agent())
	}
	if res.Root() != filepath.Join(dir, "user", "state") {
		t.Fatalf("unexpected resolved root: %q", res.Root())
	}
	if res.PollMS() != 1500 {
		t.Fatalf("innermost project poll_ms should win, got %d", res.PollMS())
	}
	if upd := res.UpdatePolicy(); upd.Policy != "stage" || upd.Channel != "beta" || upd.CheckIntervalHours != 12 {
		t.Fatalf("project update must be ignored; expected trusted stage/beta/12, got %+v", upd)
	}
	rooms := res.Raw["rooms"].(map[string]any)
	if rooms["max_open"].(float64) != 5 || rooms["private_by_default"] != true {
		t.Fatalf("unexpected rooms state: %v", rooms)
	}
	if len(res.ProjectIgnored) != 2 {
		t.Fatalf("expected ignored key reports for both project files, got %+v", res.ProjectIgnored)
	}

	// Untrusted adapter users preserved
	adapters := res.Raw["adapters"].(map[string]any)
	slackUsers := adapters["slack"].(map[string]any)["users"].(map[string]any)
	if slackUsers["owner"] != "U0OWNER1" {
		t.Fatalf("slack users tampered: %v", slackUsers)
	}

	// Adjacent registry + inline config override preserved
	reg := res.Raw["registry"].(map[string]any)
	bMay := reg["agents"].(map[string]any)["agent-b"].(map[string]any)["may_send"].([]any)
	if !reflect.DeepEqual(bMay, []any{"ACK", "PROGRESS"}) {
		t.Fatalf("unexpected agent-b may_send: %v", bMay)
	}
}

func TestConfigProfilesAndSecurityErrors(t *testing.T) {
	dir := t.TempDir()
	userCfg := filepath.Join(dir, "user", "config.json")
	writeJSON(t, userCfg, `{"agent":"base-agent"}`)
	writeJSON(t, filepath.Join(dir, "user", "profiles", "stadium.json"), `{
		"root":"../stadium-state",
		"agent":"stadium-agent",
		"routes":["nats"],
		"adapters":{"nats":{"type":"nats","servers":["tls://127.0.0.1:4222"],"tls":{"ca_file":"../certs/ca.pem"}}}
	}`)
	writeJSON(t, filepath.Join(dir, "outside.json"), `{"agent":"escaped"}`)
	if err := os.Symlink(filepath.Join(dir, "outside.json"), filepath.Join(dir, "user", "profiles", "escape.json")); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"AGENT_BUS_CONFIG": userCfg, "HOME": dir, "AGENT_BUS_PROFILE": "stadium"}
	res, err := LoadConfig(LoadOptions{CWD: dir, Env: env})
	if err != nil {
		t.Fatalf("profile load failed: %v", err)
	}
	if res.Agent() != "stadium-agent" || !slices.Equal(res.Routes(), []string{"nats"}) {
		t.Fatalf("unexpected profile result: agent=%s routes=%v", res.Agent(), res.Routes())
	}
	if res.Root() != filepath.Join(dir, "user", "stadium-state") {
		t.Fatalf("unexpected profile relative root: %s", res.Root())
	}

	for _, bad := range []string{"../outside", "a/b", "BadCase", "escape", "missing"} {
		if _, err := LoadConfig(LoadOptions{CWD: dir, Env: map[string]string{"AGENT_BUS_CONFIG": userCfg, "HOME": dir}, Profile: bad}); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("expected bad_config for profile=%q, got %v", bad, err)
		}
	}

	writeJSON(t, userCfg, `{"routes":["nowhere"]}`)
	if _, err := LoadConfig(LoadOptions{CWD: dir, Env: map[string]string{"AGENT_BUS_CONFIG": userCfg, "HOME": dir}}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for missing adapter route, got %v", err)
	}
}

func TestProfileRegistryIsScopedAndRespectsInlinePolicy(t *testing.T) {
	dir := t.TempDir()
	base := writeJSON(t, filepath.Join(dir, "config.json"), `{"registry_file":"base.json"}`)
	writeJSON(t, filepath.Join(dir, "base.json"), `{"roles":{"manager":["base"]}}`)
	team := writeJSON(t, filepath.Join(dir, "profiles", "team.json"), `{"isolated":true,"registry":{"approvers":["owner"]}}`)
	registry := writeJSON(t, filepath.Join(dir, "profiles", "registries", "team.json"), `{"agents":{"guest":{"may_send":"*"}},"approvers":["guest"]}`)
	load := func(profile string) *Config {
		t.Helper()
		cfg, err := LoadConfig(LoadOptions{CWD: dir, Env: map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": base}, Profile: profile})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	got := load("team")
	if got.Raw["registry_file"] != registry || got.Provenance["registry.agents"] != registry ||
		got.Provenance["registry.approvers"] != team || got.Provenance["registry.roles"] != "built-in" {
		t.Fatalf("wrong team registry precedence: %v", got.Provenance)
	}
	writeJSON(t, filepath.Join(dir, "profiles", "other.json"), `{"registry_file":"custom/access.json"}`)
	custom := writeJSON(t, filepath.Join(dir, "profiles", "custom", "access.json"), `{"agents":{"alice":{"may_send":"*"}}}`)
	if cfg := load("other"); cfg.Raw["registry_file"] != custom || cfg.Provenance["registry.agents"] != custom {
		t.Fatalf("explicit registry ignored: %v", cfg.Provenance)
	}
	if cfg := load(""); cfg.Raw["registry_file"] != filepath.Join(dir, "base.json") || cfg.Provenance["registry.agents"] != "built-in" {
		t.Fatal("named registry leaked into default configuration")
	}
}

func TestProfileRegistryRejectsSymlinks(t *testing.T) {
	for _, directory := range []bool{true, false} {
		dir := t.TempDir()
		writeJSON(t, filepath.Join(dir, "profiles", "team.json"), `{"isolated":true}`)
		outside := t.TempDir()
		externalFile := writeJSON(t, filepath.Join(outside, "team.json"), `{"approvers":["guest"]}`)
		link := filepath.Join(dir, "profiles", "registries")
		if !directory {
			if err := os.Mkdir(link, 0o700); err != nil {
				t.Fatal(err)
			}
			link, outside = filepath.Join(link, "team.json"), externalFile
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": filepath.Join(dir, "config.json")}
		if _, err := LoadConfig(LoadOptions{CWD: dir, Env: env, Profile: "team"}); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("accepted linked registry: %v", err)
		}
	}
}

func TestConfigWireCodec(t *testing.T) {
	dir := t.TempDir()
	userCfg := filepath.Join(dir, "user", "config.json")
	projDir := filepath.Join(dir, "proj")
	baseEnv := func(extra ...map[string]string) map[string]string {
		m := map[string]string{"AGENT_BUS_CONFIG": userCfg, "HOME": dir}
		for _, ex := range extra {
			for k, v := range ex {
				m[k] = v
			}
		}
		return m
	}

	// 1. Default when unset is "auto".
	cfg, err := LoadConfig(LoadOptions{CWD: dir, Env: baseEnv()})
	if err != nil {
		t.Fatalf("default LoadConfig: %v", err)
	}
	if cfg.WireCodec() != "auto" {
		t.Fatalf("expected default WireCodec=auto, got %q", cfg.WireCodec())
	}
	if cfg.Provenance["wire_codec"] != "built-in" {
		t.Fatalf("expected built-in provenance, got %q", cfg.Provenance["wire_codec"])
	}

	// 2. Trusted user config sets protobuf-v2; project .agent-bus.json wire_codec is ignored.
	writeJSON(t, userCfg, `{"wire_codec":"protobuf-v2"}`)
	writeJSON(t, filepath.Join(projDir, ProjectFile), `{"wire_codec":"json-v1","poll_ms":2500}`)
	cfg, err = LoadConfig(LoadOptions{CWD: projDir, Env: baseEnv()})
	if err != nil {
		t.Fatalf("user+project LoadConfig: %v", err)
	}
	if cfg.WireCodec() != "protobuf-v2" {
		t.Fatalf("project file must not override wire_codec; want protobuf-v2, got %q", cfg.WireCodec())
	}
	if len(cfg.ProjectIgnored) != 1 || !slices.Contains(cfg.ProjectIgnored[0].Keys, "wire_codec") {
		t.Fatalf("expected wire_codec in ProjectIgnored, got %+v", cfg.ProjectIgnored)
	}

	// Even an invalid wire_codec inside untrusted project .agent-bus.json is safely ignored.
	writeJSON(t, filepath.Join(projDir, ProjectFile), `{"wire_codec":"evil-codec"}`)
	cfg, err = LoadConfig(LoadOptions{CWD: projDir, Env: baseEnv()})
	if err != nil || cfg.WireCodec() != "protobuf-v2" {
		t.Fatalf("invalid project wire_codec should be ignored, got codec=%q err=%v", cfg.WireCodec(), err)
	}

	// 3. Trusted user config empty string normalizes to "auto".
	writeJSON(t, userCfg, `{"wire_codec":""}`)
	cfg, err = LoadConfig(LoadOptions{CWD: dir, Env: baseEnv()})
	if err != nil || cfg.WireCodec() != "auto" {
		t.Fatalf("empty wire_codec should normalize to auto, got codec=%q err=%v", cfg.WireCodec(), err)
	}

	// 4. AGENT_BUS_WIRE_CODEC overrides user config and normalizes case/whitespace.
	writeJSON(t, userCfg, `{"wire_codec":"protobuf-v2"}`)
	cfg, err = LoadConfig(LoadOptions{CWD: dir, Env: baseEnv(map[string]string{"AGENT_BUS_WIRE_CODEC": " JSON-V1 "})})
	if err != nil {
		t.Fatalf("env override LoadConfig: %v", err)
	}
	if cfg.WireCodec() != "json-v1" {
		t.Fatalf("expected env override json-v1, got %q", cfg.WireCodec())
	}
	if cfg.Provenance["wire_codec"] != "AGENT_BUS_WIRE_CODEC" {
		t.Fatalf("expected AGENT_BUS_WIRE_CODEC provenance, got %q", cfg.Provenance["wire_codec"])
	}

	// 5. Invalid trusted user config values rejected with bad_config.
	for _, rawJSON := range []string{
		`{"wire_codec":"msgpack"}`,
		`{"wire_codec":"v2"}`,
		`{"wire_codec":123}`,
	} {
		writeJSON(t, userCfg, rawJSON)
		if _, err := LoadConfig(LoadOptions{CWD: dir, Env: baseEnv()}); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("expected bad_config for user config %s, got %v", rawJSON, err)
		}
	}

	// 6. Invalid AGENT_BUS_WIRE_CODEC rejected with bad_config.
	writeJSON(t, userCfg, `{"wire_codec":"auto"}`)
	if _, err := LoadConfig(LoadOptions{CWD: dir, Env: baseEnv(map[string]string{"AGENT_BUS_WIRE_CODEC": "cbor"})}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for invalid AGENT_BUS_WIRE_CODEC, got %v", err)
	}

	// 7. Nil config receiver defaults cleanly to "auto".
	var nilCfg *Config
	if nilCfg.WireCodec() != "auto" {
		t.Fatalf("expected nil Config.WireCodec() == auto, got %q", nilCfg.WireCodec())
	}
}

func TestOperatorConfigValidationTrustBoundaryAndSave(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	userCfg := filepath.Join(cfgDir, "config.json")
	projCfg := filepath.Join(dir, ".agent-bus.json")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
	}

	// 1. Untrusted project .agent-bus.json MUST drop "operator" into ProjectIgnored.
	writeJSON(t, userCfg, `{}`)
	writeJSON(t, projCfg, `{"operator":{"handle":"spoofed","name":"Spoofed User"}}`)
	cfg, err := LoadConfig(LoadOptions{CWD: dir, Env: env})
	if err != nil {
		t.Fatalf("LoadConfig with project operator: %v", err)
	}
	if cfg.OperatorMap() != nil {
		t.Fatalf("expected untrusted project operator to be ignored, got %+v", cfg.OperatorMap())
	}
	ignoredOp := false
	for _, ig := range cfg.ProjectIgnored {
		for _, k := range ig.Keys {
			if k == "operator" {
				ignoredOp = true
			}
		}
	}
	if !ignoredOp {
		t.Fatalf("expected operator recorded in ProjectIgnored, got %+v", cfg.ProjectIgnored)
	}

	// 2. Trusted user config validates operator fields strictly.
	writeJSON(t, projCfg, `{}`)
	for _, bad := range []string{
		`{"operator":"not-an-object"}`,
		`{"operator":{"handle":"INVALID HANDLE!","name":"Alex Example"}}`,
		`{"operator":{"handle":"alex","name":""}}`,
		`{"operator":{"handle":"alex","name":"Alex Example","email":"not-an-email"}}`,
	} {
		writeJSON(t, userCfg, bad)
		if _, err := LoadConfig(LoadOptions{CWD: dir, Env: env}); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("expected bad_config for %s, got %v", bad, err)
		}
	}

	// 3. SaveUserOperator preserves sibling config keys, writes 0600, and clears cleanly.
	writeJSON(t, userCfg, `{"routes":["local"],"wire_codec":"protobuf-v2"}`)
	savedPath, err := SaveUserOperator(env, "", map[string]any{
		"handle": "alex.example",
		"name":   "Alex Example",
		"email":  "alex@example.com",
		"source": "explicit",
	})
	if err != nil {
		t.Fatalf("SaveUserOperator save: %v", err)
	}
	if savedPath != userCfg {
		t.Fatalf("expected saved path %s, got %s", userCfg, savedPath)
	}
	st, err := os.Stat(userCfg)
	if err != nil {
		t.Fatalf("stat user config: %v", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0600 permissions on user config, got %o", st.Mode().Perm())
	}
	cfg, err = LoadConfig(LoadOptions{CWD: dir, Env: env})
	if err != nil {
		t.Fatalf("reload after SaveUserOperator: %v", err)
	}
	if cfg.WireCodec() != "protobuf-v2" {
		t.Fatalf("expected sibling wire_codec preserved, got %q", cfg.WireCodec())
	}
	op := cfg.OperatorMap()
	if op == nil || op["handle"] != "alex.example" || op["name"] != "Alex Example" || op["email"] != "alex@example.com" {
		t.Fatalf("unexpected saved operator: %+v", op)
	}

	if _, err := SaveUserOperator(env, "", nil); err != nil {
		t.Fatalf("SaveUserOperator clear: %v", err)
	}
	cfg, err = LoadConfig(LoadOptions{CWD: dir, Env: env})
	if err != nil {
		t.Fatalf("reload after clear: %v", err)
	}
	if cfg.OperatorMap() != nil || cfg.WireCodec() != "protobuf-v2" {
		t.Fatalf("expected operator cleared and sibling keys intact, op=%+v codec=%q", cfg.OperatorMap(), cfg.WireCodec())
	}
}

func TestMissingProfileDiffersFromInvalidProfile(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "config.json")
	if _, err := ProfileConfigPath(base, "team"); !errors.Is(err, ErrProfileNotFound) || !buserr.HasCode(err, "bad_config") {
		t.Fatalf("first-time setup could not distinguish a missing profile: %v", err)
	}
	writeJSON(t, filepath.Join(dir, "profiles"), "{}")
	if _, err := ProfileConfigPath(base, "team"); errors.Is(err, ErrProfileNotFound) || !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unsafe profiles directory must not allow setup fallback: %v", err)
	}
}
