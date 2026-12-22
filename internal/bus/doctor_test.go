package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

func writeTestJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func setupDoctorEnv(t *testing.T, cfgMap map[string]any) (cwd, home, root string, env map[string]string) {
	t.Helper()
	tmp := t.TempDir()
	home = filepath.Join(tmp, "fakehome")
	cwd = filepath.Join(tmp, "repo")
	root = filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	cfgFile := filepath.Join(cfgDir, "config.json")

	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	if cfgMap == nil {
		cfgMap = map[string]any{}
	}
	if _, ok := cfgMap["agent"]; !ok {
		cfgMap["agent"] = "agent-alpha"
	}
	if _, ok := cfgMap["root"]; !ok {
		cfgMap["root"] = root
	}
	if _, ok := cfgMap["routes"]; !ok {
		cfgMap["routes"] = []string{"local"}
	}
	if _, ok := cfgMap["adapters"]; !ok {
		cfgMap["adapters"] = map[string]any{
			"local": map[string]any{"type": "local"},
		}
	}
	writeTestJSON(t, cfgFile, cfgMap)

	env = map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":     cfgFile,
		"AGENT_BUS_ROOT":       root,
		"AGENT_BUS_AGENT":      "agent-alpha",
		"AGENT_BUS_HOST":       "cli",
		"AGENT_BUS_SESSION_ID": "doctor-test-session",
	}
	return cwd, home, root, env
}

func findCheck(rep *DoctorReport, id string) (DoctorCheck, bool) {
	for _, c := range rep.Checks {
		if c.ID == id {
			return c, true
		}
	}
	return DoctorCheck{}, false
}

func findHarness(list []HarnessInfo, name string) (HarnessInfo, bool) {
	for _, h := range list {
		if h.Name == name {
			return h, true
		}
	}
	return HarnessInfo{}, false
}

func stubDoctorHooks(t *testing.T, procs []processEntry, aliveFn func(int) bool) {
	t.Helper()
	origList := listProcessesFn
	origAlive := isPIDAliveFn
	t.Cleanup(func() {
		listProcessesFn = origList
		isPIDAliveFn = origAlive
	})
	listProcessesFn = func(_ context.Context) ([]processEntry, error) {
		return procs, nil
	}
	if aliveFn != nil {
		isPIDAliveFn = aliveFn
	}
}

func TestDetectInstalledHarnesses_EmptyHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	got := DetectInstalledHarnesses(map[string]string{"HOME": home})
	if got == nil {
		t.Fatal("expected non-nil slice for empty home")
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 harnesses in empty home, got %+v", got)
	}
}

func TestDetectInstalledHarnesses_AllHarnesses(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	env := map[string]string{"HOME": home}

	// 1. Claude: enabled in settings.json + installed_plugins.json + 3 cached versions.
	claudeDir := filepath.Join(home, ".claude")
	writeTestJSON(t, filepath.Join(claudeDir, "settings.json"), map[string]any{
		"enabledPlugins": map[string]any{
			"agent-bus@example-mkt": true,
		},
	})
	writeTestJSON(t, filepath.Join(claudeDir, "plugins", "installed_plugins.json"), map[string]any{
		"version": 2,
		"plugins": map[string]any{
			"agent-bus@example-mkt": []any{
				map[string]any{"version": "2.2.1", "scope": "user"},
			},
		},
	})
	for _, ver := range []string{"0.5.0", "2.0.0", "2.2.1"} {
		if err := os.MkdirAll(filepath.Join(claudeDir, "plugins", "cache", "example-mkt", "agent-bus", ver), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Codex: configured via config.toml.
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tomlContent := "# Codex settings\n[mcp_servers.agent-bus]\ncommand = \"agent-bus\"\nargs = [\"mcp\"]\n"
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(tomlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Antigravity: installed with empty mcp_config.json and no plugin -> unconfigured warning.
	agyDir := filepath.Join(home, ".gemini", "antigravity")
	writeTestJSON(t, filepath.Join(agyDir, "mcp_config.json"), map[string]any{
		"mcpServers": map[string]any{},
	})

	// 4. Cursor: installed and configured via mcp.json.
	cursorDir := filepath.Join(home, ".cursor")
	writeTestJSON(t, filepath.Join(cursorDir, "mcp.json"), map[string]any{
		"mcpServers": map[string]any{
			"agent-bus": map[string]any{"command": "agent-bus", "args": []string{"mcp"}},
		},
	})

	// 5. OpenCode: installed but unconfigured (empty opencode.json).
	opencodeDir := filepath.Join(home, ".opencode")
	writeTestJSON(t, filepath.Join(opencodeDir, "opencode.json"), map[string]any{"mcp": map[string]any{}})

	got := DetectInstalledHarnesses(env)
	if len(got) != 5 {
		t.Fatalf("expected 5 harnesses, got %d: %+v", len(got), got)
	}

	claude, ok := findHarness(got, "claude")
	if !ok || !claude.Installed || !claude.Configured {
		t.Fatalf("expected claude configured, got %+v", claude)
	}
	if claude.InstalledVersion != "2.2.1" || claude.CachedPluginCount != 3 {
		t.Fatalf("expected claude version=2.2.1 cached=3, got %+v", claude)
	}
	if !strings.Contains(claude.Details, "3 cached plugin dirs") {
		t.Fatalf("expected claude details to report cached plugin count, got %q", claude.Details)
	}

	codex, ok := findHarness(got, "codex")
	if !ok || !codex.Installed || !codex.Configured {
		t.Fatalf("expected codex configured, got %+v", codex)
	}

	agy, ok := findHarness(got, "antigravity")
	if !ok || !agy.Installed || agy.Configured {
		t.Fatalf("expected antigravity installed & unconfigured, got %+v", agy)
	}
	if !strings.Contains(agy.Fix, "mcp_config.json") {
		t.Fatalf("expected antigravity fix to reference mcp_config.json, got %q", agy.Fix)
	}

	cursor, ok := findHarness(got, "cursor")
	if !ok || !cursor.Installed || !cursor.Configured {
		t.Fatalf("expected cursor configured, got %+v", cursor)
	}

	oc, ok := findHarness(got, "opencode")
	if !ok || !oc.Installed || oc.Configured {
		t.Fatalf("expected opencode installed & unconfigured, got %+v", oc)
	}

	// Now wire Antigravity mcp_config.json and verify it flips to configured.
	writeTestJSON(t, filepath.Join(agyDir, "mcp_config.json"), map[string]any{
		"mcpServers": map[string]any{
			"agent-bus": map[string]any{"command": "agent-bus", "args": []string{"mcp"}},
		},
	})
	got2 := DetectInstalledHarnesses(env)
	agy2, _ := findHarness(got2, "antigravity")
	if !agy2.Configured {
		t.Fatalf("expected antigravity configured after adding mcp_config.json entry, got %+v", agy2)
	}
}

func TestDetectInstalledHarnesses_EnvOverridesAndDisabledEntries(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "empty-home")
	claudeCustom := filepath.Join(tmp, "custom-claude")
	codexCustom := filepath.Join(tmp, "custom-codex")
	geminiCustom := filepath.Join(tmp, "custom-gemini", "config")

	// Claude explicitly disabled in settings.json -> not configured.
	writeTestJSON(t, filepath.Join(claudeCustom, "settings.json"), map[string]any{
		"enabledPlugins": map[string]any{"agent-bus@mkt": false},
	})
	// Codex has commented-out agent-bus and a disabled section -> not configured.
	if err := os.MkdirAll(codexCustom, 0o755); err != nil {
		t.Fatal(err)
	}
	codexDisabled := "# [mcp_servers.agent-bus]\n[mcp_servers.agent-bus]\nenabled = false\n"
	if err := os.WriteFile(filepath.Join(codexCustom, "config.toml"), []byte(codexDisabled), 0o600); err != nil {
		t.Fatal(err)
	}
	// Antigravity configured via GEMINI_CONFIG_DIR/plugins/agent-bus.
	writeTestJSON(t, filepath.Join(geminiCustom, "plugins", "agent-bus", "package.json"), map[string]any{
		"name":    "agent-bus",
		"version": "2.2.1",
	})

	env := map[string]string{
		"HOME":              home,
		"CLAUDE_CONFIG_DIR": claudeCustom,
		"CODEX_HOME":        codexCustom,
		"GEMINI_CONFIG_DIR": geminiCustom,
	}
	got := DetectInstalledHarnesses(env)
	if len(got) != 3 {
		t.Fatalf("expected 3 harnesses via env overrides, got %+v", got)
	}
	if h, _ := findHarness(got, "claude"); h.Configured {
		t.Fatalf("expected disabled claude to report configured=false, got %+v", h)
	}
	if h, _ := findHarness(got, "codex"); h.Configured {
		t.Fatalf("expected disabled codex to report configured=false, got %+v", h)
	}
	if h, _ := findHarness(got, "antigravity"); !h.Configured || h.InstalledVersion != "2.2.1" {
		t.Fatalf("expected antigravity configured via GEMINI_CONFIG_DIR plugin, got %+v", h)
	}
}

func TestDetectStaleProcesses_ClassificationScrubbingAndExclusions(t *testing.T) {
	// Assemble synthetic secret dynamically so repo hygiene scanner never sees a literal token.
	fakeSlackTok := "xox" + "b-123456789012-abcdef123456"
	selfPID := os.Getpid()

	stubDoctorHooks(t, []processEntry{
		// Excluded: current PID
		{PID: selfPID, Command: "node /tmp/cache/mkt/agent-bus/0.5.0/scripts/agent-bus watch --auto-receipt"},
		// Excluded: test runners & inspectors
		{PID: 1001, Command: "node --test test/doctor.test.mjs"},
		{PID: 1002, Command: "go test -v ./internal/bus/..."},
		{PID: 1003, Command: "grep agent-bus watch"},
		// Excluded: healthy current v2.2.1 MCP launcher & Go MCP binary
		{PID: 1004, Command: "node /tmp/cache/mkt/agent-bus/2.2.1/scripts/mcp-launch.mjs"},
		{PID: 1005, Command: "/usr/local/bin/agent-bus mcp"},
		// Detected 1: legacy Node watch daemon with a secret on cmdline
		{PID: 2001, Command: "node /tmp/old/bin/agent-bus.mjs watch --auto-receipt --tok " + fakeSlackTok},
		// Detected 2: legacy Node v0.5.0 watcher
		{PID: 2002, Command: "node /tmp/cache/mkt/agent-bus/0.5.0/scripts/agent-bus watch --auto-receipt"},
		// Detected 3: older v0.5.0 Go MCP binary
		{PID: 2003, Command: "/tmp/cache/mkt/agent-bus/0.5.0/bin/agent-bus mcp"},
		// Detected 4: older v2.0.0 MCP launcher shim
		{PID: 2004, Command: "node /tmp/cache/mkt/agent-bus/2.0.0/scripts/mcp-launch.mjs"},
		// Detected 5: older v1.4.0 service daemon
		{PID: 2005, Command: "/tmp/cache/mkt/agent-bus/1.4.0/bin/agent-bus service run"},
	}, nil)

	stale := DetectStaleProcesses(map[string]string{}, "2.2.1")
	if len(stale) != 5 {
		t.Fatalf("expected 5 stale processes, got %d: %+v", len(stale), stale)
	}

	byPID := map[int]StaleProcess{}
	for _, s := range stale {
		byPID[s.PID] = s
		if strings.Contains(s.Summary, fakeSlackTok) || strings.Contains(s.Fix, fakeSlackTok) {
			t.Fatalf("secret leaked in stale process output: %+v", s)
		}
	}
	if byPID[2001].Kind != "legacy_node" || !strings.Contains(byPID[2001].Summary, "[redacted:slack-token]") {
		t.Fatalf("expected pid 2001 legacy_node with scrubbed secret, got %+v", byPID[2001])
	}
	if byPID[2002].Kind != "legacy_node" || !strings.Contains(byPID[2002].Summary, "v0.5.0") {
		t.Fatalf("expected pid 2002 legacy_node v0.5.0, got %+v", byPID[2002])
	}
	if byPID[2003].Kind != "stale_version_mcp" || !strings.Contains(byPID[2003].Summary, "v0.5.0") {
		t.Fatalf("expected pid 2003 stale_version_mcp v0.5.0, got %+v", byPID[2003])
	}
	if byPID[2004].Kind != "stale_version_mcp" || !strings.Contains(byPID[2004].Summary, "v2.0.0") {
		t.Fatalf("expected pid 2004 stale_version_mcp v2.0.0, got %+v", byPID[2004])
	}
	if byPID[2005].Kind != "stale_version_service" || !strings.Contains(byPID[2005].Fix, "agent-bus service restart") {
		t.Fatalf("expected pid 2005 stale_version_service with restart fix, got %+v", byPID[2005])
	}

	// Skip flag bypasses process inspection entirely.
	called := false
	listProcessesFn = func(_ context.Context) ([]processEntry, error) {
		called = true
		return nil, nil
	}
	if got := DetectStaleProcesses(map[string]string{"AGENT_BUS_DOCTOR_SKIP_PROCS": "1"}, "2.2.1"); len(got) != 0 || called {
		t.Fatalf("expected AGENT_BUS_DOCTOR_SKIP_PROCS=1 to skip ps call, got=%+v called=%v", got, called)
	}
}

func TestRunDoctor_OnboardingFallbackAndServiceHealth(t *testing.T) {
	stubDoctorHooks(t, nil, func(pid int) bool { return false })
	cwd, _, root, env := setupDoctorEnv(t, nil)

	writeTestJSON(t, filepath.Join(root, "onboarding.json"), map[string]any{
		"version":         "2.2.1",
		"wire_version":    "2",
		"mode":            "local",
		"fallback_reason": "embedded NATS service did not become healthy before timeout",
		"completed_at":    "2026-01-01T00:00:00Z",
	})
	writeTestJSON(t, filepath.Join(root, "service.json"), map[string]any{
		"installed":  true,
		"running":    true,
		"healthy":    false,
		"pid":        424242,
		"last_error": "embedded NATS bind failed: address already in use",
	})

	rep := RunDoctor(context.Background(), DoctorOptions{
		CWD:     cwd,
		Env:     env,
		Offline: false,
	})
	if rep.Fail != 0 || rep.Exit != errors.CLIExitPartial {
		t.Fatalf("expected warnings-only partial exit, got fail=%d warn=%d exit=%d checks=%+v", rep.Fail, rep.Warn, rep.Exit, rep.Checks)
	}

	fb, ok := findCheck(rep, "onboarding.fallback")
	if !ok || fb.Level != "warn" {
		t.Fatalf("expected onboarding.fallback warn check, got %+v", rep.Checks)
	}
	if !strings.Contains(fb.Text, "embedded NATS service did not become healthy before timeout") {
		t.Fatalf("expected fallback_reason in check text, got %q", fb.Text)
	}
	if !strings.Contains(fb.Fix, "agent-bus setup --mode service") || !strings.Contains(fb.Fix, "--external-nats") {
		t.Fatalf("expected setup repair guidance in fix, got %q", fb.Fix)
	}

	sh, ok := findCheck(rep, "service.health")
	if !ok || sh.Level != "warn" {
		t.Fatalf("expected service.health warn check, got %+v", rep.Checks)
	}
	if !strings.Contains(sh.Text, "embedded NATS bind failed: address already in use") || !strings.Contains(sh.Text, "stale PID") {
		t.Fatalf("expected last_error and stale PID in service.health text, got %q", sh.Text)
	}
	if !strings.Contains(sh.Fix, "agent-bus service status") || !strings.Contains(sh.Fix, "agent-bus service logs") || !strings.Contains(sh.Fix, "agent-bus service uninstall") {
		t.Fatalf("expected service status/logs/uninstall in fix, got %q", sh.Fix)
	}

	// Healthy service.json with live PID and no last_error should not emit service.health warn.
	isPIDAliveFn = func(pid int) bool { return pid == 424242 }
	writeTestJSON(t, filepath.Join(root, "service.json"), map[string]any{
		"installed": true,
		"running":   true,
		"healthy":   true,
		"pid":       424242,
	})
	repHealthy := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: false})
	if c, found := findCheck(repHealthy, "service.health"); found {
		t.Fatalf("expected no service.health check for healthy service, got %+v", c)
	}
}

func TestDoctorDetectsLeftoverEmbeddedService(t *testing.T) {
	stubDoctorHooks(t, nil, func(int) bool { return true })
	cwd, _, root, env := setupDoctorEnv(t, nil)
	type descriptor struct {
		Mode      string `json:"mode"`
		Installed bool   `json:"installed"`
		Running   bool   `json:"running"`
		Healthy   bool   `json:"healthy"`
	}
	for _, tc := range []struct {
		setup   string
		service descriptor
		warn    bool
	}{
		{"external", descriptor{"embedded", true, false, false}, true},
		{"external", descriptor{"embedded", false, true, true}, true},
		{"external", descriptor{"embedded", false, false, false}, false},
		{"external", descriptor{"external", true, true, true}, false},
		{"service", descriptor{"embedded", true, true, true}, false},
	} {
		writeTestJSON(t, filepath.Join(root, "onboarding.json"), descriptor{Mode: tc.setup})
		writeTestJSON(t, filepath.Join(root, "service.json"), tc.service)
		report := RunDoctor(t.Context(), DoctorOptions{CWD: cwd, Env: env, Offline: true})
		row, found := findCheck(report, "service.mode")
		if found != tc.warn || found && row.Level != "warn" {
			t.Errorf("unexpected service warning for %+v", tc)
		}
	}
}

func TestRunDoctor_EnrolledCredentialHintsAndInactiveAdapter(t *testing.T) {
	stubDoctorHooks(t, nil, nil)

	t.Run("active routed slack adapter with enrolled grant fails with enroll exec hint", func(t *testing.T) {
		cwd, _, root, env := setupDoctorEnv(t, map[string]any{
			"routes": []string{"local", "slack"},
			"adapters": map[string]any{
				"local": map[string]any{"type": "local"},
				"slack": map[string]any{"type": "slack", "channel": "agent-bus"},
			},
		})
		// Simulate accepted enrollment (the exact read-only marker written on macOS Keychain enrollment).
		usedGrant := filepath.Join(root, "state", "enroll", "used", "agent-alpha", "grant-001")
		if err := os.MkdirAll(filepath.Dir(usedGrant), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(usedGrant, []byte("2026-01-01T00:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rep := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: false})
		if rep.Fail == 0 || rep.Exit != errors.CLIExitError {
			t.Fatalf("expected fail exit for active unhealthy slack route, got %+v", rep)
		}
		sc, ok := findCheck(rep, "adapter.slack")
		if !ok || sc.Level != "fail" {
			t.Fatalf("expected adapter.slack fail, got %+v", sc)
		}
		if !strings.Contains(sc.Fix, "agent-bus enroll exec -- agent-bus doctor") || !strings.Contains(sc.Fix, "SLACK_BOT_TOKEN") {
			t.Fatalf("expected enroll exec hint with SLACK_BOT_TOKEN, got %q", sc.Fix)
		}
	})

	t.Run("inactive non-routed slack adapter with file credential store downgrades to warn", func(t *testing.T) {
		cwd, _, _, env := setupDoctorEnv(t, map[string]any{
			"routes": []string{"local"},
			"adapters": map[string]any{
				"local": map[string]any{"type": "local"},
				"slack": map[string]any{"type": "slack", "channel": "agent-bus"},
			},
		})
		credDir := filepath.Join(t.TempDir(), "creds")
		env["AGENT_BUS_CREDENTIAL_DIR"] = credDir
		slackCredFile := filepath.Join(credDir, "slack", "SLACK_BOT_TOKEN")
		if err := os.MkdirAll(filepath.Dir(slackCredFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(slackCredFile, []byte("placeholder-cred-value"), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		hasCreds, src := HasEnrolledAdapterCreds(cfg, env, "slack")
		if !hasCreds || !strings.Contains(src, "credential store") {
			t.Fatalf("expected HasEnrolledAdapterCreds=true from file store, got %v %q", hasCreds, src)
		}

		rep := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: false})
		if rep.Fail != 0 || rep.Exit != errors.CLIExitPartial {
			t.Fatalf("expected non-routed slack adapter to warn rather than fail, got fail=%d exit=%d checks=%+v", rep.Fail, rep.Exit, rep.Checks)
		}
		sc, ok := findCheck(rep, "adapter.slack")
		if !ok || sc.Level != "warn" {
			t.Fatalf("expected adapter.slack warn, got %+v", sc)
		}
		if !strings.Contains(sc.Text, "inactive adapter") || !strings.Contains(sc.Fix, "agent-bus enroll exec -- agent-bus doctor") {
			t.Fatalf("unexpected inactive adapter.slack check: %+v", sc)
		}
	})

	t.Run("holders.json metadata detects enrolled NATS credentials without touching keychain", func(t *testing.T) {
		cwd, _, root, env := setupDoctorEnv(t, map[string]any{
			"routes": []string{"local"},
			"adapters": map[string]any{
				"local": map[string]any{"type": "local"},
				"nats": map[string]any{
					"type":      "nats",
					"servers":   []string{"nats://127.0.0.1:1"},
					"token_env": "CUSTOM_NATS_TOKEN",
				},
			},
		})
		writeTestJSON(t, filepath.Join(root, "state", "enroll", "holders.json"), map[string]any{
			"agent-alpha": map[string]any{
				"adapters": map[string]any{
					"nats": map[string]any{"cred" + "entials": []string{"AGENT_BUS_NATS_PASSWORD"}},
				},
			},
		})
		cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		hasCreds, _ := HasEnrolledAdapterCreds(cfg, env, "nats")
		if !hasCreds {
			t.Fatal("expected HasEnrolledAdapterCreds=true from holders.json")
		}

		level, _, fix := diagnoseAdapterFailure(cfg, env, "nats", nil, "authorization violation", true)
		if level != "fail" || !strings.Contains(fix, "CUSTOM_NATS_TOKEN") || !strings.Contains(fix, "agent-bus enroll exec -- agent-bus doctor") {
			t.Fatalf("unexpected diagnoseAdapterFailure for NATS: level=%s fix=%q", level, fix)
		}
	})
}

func TestRunDoctor_HarnessesAndStaleProcessesOnlineVsOffline(t *testing.T) {
	stubDoctorHooks(t, []processEntry{
		{PID: 3001, Command: "node /tmp/cache/mkt/agent-bus/0.5.0/scripts/agent-bus watch --auto-receipt"},
		{PID: 3002, Command: "/tmp/cache/mkt/agent-bus/0.5.0/bin/agent-bus mcp"},
	}, nil)

	cwd, home, _, env := setupDoctorEnv(t, nil)

	// Installed harnesses: Claude (configured), Codex (configured), Antigravity (installed, empty mcp_config.json).
	writeTestJSON(t, filepath.Join(home, ".claude", "settings.json"), map[string]any{
		"enabledPlugins": map[string]any{"agent-bus@mkt": true},
	})
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("[mcp_servers.agent-bus]\ncommand = \"agent-bus\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestJSON(t, filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), map[string]any{
		"mcpServers": map[string]any{},
	})

	// Online mode reports harnesses and stale processes.
	online := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: false})
	if online.Fail != 0 || online.Exit != errors.CLIExitPartial {
		t.Fatalf("expected warnings-only partial exit online, got fail=%d warn=%d exit=%d", online.Fail, online.Warn, online.Exit)
	}
	if len(online.Harnesses) != 3 {
		t.Fatalf("expected 3 detected harnesses, got %+v", online.Harnesses)
	}
	if len(online.StaleProcesses) != 2 {
		t.Fatalf("expected 2 stale processes, got %+v", online.StaleProcesses)
	}
	if c, ok := findCheck(online, "harness.claude"); !ok || c.Level != "ok" {
		t.Fatalf("expected harness.claude ok, got %+v", c)
	}
	if c, ok := findCheck(online, "harness.codex"); !ok || c.Level != "ok" {
		t.Fatalf("expected harness.codex ok, got %+v", c)
	}
	if c, ok := findCheck(online, "harness.antigravity"); !ok || c.Level != "warn" || !strings.Contains(c.Fix, "mcp_config.json") {
		t.Fatalf("expected harness.antigravity warn with mcp_config.json fix, got %+v", c)
	}
	if _, found := findCheck(online, "harness.cursor"); found {
		t.Fatal("did not expect harness.cursor when cursor is not installed")
	}
	if _, found := findCheck(online, "harness.opencode"); found {
		t.Fatal("did not expect harness.opencode when opencode is not installed")
	}
	if c, ok := findCheck(online, "runtime.processes"); !ok || c.Level != "warn" || !strings.Contains(c.Text, "3001") || !strings.Contains(c.Text, "3002") {
		t.Fatalf("expected runtime.processes warn listing pids 3001 and 3002, got %+v", c)
	}
	rendered := FormatReport(online)
	if !strings.Contains(rendered, "harness.antigravity") || !strings.Contains(rendered, "runtime.processes") {
		t.Fatalf("expected FormatReport to include harness and process warnings, got:\n%s", rendered)
	}

	// Offline mode stays completely free of host harness and process noise.
	offline := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: true})
	if offline.Exit != errors.CLIExitOK || offline.Warn != 0 || offline.Fail != 0 {
		t.Fatalf("expected clean offline doctor exit=0 warn=0 fail=0, got %+v", offline)
	}
	if len(offline.Harnesses) != 0 || len(offline.StaleProcesses) != 0 {
		t.Fatalf("expected no harnesses/stale_processes in offline report, got harnesses=%+v procs=%+v", offline.Harnesses, offline.StaleProcesses)
	}
	for _, c := range offline.Checks {
		if strings.HasPrefix(c.ID, "harness.") || c.ID == "runtime.processes" {
			t.Fatalf("offline doctor must not emit host check %q", c.ID)
		}
	}
}

func TestRunDoctor_OfflineNeverConnectsToNATS(t *testing.T) {
	stubDoctorHooks(t, nil, nil)
	cwd, _, _, env := setupDoctorEnv(t, map[string]any{
		"routes": []string{"nats"},
		"directory": map[string]any{
			"type":      "nats",
			"servers":   []string{"nats://127.0.0.1:1"},
			"token_env": "MISSING_OFFLINE_DOCTOR_TOKEN",
		},
		"mailbox": map[string]any{
			"type":      "nats",
			"servers":   []string{"nats://127.0.0.1:1"},
			"token_env": "MISSING_OFFLINE_DOCTOR_TOKEN",
		},
		"protocol": map[string]any{
			"store":     "nats",
			"servers":   []string{"nats://127.0.0.1:1"},
			"token_env": "MISSING_OFFLINE_DOCTOR_TOKEN",
		},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{"nats://127.0.0.1:1"},
				"token_env": "MISSING_OFFLINE_DOCTOR_TOKEN",
			},
		},
	})

	// Online doctor must report bus.open failure against the unreachable/unauthenticated NATS endpoint.
	online := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: false})
	if online.Fail == 0 || online.Exit != errors.CLIExitError {
		t.Fatalf("expected online doctor failure against unreachable NATS, got %+v", online)
	}
	if _, ok := findCheck(online, "bus.open"); !ok {
		t.Fatalf("expected bus.open failure online, got %+v", online.Checks)
	}

	// Offline doctor (used by `agent-bus update apply` preflight) must never dial NATS or fail on missing tokens.
	offline := RunDoctor(context.Background(), DoctorOptions{CWD: cwd, Env: env, Offline: true, Read: true})
	if offline.Fail != 0 || offline.Exit != errors.CLIExitOK {
		t.Fatalf("expected offline doctor exit=0 fail=0 even with unauthenticated NATS config, got %+v", offline)
	}
	if c, ok := findCheck(offline, "adapters.offline"); !ok || c.Level != "ok" {
		t.Fatalf("expected adapters.offline ok check, got %+v", offline.Checks)
	}
	if _, ok := findCheck(offline, "bus.open"); ok {
		t.Fatalf("offline doctor must not fail bus.open: %+v", offline.Checks)
	}
}

func TestIsLinuxProcStatDead(t *testing.T) {
	cases := []struct {
		stat string
		dead bool
	}{
		{"358 (agent-bus) Z 1 358 358 0 -1", true},
		{"412 (agent-bus (1)) Z 1 412 412 0 -1", true},
		{"413 (agent-bus) X 1 413 413 0 -1", true},
		{"414 (agent-bus) x 1 414 414 0 -1", true},
		{"415 (agent-bus) S 1 415 415 0 -1", false},
		{"416 (agent-bus) R 1 416 416 0 -1", false},
		{"malformed", false},
	}
	for _, tc := range cases {
		if got := isLinuxProcStatDead(tc.stat); got != tc.dead {
			t.Fatalf("isLinuxProcStatDead(%q) = %v, want %v", tc.stat, got, tc.dead)
		}
	}
}

func TestDoctorUsesIsolatedDiscoveryProviderAndReportsLocalWiring(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "HARNESS_SPI_HOME": filepath.Join(home, "spi")}
	cursorConfig := filepath.Join(home, "custom-editor", "mcp.json")
	writeTestJSON(t, cursorConfig, map[string]any{
		"mcpServers": map[string]any{"relay": map[string]string{"command": "agent-bus"}},
	})
	writeTestJSON(t, filepath.Join(home, ".opencode", "opencode.json"), map[string]string{"unrelated": "built-in only"})
	provider := spi.ProviderDescriptor{
		SPIVersion: spi.SPIVersion, Contract: spi.ContractHarnessDiscovery, ContractVersion: "1.0.0",
		ID: "fixture-discovery", Name: "Fixture Discovery", Version: "1.0.0",
		Transport: "static", Features: []string{"detect", "resolve-homes"},
		Static: json.RawMessage(`{"detect":{
			"detectedIds":["cursor","cursor"," ","unknown"],
			"harnesses":{
				"cursor":{"detected":true,"configDir":"~/custom-editor","binaryVersion":"1.4.2"},
				"unknown":{"detected":true,"configDir":"~/uninstalled","version":"2.1.0"},
				"ignored":{"detected":false,"configDir":"~/not-installed"}
			}
		}}`),
	}
	if _, err := spi.RegisterProvider(provider, env); err != nil {
		t.Fatal(err)
	}
	harnesses := DetectInstalledHarnessesWithContext(t.Context(), env)
	if len(harnesses) != 2 || harnesses[0].Name != "cursor" || harnesses[1].Name != "unknown" {
		t.Fatalf("discovery did not deduplicate or filter its results: %+v", harnesses)
	}
	editor, unknown := harnesses[0], harnesses[1]
	if !editor.Installed || !editor.Configured || editor.ConfigPath != cursorConfig || editor.InstalledVersion != "1.4.2" {
		t.Fatalf("provider-selected editor did not retain local wiring: %+v", editor)
	}
	if !unknown.Installed || unknown.Configured || unknown.ConfigPath != filepath.Join(home, "uninstalled") ||
		unknown.InstalledVersion != "2.1.0" || !strings.Contains(unknown.Details, provider.ID) {
		t.Fatalf("unknown discovered harness did not use provider metadata: %+v", unknown)
	}
	if env["CURSOR_CONFIG_DIR"] != "" {
		t.Fatal("discovery altered its caller's environment")
	}
	if err := spi.WriteJSONAtomic(spi.BindingsPath(env), spi.BindingsFile{
		SPIVersion: spi.SPIVersion, Contracts: map[string]spi.ContractBinding{
			spi.ContractHarnessDiscovery: {Provider: "builtin"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	builtin := DetectInstalledHarnessesWithContext(t.Context(), env)
	if len(builtin) != 1 || builtin[0].Name != "opencode" || !builtin[0].Installed || builtin[0].Configured || builtin[0].Fix == "" {
		t.Fatalf("explicit builtin directive did not restore local discovery: %+v", builtin)
	}
}

func TestDoctorCredentialEvidenceIgnoresTemporaryFilesAndRecognizesEnrollmentMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		file string
		data any
		want string
	}{
		{name: "empty metadata", file: "state/enroll/holders.json", data: struct{}{}},
		{name: "other adapter", file: "state/enroll/holders.json", data: map[string]any{
			"agent-alpha": map[string]any{"adapters": map[string]bool{"local": true}},
		}},
		{name: "adapter holder", file: "state/enroll/holders.json", data: map[string]any{
			"agent-alpha": map[string]any{"adapters": map[string]bool{"nats": true}},
		}, want: "enroll holders metadata"},
		{name: "another registered holder", file: "state/enroll/holders.json", data: map[string]any{
			"agent-other": map[string]any{"adapters": map[string]bool{"nats": true}},
		}, want: "enroll holders metadata"},
		{name: "other grant", file: "state/enroll/used/agent-other/grant", data: struct{}{}, want: "enrolled grant record"},
		{name: "pending transaction", file: "state/enroll/transactions/agent-alpha.json", data: struct{}{}, want: "enrollment transaction metadata"},
		{name: "legacy registration", file: "state/enroll.json", data: map[string]any{
			"adapters": map[string]bool{"nats": true},
		}, want: "enroll.json metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, _, root, env := setupDoctorEnv(t, nil)
			env["AGENT_BUS_CREDENTIAL_DIR"] = t.TempDir()
			credentialDir := filepath.Join(env["AGENT_BUS_CREDENTIAL_DIR"], "nats")
			writeTestJSON(t, filepath.Join(credentialDir, ".ignored"), struct{}{})
			writeTestJSON(t, filepath.Join(credentialDir, "unfinished.tmp"), struct{}{})
			if err := os.WriteFile(filepath.Join(credentialDir, "empty"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			writeTestJSON(t, filepath.Join(root, filepath.FromSlash(tc.file)), tc.data)
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env})
			if err != nil {
				t.Fatal(err)
			}
			found, source := HasEnrolledAdapterCreds(cfg, env, "nats")
			if found != (tc.want != "") || source != tc.want {
				t.Fatalf("credential hint source=%q found=%t, expected %q", source, found, tc.want)
			}
		})
	}
}

func TestDoctorAdapterFailureUsesConfiguredEnvironmentAndEnrollmentEvidence(t *testing.T) {
	cwd, _, root, env := setupDoctorEnv(t, map[string]any{
		"adapters": map[string]any{"nats": map[string]string{
			"type": "nats", "token_env": "FIXTURE_LOGIN", "user_env": "FIXTURE_LOGIN",
			"password_env": "FIXTURE_ACCESS",
		}},
	})
	env["AGENT_BUS_CREDENTIAL_DIR"] = t.TempDir()
	env["FIXTURE_ACCESS"] = "demo"
	cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	level, text, fix := diagnoseAdapterFailure(cfg, env, "nats", nil, "authentication failed", false)
	if level != "warn" || !strings.Contains(text, "inactive adapter") ||
		!strings.Contains(fix, "FIXTURE_LOGIN is not set") || strings.Contains(fix, "FIXTURE_ACCESS") {
		t.Fatalf("unexpected missing-variable diagnostic: %q %q %q", level, text, fix)
	}

	writeTestJSON(t, filepath.Join(root, "state", "enroll.json"), map[string]any{"adapters": map[string]bool{"nats": true}})
	level, _, fix = diagnoseAdapterFailure(cfg, env, "nats", nil, "authentication failed", true)
	if level != "fail" || !strings.Contains(fix, "credential is stored") || !strings.Contains(fix, "export FIXTURE_LOGIN") {
		t.Fatalf("missing variable should reference the existing enrollment: %q %q", level, fix)
	}
	env["FIXTURE_LOGIN"] = "demo"
	_, _, fix = diagnoseAdapterFailure(cfg, env, "nats", nil, "authentication failed", true)
	if !strings.Contains(fix, "enroll exec") || strings.Contains(fix, "export ") {
		t.Fatalf("authentication error with no missing variables reported the wrong remediation: %q", fix)
	}
	_, _, fix = diagnoseAdapterFailure(cfg, env, "nats", nil, "connection refused", true)
	if fix != "check adapter connectivity/credentials" {
		t.Fatalf("connection failure should report a connectivity check: %q", fix)
	}
}

func TestDoctorHarnessDiscoveryUsesCachedPluginsAndConfigOverrides(t *testing.T) {
	for _, tc := range []struct {
		name, envKey, mcpFile string
		detect                func(map[string]string, string) (HarnessInfo, bool)
	}{
		{"cursor", "CURSOR_CONFIG_DIR", "mcp.json", detectCursorHarness},
		{"opencode", "OPENCODE_CONFIG_DIR", "mcp.json", detectOpenCodeHarness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			override := filepath.Join(home, "override")
			env := map[string]string{tc.envKey: override}
			if _, found := tc.detect(env, home); found {
				t.Fatal("missing override looked installed")
			}
			cache := filepath.Join(override, "plugins", "cache", "fixture-market", "agent-bus")
			if err := os.MkdirAll(filepath.Join(cache, "1.3.0"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestJSON(t, filepath.Join(cache, "fixture-build", ".claude-plugin", "plugin.json"), struct {
				Version string `json:"version"`
			}{"1.10.0"})
			info, found := tc.detect(env, home)
			if !found || !info.Configured || info.ConfigPath != cache ||
				info.InstalledVersion != "1.10.0" || info.CachedPluginCount != 2 {
				t.Fatalf("cache-only harness discovery = %+v (found=%v)", info, found)
			}

			direct := filepath.Join(override, "plugins", "agent-bus")
			writeTestJSON(t, filepath.Join(direct, ".claude-plugin", "plugin.json"), struct {
				Version string `json:"version"`
			}{"2.0.0"})
			info, _ = tc.detect(env, home)
			if info.ConfigPath != direct || info.InstalledVersion != "2.0.0" || info.CachedPluginCount != 2 {
				t.Fatalf("direct install did not take precedence: %+v", info)
			}

			wireConfig := filepath.Join(override, tc.mcpFile)
			writeTestJSON(t, wireConfig, map[string]map[string]map[string]string{
				"mcpServers": {"agent-bus": {"command": "agent-bus"}},
			})
			info, _ = tc.detect(env, home)
			if info.ConfigPath != wireConfig || info.InstalledVersion != "2.0.0" || info.Fix != "" {
				t.Fatalf("explicit wiring and direct plugin metadata were not combined: %+v", info)
			}
		})
	}
}

func TestDoctorReportsOnlyRequiredMissingAdapterInputs(t *testing.T) {
	ad := adapters.NewSlackAdapter(adapters.SlackOptions{})
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"relay": map[string]any{
			"bot_token_env": " " + adapters.SlackEnvBot + " ",
			"token_env":     "RELAY_LOGIN",
			"user_env":      42,
			"password_env":  "  ",
		}},
	}}
	if got := missingAdapterCredEnvs(cfg, ad, "relay", nil); !slices.Equal(got, []string{"RELAY_LOGIN", adapters.SlackEnvBot}) {
		t.Fatalf("missing inputs = %v; want configured name plus required adapter input once", got)
	}
	env := map[string]string{"RELAY_LOGIN": "configured", adapters.SlackEnvBot: "configured"}
	if got := missingAdapterCredEnvs(cfg, ad, "relay", env); len(got) != 0 {
		t.Fatalf("optional app input or malformed config leaked into diagnostics: %v", got)
	}
	if got := missingAdapterCredEnvs(nil, ad, "relay", nil); !slices.Equal(got, []string{adapters.SlackEnvBot}) {
		t.Fatalf("required input unavailable without project config: %v", got)
	}
}

func TestDoctorVersionOrderingUsesSemanticVersions(t *testing.T) {
	for _, tc := range []struct{ older, newer string }{
		{"v2.8.0", "2.10.0"},
		{"2.10.9", "2.10.10"},
		{"2.99.0", "3.0.0"},
		{"3.0.0-preview", "3.0.0-rc"},
		{"3.0.0-rc", "3.0.0"},
	} {
		t.Run(tc.older, func(t *testing.T) {
			if !isOlderVersion(tc.older, tc.newer) || isOlderVersion(tc.newer, tc.older) {
				t.Fatalf("Doctor ordered %q and %q incorrectly", tc.older, tc.newer)
			}
			if got := pickHigherVersion(tc.newer, tc.older); got != tc.newer {
				t.Fatalf("cache chose %q instead of %q", got, tc.newer)
			}
		})
	}
	if isOlderVersion("2.10.0+cache", "v2.10.0") {
		t.Fatal("build metadata should not make a matching release stale")
	}
	if !isOlderVersion("1.99.0", "development") || isOlderVersion("2.0.0", "development") {
		t.Fatal("development builds should only flag recognized legacy releases")
	}
	for _, version := range []string{"invalid", strings.Repeat("9", 60) + ".1.0"} {
		if _, ok := parseSemverParts(version); ok {
			t.Errorf("accepted unreadable version %q", version)
		}
	}
}

func TestDoctorReadsLegacyAndScopedPluginRegistrations(t *testing.T) {
	for _, tc := range []struct {
		name, document   string
		installed        bool
		installedVersion string
	}{
		{"scoped records", `{"plugins":{"agent-bus@fixture":[null,{},{"version":"1.9.0"},{"version":"1.10.0"}]},"agent-bus":{"version":"3.0.0"}}`, true, "1.10.0"},
		{"legacy direct record", `{"plugins":{},"Agent-Bus":{"version":"2.0.0"}}`, true, "2.0.0"},
		{"legacy boolean", `{"agent-bus":true}`, true, ""},
		{"unversioned direct record", `{"agent-bus":{}}`, true, ""},
		{"disabled and unrelated records", `{"plugins":{"agent-bus@fixture":[]},"agent-bus":false,"agent-bus-extra":{"version":"2.0.0"}}`, false, ""},
		{"wrong container type", `{"plugins":"invalid","agent-bus":"invalid"}`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "installed_plugins.json")
			if err := os.WriteFile(path, []byte(tc.document), 0o600); err != nil {
				t.Fatal(err)
			}
			installed, version := inspectInstalledPluginsDoc(readJSONMap(path))
			if installed != tc.installed || version != tc.installedVersion {
				t.Fatalf("registration = (%t, %q), want (%t, %q)",
					installed, version, tc.installed, tc.installedVersion)
			}
		})
	}
}

func TestDoctorFlagsOnlyLongRunningAgentBusProcesses(t *testing.T) {
	for _, tc := range []struct{ command, kind, remediation string }{
		{"/opt/cache/agent-bus/2.2.0/bin/agent-bus.exe service run", "stale_version_service", "service restart"},
		{"nodejs /opt/cache/agent-bus/2.2.0/lib/mcp.mjs", "legacy_node", "restart the harness session"},
		{"node.exe /opt/cache/agent-bus/2.2.0/scripts/mcp-launch.mjs", "stale_version_mcp", "restart the harness session"},
		{"/opt/cache/agent-bus/2.2.0/bin/agent-bus 'mcp'", "stale_version_mcp", "restart the harness session"},
		{"/opt/cache/agent-bus/2.2.0/bin/agent-bus service status", "", ""},
		{"/opt/cache/agent-bus/2.2.0/bin/agent-bus room list", "", ""},
		{"node /opt/cache/agent-bus/2.2.0/scripts/prepare.mjs", "", ""},
		{"node /opt/cache/agent-bus/2.4.0/scripts/mcp-launch.mjs", "", ""},
		{"npm test -- agent-bus service run", "", ""},
		{"node /test/node_modules/vitest agent-bus service run", "", ""},
		{"node /opt/cache/agent-bus/contract.test service run", "", ""},
		{"python3 /opt/cache/agent-bus/2.2.0/worker.py", "", ""},
	} {
		t.Run(tc.command, func(t *testing.T) {
			stale, found := classifyStaleProcess(1234, tc.command, "2.3.0")
			if found != (tc.kind != "") || stale.Kind != tc.kind || !strings.Contains(stale.Fix, tc.remediation) {
				t.Fatalf("classification = %+v, %t; want kind %q with %q", stale, found, tc.kind, tc.remediation)
			}
		})
	}
}

func TestRunDoctor_OperatorKeepsItsOwnMailbox(t *testing.T) {
	stubDoctorHooks(t, nil, nil)
	cwd, _, root, env := setupDoctorEnv(t, nil)
	env["AGENT_BUS_ACTOR_KIND"] = "operator"
	env["AGENT_BUS_OPERATOR_HANDLE"] = "casey"
	env["AGENT_BUS_OPERATOR_NAME"] = "Casey Doe"

	bc, err := Open(t.Context(), OpenOptions{CWD: cwd, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if err := bc.Close(); err != nil {
		t.Fatal(err)
	}
	sessions := func() []string {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(root, "identity", "device", "sessions", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	before := sessions()
	if len(before) != 1 {
		t.Fatalf("expected one operator session, got %v", before)
	}
	if rep := RunDoctor(t.Context(), DoctorOptions{CWD: cwd, Env: env}); rep.Fail != 0 {
		t.Fatalf("doctor failed: %+v", rep.Checks)
	}
	if after := sessions(); len(after) != 1 {
		t.Fatalf("doctor registered another operator mailbox: %v", after)
	}
}
