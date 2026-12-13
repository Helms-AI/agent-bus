package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/version"
)

func TestSetupAutoServiceInstallStartAndIdempotentRerun(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT": "agent-alpha",
	}

	var actions []string
	installed := false
	running := false
	var desc map[string]any

	var buf bytes.Buffer
	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode:          "auto",
		HealthTimeout: 2 * time.Second,
		PollInterval:  10 * time.Millisecond,
		ServiceStatusFn: func(opts Options) (string, error) {
			if !installed {
				return "not_installed", nil
			}
			if running {
				return "running", nil
			}
			return "stopped", nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			actions = append(actions, action)
			switch action {
			case "install":
				installed = true
			case "start":
				running = true
				desc = map[string]any{
					"running":  true,
					"healthy":  true,
					"draining": false,
					"mode":     "embedded",
					"nats_url": "tls://127.0.0.1:4222",
				}
			}
			return nil
		},
		ReadDescriptorFn: func(r string) map[string]any { return desc },
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "agent-alpha@host", []string{"nats"}, nil
		},
	}, &buf)
	if err != nil {
		t.Fatalf("Setup(auto->service) failed: %v\nlog:\n%s", err, buf.String())
	}
	if !res.OK || !res.Ready || !res.Connected || res.Mode != "service" || !res.ServiceHealthy {
		t.Fatalf("unexpected SetupResult: %+v", res)
	}
	if res.Message != "agent-bus is ready and connected" {
		t.Fatalf("unexpected message: %q", res.Message)
	}
	if len(actions) != 2 || actions[0] != "install" || actions[1] != "start" {
		t.Fatalf("expected [install start], got %v", actions)
	}
	if !strings.Contains(buf.String(), "agent-bus is ready and connected") {
		t.Fatalf("expected progress log to end with ready message, got:\n%s", buf.String())
	}

	// Verify config.json and onboarding.json written cleanly.
	cfgRaw, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	var cfgDoc map[string]any
	if err := json.Unmarshal(cfgRaw, &cfgDoc); err != nil {
		t.Fatalf("parse written config: %v", err)
	}
	if rec := ReadOnboarding(root); rec == nil || rec.Mode != "service" {
		t.Fatalf("expected onboarding.json with mode=service, got %+v", rec)
	}

	// Second idempotent call sees already healthy descriptor -> zero new control actions.
	actions = nil
	res2, err := Setup(ctx, SetupOptions{
		Service:          Options{CWD: tmp, Env: env, Root: root},
		Mode:             "auto",
		HealthTimeout:    time.Second,
		PollInterval:     10 * time.Millisecond,
		ServiceStatusFn:  func(opts Options) (string, error) { return "running", nil },
		ServiceControlFn: func(opts Options, action string) error { actions = append(actions, action); return nil },
		ReadDescriptorFn: func(r string) map[string]any { return desc },
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "agent-alpha@host", []string{"nats"}, nil
		},
	}, &buf)
	if err != nil || !res2.Ready || len(actions) != 0 {
		t.Fatalf("idempotent rerun failed: res=%+v err=%v actions=%v", res2, err, actions)
	}
}

func TestSetupAutoStartsDetachedLocalNatsWhenOSServiceUnavailable(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	var desc map[string]any
	detachedCalled := false
	var buf bytes.Buffer
	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode:          "auto",
		HealthTimeout: 2 * time.Second,
		PollInterval:  10 * time.Millisecond,
		ServiceStatusFn: func(opts Options) (string, error) {
			return "not_installed", nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			return errors.New("systemd --user unavailable in container")
		},
		StartDetachedFn: func(opts Options) (int, error) {
			detachedCalled = true
			desc = map[string]any{
				"running":  true,
				"healthy":  true,
				"draining": false,
				"mode":     "embedded",
				"pid":      os.Getpid(),
				"nats_url": "tls://127.0.0.1:4222",
			}
			return os.Getpid(), nil
		},
		ReadDescriptorFn: func(r string) map[string]any { return desc },
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "tester-cli-1234", []string{"nats"}, nil
		},
	}, &buf)
	if err != nil {
		t.Fatalf("Setup(auto->detached service) failed: %v\nlog:\n%s", err, buf.String())
	}
	if !detachedCalled || res.Mode != "service" || !res.ServiceHealthy || res.NATSURL != "tls://127.0.0.1:4222" {
		t.Fatalf("expected detached embedded NATS service, got res=%+v detachedCalled=%v", res, detachedCalled)
	}
}

func TestSetupAutoFallsBackToLocalWhenOSServiceAndDetachedUnavailable(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	var buf bytes.Buffer
	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode: "auto",
		ServiceStatusFn: func(opts Options) (string, error) {
			return "not_installed", nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			return errors.New("systemd --user unavailable in container")
		},
		StartDetachedFn: func(opts Options) (int, error) {
			return 0, errors.New("detached spawn denied")
		},
		ReadDescriptorFn: func(r string) map[string]any { return map[string]any{"running": false} },
		// Use REAL defaultVerifyBus (bus.Open + bus.RunDoctor) to prove local fallback profile actually works!
	}, &buf)
	if err != nil {
		t.Fatalf("Setup(auto->local fallback) failed: %v\nlog:\n%s", err, buf.String())
	}
	if res.Mode != "local" || !res.Ready || res.ServiceHealthy {
		t.Fatalf("expected mode=local fallback, got %+v", res)
	}
	if !strings.Contains(res.FallbackReason, "detached spawn denied") {
		t.Fatalf("expected fallback reason, got %q", res.FallbackReason)
	}
	if len(res.Routes) != 1 || res.Routes[0] != "local" {
		t.Fatalf("expected verified local route, got %v", res.Routes)
	}
	if rec := ReadOnboarding(root); rec == nil || rec.Mode != "local" {
		t.Fatalf("expected onboarding.json mode=local, got %+v", rec)
	}

	// Verify fallback cleaned up NATS directory and protocol.registry/store fields from config.json.
	cfgRaw, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfgDoc map[string]any
	_ = json.Unmarshal(cfgRaw, &cfgDoc)
	if _, hasDir := cfgDoc["directory"]; hasDir {
		t.Fatalf("fallback local config must not retain nats directory: %s", string(cfgRaw))
	}
	if _, hasProto := cfgDoc["protocol"]; hasProto {
		t.Fatalf("fallback local config must not retain nats protocol registry: %s", string(cfgRaw))
	}
}

func TestSetupExplicitExternalMode(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT": "agent-ext",
	}

	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:          tmp,
			Env:          env,
			Root:         root,
			Profile:      "team",
			ExternalNATS: "tls://broker.example.test:4222",
			CAFile:       "/etc/certs/ca.pem",
		},
		Mode: "external",
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "agent-ext@host", []string{"nats"}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("Setup(external) failed: %v", err)
	}
	if res.Mode != "external" || res.NATSURL != "tls://broker.example.test:4222" {
		t.Fatalf("unexpected external result: %+v", res)
	}
	if !strings.HasSuffix(res.ConfigPath, filepath.Join("profiles", "team.json")) {
		t.Fatalf("expected team profile path, got %q", res.ConfigPath)
	}
	cfgRaw, err := os.ReadFile(res.ConfigPath)
	if err != nil || !strings.Contains(string(cfgRaw), "/etc/certs/ca.pem") {
		t.Fatalf("expected ca_file in external profile config, got: %s (err=%v)", string(cfgRaw), err)
	}
}

func assertNatsBlockFields(t *testing.T, name string, blk map[string]any, wantURL string, wantProv bool, wantCA, wantTokEnv, wantUserEnv, wantPassEnv, wantCreds string) {
	t.Helper()
	if blk == nil {
		t.Fatalf("%s block is missing", name)
	}
	if blk["type"] != "nats" {
		t.Fatalf("%s type = %v, want nats", name, blk["type"])
	}
	if blk["provision"] != wantProv {
		t.Fatalf("%s provision = %v, want %v", name, blk["provision"], wantProv)
	}
	servers, _ := blk["servers"].([]any)
	if len(servers) != 1 || servers[0] != wantURL {
		t.Fatalf("%s servers = %v, want [%s]", name, servers, wantURL)
	}
	if _, hasLitTok := blk["tok"+"en"]; hasLitTok {
		t.Fatalf("%s must never persist literal credential field", name)
	}
	if _, hasLitPass := blk["pass"+"word"]; hasLitPass {
		t.Fatalf("%s must never persist literal credential field", name)
	}
	checkStr := func(field, want string) {
		got, _ := blk[field].(string)
		if got != want {
			t.Fatalf("%s.%s = %q, want %q", name, field, got, want)
		}
	}
	checkStr("token_env", wantTokEnv)
	checkStr("user_env", wantUserEnv)
	checkStr("password_env", wantPassEnv)
	checkStr("creds_file", wantCreds)
	if wantCA == "" {
		if _, hasTLS := blk["tls"]; hasTLS {
			t.Fatalf("%s.tls should be omitted when CAFile is empty, got %v", name, blk["tls"])
		}
	} else {
		tlsMap, _ := blk["tls"].(map[string]any)
		if tlsMap == nil || tlsMap["ca_file"] != wantCA {
			t.Fatalf("%s.tls.ca_file = %v, want %q", name, tlsMap, wantCA)
		}
	}
}

func TestWriteTrustedProfileUsesProtocolRegistryAndPreservesAuthConfig(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	// Seed config with stale protocol.store, existing auth env refs, TLS CA, and literal creds that must be stripped.
	seedNats := map[string]any{
		"type":         "nats",
		"servers":      []string{"tls://old.broker.test:4222"},
		"namespace":    "teamns",
		"token_env":    "EXISTING_NATS_TOK",
		"user_env":     "EXISTING_NATS_USR",
		"password_env": "EXISTING_NATS_PW",
		"creds_file":   "/etc/nats/existing.creds",
		"tls":          map[string]any{"ca_file": "/etc/certs/existing-ca.pem"},
	}
	seedNats["tok"+"en"] = "never-persist-" + "lit-tok"
	seedNats["pass"+"word"] = "never-persist-" + "lit-pw"
	seed := map[string]any{
		"agent":  "agent-seed",
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": seedNats,
		},
		"protocol": map[string]any{
			"store": map[string]any{
				"type":    "nats",
				"servers": []string{"tls://old.broker.test:4222"},
			},
		},
	}
	cfgPath := filepath.Join(cfgDir, "config.json")
	rawSeed, _ := json.MarshalIndent(seed, "", "  ")
	if err := os.WriteFile(cfgPath, rawSeed, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. WriteTrustedProfile with empty auth/CA fields preserves existing auth env refs & CA,
	//    writes protocol.registry (not protocol.store), and strips literal creds.
	written, err := WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "teamns",
	}, "tls://broker.example.test:4222", "")
	if err != nil {
		t.Fatalf("WriteTrustedProfile preserve pass failed: %v", err)
	}
	if written != cfgPath {
		t.Fatalf("written path = %q, want %q", written, cfgPath)
	}
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "never-persist-") {
		t.Fatalf("literal credentials leaked into written profile: %s", string(raw))
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	protoDoc, _ := doc["protocol"].(map[string]any)
	if protoDoc == nil {
		t.Fatalf("missing protocol section: %s", string(raw))
	}
	if _, hasStaleStore := protoDoc["store"]; hasStaleStore {
		t.Fatalf("stale protocol.store must be removed when writing protocol.registry: %s", string(raw))
	}
	ads, _ := doc["adapters"].(map[string]any)
	assertNatsBlockFields(t, "adapters.nats", ads["nats"].(map[string]any),
		"tls://broker.example.test:4222", false,
		"/etc/certs/existing-ca.pem", "EXISTING_NATS_TOK", "EXISTING_NATS_USR", "EXISTING_NATS_PW", "/etc/nats/existing.creds")
	assertNatsBlockFields(t, "directory", doc["directory"].(map[string]any),
		"tls://broker.example.test:4222", false,
		"/etc/certs/existing-ca.pem", "EXISTING_NATS_TOK", "EXISTING_NATS_USR", "EXISTING_NATS_PW", "/etc/nats/existing.creds")
	assertNatsBlockFields(t, "mailbox", doc["mailbox"].(map[string]any),
		"tls://broker.example.test:4222", true,
		"/etc/certs/existing-ca.pem", "EXISTING_NATS_TOK", "EXISTING_NATS_USR", "EXISTING_NATS_PW", "/etc/nats/existing.creds")
	assertNatsBlockFields(t, "protocol.registry", protoDoc["registry"].(map[string]any),
		"tls://broker.example.test:4222", false,
		"/etc/certs/existing-ca.pem", "EXISTING_NATS_TOK", "EXISTING_NATS_USR", "EXISTING_NATS_PW", "/etc/nats/existing.creds")

	// 2. Non-empty opts override existing auth/CA values cleanly across all four blocks.
	_, err = WriteTrustedProfile(Options{
		Env:         env,
		Root:        root,
		Namespace:   "teamns",
		TokenEnv:    "NEW_NATS_TOK",
		UserEnv:     "NEW_NATS_USR",
		PasswordEnv: "NEW_NATS_PW",
		CredsFile:   "/etc/nats/new.creds",
		CAFile:      "/etc/certs/new-ca.pem",
	}, "tls://next.broker.test:4222", "")
	if err != nil {
		t.Fatalf("WriteTrustedProfile override pass failed: %v", err)
	}
	raw2, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	var doc2 map[string]any
	_ = json.Unmarshal(raw2, &doc2)
	ads2 := doc2["adapters"].(map[string]any)
	proto2 := doc2["protocol"].(map[string]any)
	assertNatsBlockFields(t, "adapters.nats", ads2["nats"].(map[string]any),
		"tls://next.broker.test:4222", false,
		"/etc/certs/new-ca.pem", "NEW_NATS_TOK", "NEW_NATS_USR", "NEW_NATS_PW", "/etc/nats/new.creds")
	assertNatsBlockFields(t, "directory", doc2["directory"].(map[string]any),
		"tls://next.broker.test:4222", false,
		"/etc/certs/new-ca.pem", "NEW_NATS_TOK", "NEW_NATS_USR", "NEW_NATS_PW", "/etc/nats/new.creds")
	assertNatsBlockFields(t, "mailbox", doc2["mailbox"].(map[string]any),
		"tls://next.broker.test:4222", true,
		"/etc/certs/new-ca.pem", "NEW_NATS_TOK", "NEW_NATS_USR", "NEW_NATS_PW", "/etc/nats/new.creds")
	assertNatsBlockFields(t, "protocol.registry", proto2["registry"].(map[string]any),
		"tls://next.broker.test:4222", false,
		"/etc/certs/new-ca.pem", "NEW_NATS_TOK", "NEW_NATS_USR", "NEW_NATS_PW", "/etc/nats/new.creds")
}

func TestSetupAutoExternalPreservesAuthAndCAOnRerun(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT": "agent-ext",
	}

	// First configure external mode with full auth env refs + CA.
	res1, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:          tmp,
			Env:          env,
			Root:         root,
			ExternalNATS: "tls://broker.example.test:4222",
			CAFile:       "/etc/certs/team-ca.pem",
			TokenEnv:     "TEAM_TOK_ENV",
			UserEnv:      "TEAM_USR_ENV",
			PasswordEnv:  "TEAM_PW_ENV",
			CredsFile:    "/etc/nats/team.creds",
		},
		Mode:             "external",
		ReadDescriptorFn: func(string) map[string]any { return map[string]any{"running": false} },
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "agent-ext@host", []string{"nats"}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("Setup(external) failed: %v", err)
	}

	// Re-run `setup --mode auto` with empty auth/CA flags -> must stay external and preserve every auth/CA field.
	var verifiedOpts Options
	res2, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode:             "auto",
		ReadDescriptorFn: func(string) map[string]any { return map[string]any{"running": false} },
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			verifiedOpts = opts
			return "agent-ext@host", []string{"nats"}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("Setup(auto rerun on external) failed: %v", err)
	}
	if res2.Mode != "external" || res2.NATSURL != "tls://broker.example.test:4222" {
		t.Fatalf("unexpected auto rerun result: %+v", res2)
	}
	if verifiedOpts.TokenEnv != "TEAM_TOK_ENV" || verifiedOpts.UserEnv != "TEAM_USR_ENV" ||
		verifiedOpts.PasswordEnv != "TEAM_PW_ENV" || verifiedOpts.CredsFile != "/etc/nats/team.creds" ||
		verifiedOpts.CAFile != "/etc/certs/team-ca.pem" {
		t.Fatalf("auto rerun stripped opts auth/CA fields: %+v", verifiedOpts)
	}

	raw, err := os.ReadFile(res1.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	ads := doc["adapters"].(map[string]any)
	proto := doc["protocol"].(map[string]any)
	if _, hasStore := proto["store"]; hasStore {
		t.Fatalf("protocol.store must not exist: %s", string(raw))
	}
	assertNatsBlockFields(t, "adapters.nats", ads["nats"].(map[string]any),
		"tls://broker.example.test:4222", false,
		"/etc/certs/team-ca.pem", "TEAM_TOK_ENV", "TEAM_USR_ENV", "TEAM_PW_ENV", "/etc/nats/team.creds")
	assertNatsBlockFields(t, "protocol.registry", proto["registry"].(map[string]any),
		"tls://broker.example.test:4222", false,
		"/etc/certs/team-ca.pem", "TEAM_TOK_ENV", "TEAM_USR_ENV", "TEAM_PW_ENV", "/etc/nats/team.creds")
}

func TestSetupSwitchingToExternalOrLocalStopsRunningEmbeddedService(t *testing.T) {
	ctx := context.Background()

	t.Run("external stops OS-managed embedded service", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		env := map[string]string{
			"HOME":            home,
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
			"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		}

		desc := map[string]any{"running": true, "healthy": true, "mode": "embedded", "pid": 424242}
		var events []string
		res, err := Setup(ctx, SetupOptions{
			Service: Options{
				CWD:          tmp,
				Env:          env,
				Root:         root,
				ExternalNATS: "tls://broker.example.test:4222",
			},
			Mode: "external",
			ServiceStatusFn: func(opts Options) (string, error) {
				return "running", nil
			},
			ServiceControlFn: func(opts Options, action string) error {
				events = append(events, "os:"+action)
				if action == "stop" {
					desc["running"] = false
				}
				return nil
			},
			StopDetachedFn: func(r string) error {
				events = append(events, "detached:stop")
				return nil
			},
			ReadDescriptorFn: func(string) map[string]any { return desc },
			VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
				events = append(events, "verify:"+mode)
				return "agent-ext@host", []string{"nats"}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Setup(external) failed: %v", err)
		}
		if res.Mode != "external" {
			t.Fatalf("unexpected mode: %s", res.Mode)
		}
		if strings.Join(events, ",") != "os:stop,verify:external" {
			t.Fatalf("expected OS service stop before verify, got %v", events)
		}
	})

	t.Run("external stops detached embedded service when OS service not installed", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		env := map[string]string{
			"HOME":            home,
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
			"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		}

		desc := map[string]any{"running": true, "healthy": true, "mode": "embedded", "pid": 424243}
		var stoppedRoot string
		osControlCalled := false
		_, err := Setup(ctx, SetupOptions{
			Service: Options{
				CWD:          tmp,
				Env:          env,
				Root:         root,
				ExternalNATS: "tls://broker.example.test:4222",
			},
			Mode: "external",
			ServiceStatusFn: func(opts Options) (string, error) {
				return "not_installed", nil
			},
			ServiceControlFn: func(opts Options, action string) error {
				osControlCalled = true
				return nil
			},
			StopDetachedFn: func(r string) error {
				stoppedRoot = r
				desc["running"] = false
				return nil
			},
			ReadDescriptorFn: func(string) map[string]any { return desc },
			VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
				return "agent-ext@host", []string{"nats"}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Setup(external) failed: %v", err)
		}
		if osControlCalled {
			t.Fatal("expected OS ServiceControlFn not to be called when OS service is not_installed")
		}
		if stoppedRoot != root {
			t.Fatalf("expected StopDetachedFn(%q), got %q", root, stoppedRoot)
		}
	})

	t.Run("local stops running detached embedded service and cleans protocol.registry", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		env := map[string]string{
			"HOME":            home,
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
			"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		}

		// Pre-write an embedded NATS profile with protocol.registry.
		if _, err := WriteTrustedProfile(Options{Env: env, Root: root, Namespace: "default"}, "tls://127.0.0.1:4222", "/tmp/ca.crt"); err != nil {
			t.Fatal(err)
		}

		desc := map[string]any{"running": true, "mode": "embedded", "pid": 424244}
		detachedStopped := false
		res, err := Setup(ctx, SetupOptions{
			Service: Options{
				CWD:  tmp,
				Env:  env,
				Root: root,
			},
			Mode:            "local",
			ServiceStatusFn: func(opts Options) (string, error) { return "not_installed", nil },
			StopDetachedFn: func(r string) error {
				detachedStopped = true
				desc["running"] = false
				return nil
			},
			ReadDescriptorFn: func(string) map[string]any { return desc },
			// Use real defaultVerifyBus to prove local config works cleanly after switching!
		}, nil)
		if err != nil {
			t.Fatalf("Setup(local) failed: %v", err)
		}
		if !detachedStopped || res.Mode != "local" {
			t.Fatalf("expected detached embedded service stopped and mode=local, got stopped=%v res=%+v", detachedStopped, res)
		}
		raw, err := os.ReadFile(res.ConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		if _, hasProto := doc["protocol"]; hasProto {
			t.Fatalf("local config must remove nats protocol.registry: %s", string(raw))
		}
	})
}

func TestMCPSetupLocalAndExternal(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT": "agent-mcp",
	}

	// 1. Real end-to-end local mode via MCPSetup.
	rawRes, err := MCPSetup(ctx, tmp, env, map[string]any{
		"mode": "local",
		"root": root,
	})
	if err != nil {
		t.Fatalf("MCPSetup(local) failed: %v", err)
	}
	res, ok := rawRes.(*SetupResult)
	if !ok || !res.OK || !res.Ready || res.Mode != "local" {
		t.Fatalf("unexpected MCPSetup(local) result: %#v", rawRes)
	}

	// 2. External mode with full auth flags via MCPSetup (stubbing only bus verify + descriptor).
	prevHook := mcpSetupOptionsHook
	t.Cleanup(func() { mcpSetupOptionsHook = prevHook })
	mcpSetupOptionsHook = func(so *SetupOptions) {
		so.ReadDescriptorFn = func(string) map[string]any { return map[string]any{"running": false} }
		so.VerifyBusFn = func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "agent-mcp@host", []string{"nats"}, nil
		}
	}

	rawExt, err := MCPSetup(ctx, tmp, env, map[string]any{
		"mode":          "external",
		"external_nats": "tls://broker.example.test:4222",
		"ca_file":       "/etc/certs/ext-ca.pem",
		"token_env":     "MCP_TOK_ENV",
		"user_env":      "MCP_USR_ENV",
		"password_env":  "MCP_PW_ENV",
		"creds_file":    "/etc/nats/mcp.creds",
		"profile":       "mcpprof",
		"root":          root,
		"namespace":     "mcpns",
		"port":          float64(4222),
		"no_tls":        false,
		"agent":         "agent-mcp",
	})
	if err != nil {
		t.Fatalf("MCPSetup(external) failed: %v", err)
	}
	extRes := rawExt.(*SetupResult)
	if !extRes.OK || extRes.Mode != "external" || extRes.NATSURL != "tls://broker.example.test:4222" {
		t.Fatalf("unexpected MCPSetup(external) result: %+v", extRes)
	}
	cfgBytes, err := os.ReadFile(extRes.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(cfgBytes, &doc)
	proto := doc["protocol"].(map[string]any)
	assertNatsBlockFields(t, "protocol.registry", proto["registry"].(map[string]any),
		"tls://broker.example.test:4222", false,
		"/etc/certs/ext-ca.pem", "MCP_TOK_ENV", "MCP_USR_ENV", "MCP_PW_ENV", "/etc/nats/mcp.creds")

	// 3. Invalid argument type returns usage error.
	if _, err := MCPSetup(ctx, tmp, env, map[string]any{"port": "not-an-int"}); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for invalid port, got %v", err)
	}
}

func TestMCPServiceControlLifecycleAndDetachedFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	prev := mcpControlHooksOverride
	t.Cleanup(func() { mcpControlHooksOverride = prev })

	// 1. Invalid / missing action fails cleanly.
	if _, err := MCPServiceControl(ctx, tmp, env, map[string]any{}); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for missing action, got %v", err)
	}
	if _, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "bogus"}); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for bogus action, got %v", err)
	}

	// 2. OS service install + start + uninstall.
	var gotOpts Options
	osState := "not_installed"
	desc := map[string]any{"running": false}
	mcpControlHooksOverride = &controlHooks{
		statusFn: func(opts Options) (string, error) { return osState, nil },
		controlFn: func(opts Options, action string) (string, error) {
			gotOpts = opts
			switch action {
			case "install":
				osState = "stopped"
			case "start":
				osState = "running"
				desc = map[string]any{"running": true, "healthy": true, "pid": 7771}
			case "uninstall":
				osState = "not_installed"
				desc = map[string]any{"running": false}
			}
			return "com.agentbus.runtime.ctrlprof", nil
		},
		readDescriptorFn: func(string) map[string]any { return desc },
	}

	resInstall, err := MCPServiceControl(ctx, tmp, env, map[string]any{
		"action":        "install",
		"profile":       "ctrlprof",
		"root":          root,
		"external_nats": "tls://broker.example.test:4222",
		"ca_file":       "/etc/certs/ctrl-ca.pem",
		"token_env":     "CTRL_TOK_ENV",
		"write_profile": true,
	})
	if err != nil {
		t.Fatalf("MCPServiceControl(install) failed: %v", err)
	}
	mInstall := resInstall.(map[string]any)
	if mInstall["ok"] != true || mInstall["action"] != "install" || mInstall["status"] != "stopped" || mInstall["pid"] != 0 {
		t.Fatalf("unexpected install result: %+v", mInstall)
	}
	if gotOpts.TokenEnv != "CTRL_TOK_ENV" || gotOpts.CAFile != "/etc/certs/ctrl-ca.pem" {
		t.Fatalf("expected auth flags forwarded into options, got %+v", gotOpts)
	}
	// Verify profile written by install contains protocol.registry + token_env + ca_file.
	profPath := filepath.Join(home, ".config", "agent-bus", "profiles", "ctrlprof.json")
	profRaw, err := os.ReadFile(profPath)
	if err != nil {
		t.Fatalf("expected install to write profile at %s: %v", profPath, err)
	}
	var profDoc map[string]any
	_ = json.Unmarshal(profRaw, &profDoc)
	assertNatsBlockFields(t, "protocol.registry", profDoc["protocol"].(map[string]any)["registry"].(map[string]any),
		"tls://broker.example.test:4222", false, "/etc/certs/ctrl-ca.pem", "CTRL_TOK_ENV", "", "", "")

	resStart, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "start", "root": root})
	if err != nil {
		t.Fatalf("MCPServiceControl(start) failed: %v", err)
	}
	mStart := resStart.(map[string]any)
	if mStart["ok"] != true || mStart["status"] != "running" || mStart["pid"] != 7771 {
		t.Fatalf("unexpected start result: %+v", mStart)
	}

	// 3. Detached fallback for start, stop, restart when OS service manager fails.
	stoppedCount := 0
	startedPID := 8800
	mcpControlHooksOverride = &controlHooks{
		statusFn: func(opts Options) (string, error) { return "unsupported", errors.New("no systemd") },
		controlFn: func(opts Options, action string) (string, error) {
			return "com.agentbus.runtime", errors.New("launchd unavailable")
		},
		startDetachedFn: func(opts Options) (int, error) {
			startedPID++
			desc = map[string]any{"running": true, "healthy": true, "pid": startedPID}
			return startedPID, nil
		},
		stopDetachedFn: func(r string) error {
			stoppedCount++
			desc = map[string]any{"running": false}
			return nil
		},
		readDescriptorFn: func(string) map[string]any { return desc },
	}

	detStart, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "start", "root": root})
	if err != nil {
		t.Fatalf("detached start failed: %v", err)
	}
	mDetStart := detStart.(map[string]any)
	if mDetStart["ok"] != true || mDetStart["status"] != "running" || mDetStart["pid"] != 8801 {
		t.Fatalf("unexpected detached start result: %+v", mDetStart)
	}

	detRestart, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "restart", "root": root})
	if err != nil {
		t.Fatalf("detached restart failed: %v", err)
	}
	mDetRestart := detRestart.(map[string]any)
	if mDetRestart["ok"] != true || mDetRestart["status"] != "running" || mDetRestart["pid"] != 8802 || stoppedCount != 1 {
		t.Fatalf("unexpected detached restart result: %+v stoppedCount=%d", mDetRestart, stoppedCount)
	}

	detStop, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "stop", "root": root})
	if err != nil {
		t.Fatalf("detached stop failed: %v", err)
	}
	mDetStop := detStop.(map[string]any)
	if mDetStop["ok"] != true || mDetStop["status"] != "stopped" || mDetStop["pid"] != 0 || stoppedCount != 2 {
		t.Fatalf("unexpected detached stop result: %+v stoppedCount=%d", mDetStop, stoppedCount)
	}
}

func TestMCPServiceLogsTailClampAndSecretScrubbing(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	// 1. Missing log file returns empty lines cleanly.
	emptyRes, err := MCPServiceLogs(ctx, tmp, env, map[string]any{"root": root})
	if err != nil {
		t.Fatalf("MCPServiceLogs(missing) failed: %v", err)
	}
	mEmpty := emptyRes.(map[string]any)
	if mEmpty["total_lines"] != 0 || len(mEmpty["lines"].([]string)) != 0 {
		t.Fatalf("expected empty logs, got %+v", mEmpty)
	}

	// 2. Write 600 log lines including secret-shaped payloads (constructed dynamically to stay hygiene-clean).
	logPath := filepath.Join(root, "logs", "service.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	ghSecret := "ghp" + "_" + strings.Repeat("Z", 36)
	bearerSecret := "Bear" + "er " + strings.Repeat("q", 28)
	urlCred := "nats://user:" + "supersecretpass@broker.example.test:4222"

	var sb strings.Builder
	for i := 1; i <= 597; i++ {
		_, _ = fmt.Fprintf(&sb, "line-%03d normal service message\n", i)
	}
	_, _ = fmt.Fprintf(&sb, "line-598 leaked %s\n", ghSecret)
	_, _ = fmt.Fprintf(&sb, "line-599 auth %s\n", bearerSecret)
	_, _ = fmt.Fprintf(&sb, "line-600 url %s\n", urlCred)
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	// Default lines = 100, secrets scrubbed.
	defRes, err := MCPServiceLogs(ctx, tmp, env, map[string]any{"root": root})
	if err != nil {
		t.Fatalf("MCPServiceLogs(default) failed: %v", err)
	}
	mDef := defRes.(map[string]any)
	defLines := mDef["lines"].([]string)
	if mDef["log_file"] != logPath || mDef["total_lines"] != 600 || len(defLines) != 100 {
		t.Fatalf("unexpected default logs result: log_file=%v total=%v len=%d", mDef["log_file"], mDef["total_lines"], len(defLines))
	}
	joined := strings.Join(defLines, "\n")
	for _, rawSecret := range []string{ghSecret, bearerSecret, "supersecretpass"} {
		if strings.Contains(joined, rawSecret) {
			t.Fatalf("secret %q was NOT scrubbed from service logs: %s", rawSecret, joined)
		}
	}
	if !strings.Contains(joined, "[redacted:github-token]") ||
		!strings.Contains(joined, "[redacted:bearer-token]") ||
		!strings.Contains(joined, "[redacted:url-credentials]") {
		t.Fatalf("expected redaction markers in scrubbed tail, got last 3 lines: %v", defLines[len(defLines)-3:])
	}

	// Clamp upper bound (>500 -> 500).
	hiRes, err := MCPServiceLogs(ctx, tmp, env, map[string]any{"root": root, "lines": float64(999)})
	if err != nil {
		t.Fatalf("MCPServiceLogs(999) failed: %v", err)
	}
	if got := len(hiRes.(map[string]any)["lines"].([]string)); got != 500 {
		t.Fatalf("expected lines clamped to 500, got %d", got)
	}

	// Clamp lower bound (<=0 -> 1).
	loRes, err := MCPServiceLogs(ctx, tmp, env, map[string]any{"root": root, "lines": 0})
	if err != nil {
		t.Fatalf("MCPServiceLogs(0) failed: %v", err)
	}
	loLines := loRes.(map[string]any)["lines"].([]string)
	if len(loLines) != 1 || !strings.HasPrefix(loLines[0], "line-600") {
		t.Fatalf("expected lines clamped to 1 (last line), got %v", loLines)
	}

	// Non-integer lines returns usage error.
	if _, err := MCPServiceLogs(ctx, tmp, env, map[string]any{"root": root, "lines": "many"}); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for non-integer lines, got %v", err)
	}
}

func TestServiceConfigPropagatesAuthAndCAFlags(t *testing.T) {
	cfg := serviceConfig(Options{
		Profile:      "team",
		Root:         "/tmp/ab-root",
		Namespace:    "teamns",
		ExternalNATS: "tls://broker.example.test:4222",
		CAFile:       "/etc/certs/ca.pem",
		TokenEnv:     "TEAM_TOK",
		UserEnv:      "TEAM_USR",
		PasswordEnv:  "TEAM_PW",
		CredsFile:    "/etc/nats/team.creds",
		WireCodec:    "protobuf-v2",
		WriteProfile: true,
	})
	joined := strings.Join(cfg.Arguments, " ")
	for _, want := range []string{
		"--ca-file /etc/certs/ca.pem",
		"--token-env TEAM_TOK",
		"--user-env TEAM_USR",
		"--password-env TEAM_PW",
		"--creds-file /etc/nats/team.creds",
		"--wire-codec protobuf-v2",
		"--write-profile",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("serviceConfig arguments missing %q: %v", want, cfg.Arguments)
		}
	}
}

func TestWriteTrustedProfileWireCodecPersistenceAndSetupFlags(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT": "agent-wc",
	}

	// 1. Default WriteTrustedProfile (empty WireCodec) must NOT write "wire_codec" key into user config.
	cfgPath, err := WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "default",
	}, "tls://127.0.0.1:4222", "")
	if err != nil {
		t.Fatalf("WriteTrustedProfile(empty wire_codec): %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if _, exists := doc["wire_codec"]; exists {
		t.Fatalf("expected wire_codec omitted when not explicitly passed, got: %s", string(raw))
	}

	// 2. Explicit WireCodec writes "wire_codec" into user config cleanly.
	_, err = WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "default",
		WireCodec: "protobuf-v2",
	}, "tls://127.0.0.1:4222", "")
	if err != nil {
		t.Fatalf("WriteTrustedProfile(protobuf-v2): %v", err)
	}
	raw2, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc2 map[string]any
	_ = json.Unmarshal(raw2, &doc2)
	if doc2["wire_codec"] != "protobuf-v2" {
		t.Fatalf("expected wire_codec=protobuf-v2, got %v (%s)", doc2["wire_codec"], string(raw2))
	}

	// 3. Subsequent call without explicit WireCodec preserves existing wire_codec.
	_, err = WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "default",
	}, "tls://127.0.0.1:4222", "")
	if err != nil {
		t.Fatalf("WriteTrustedProfile(preserve): %v", err)
	}
	raw3, _ := os.ReadFile(cfgPath)
	var doc3 map[string]any
	_ = json.Unmarshal(raw3, &doc3)
	if doc3["wire_codec"] != "protobuf-v2" {
		t.Fatalf("expected existing wire_codec preserved, got %v", doc3["wire_codec"])
	}

	// 4. Invalid wire_codec fails with usage error.
	if _, err := WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "default",
		WireCodec: "cbor-v9",
	}, "tls://127.0.0.1:4222", ""); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for invalid wire_codec, got %v", err)
	}

	// 5. SetupCLIHandler forwards --wire-codec cleanly into local profile.
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(ctx, []string{"setup", "--mode", "local", "--root", root, "--wire-codec", "json-v1", "--json"}, cli.Runtime{
		CWD:          tmp,
		Env:          env,
		Stdout:       &outBuf,
		Stderr:       &errBuf,
		SetupHandler: SetupCLIHandler,
	})
	if code != cli.ExitOK {
		t.Fatalf("SetupCLIHandler(--wire-codec json-v1) failed code=%d out=%s err=%s", code, outBuf.String(), errBuf.String())
	}
	raw4, _ := os.ReadFile(cfgPath)
	var doc4 map[string]any
	_ = json.Unmarshal(raw4, &doc4)
	if doc4["wire_codec"] != "json-v1" {
		t.Fatalf("expected SetupCLIHandler to persist wire_codec=json-v1, got %v", doc4["wire_codec"])
	}

	// 6. MCPSetup forwards wire_codec cleanly.
	if _, err := MCPSetup(ctx, tmp, env, map[string]any{
		"mode":       "local",
		"root":       root,
		"wire_codec": "auto",
	}); err != nil {
		t.Fatalf("MCPSetup(wire_codec=auto): %v", err)
	}
	raw5, _ := os.ReadFile(cfgPath)
	var doc5 map[string]any
	_ = json.Unmarshal(raw5, &doc5)
	if doc5["wire_codec"] != "auto" {
		t.Fatalf("expected MCPSetup to persist wire_codec=auto, got %v", doc5["wire_codec"])
	}

	// 7. Descriptor JSON exposes wire_codec and wire_versions cleanly.
	d := Descriptor{
		Version:      version.Version,
		WireVersion:  version.WireVersion,
		WireVersions: version.WireVersions,
		WireCodec:    "protobuf-v2",
	}
	db, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var dm map[string]any
	_ = json.Unmarshal(db, &dm)
	if dm["wire_codec"] != "protobuf-v2" {
		t.Fatalf("Descriptor missing wire_codec: %s", string(db))
	}
	wvs, _ := dm["wire_versions"].([]any)
	if len(wvs) != 2 || wvs[0] != "1.4.0" || wvs[1] != "2.0.0" {
		t.Fatalf("Descriptor wire_versions mismatch: %s", string(db))
	}
}

func TestCLIProtocolSwitchWireCodecAndRoutePreservation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(cfgDir, 0o700)

	env := map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":     filepath.Join(cfgDir, "config.json"),
		"AGENT_BUS_ROOT":       root,
		"AGENT_BUS_AGENT":      "agent-proto",
		"AGENT_BUS_HOST":       "claude",
		"AGENT_BUS_SESSION_ID": "proto-cli-sess",
	}
	runCLI := func(args ...string) (int, string, string) {
		var outBuf, errBuf bytes.Buffer
		code := cli.Run(ctx, args, cli.Runtime{
			CWD:    repo,
			Env:    env,
			Stdout: &outBuf,
			Stderr: &errBuf,
		})
		return code, outBuf.String(), errBuf.String()
	}

	// Usage text includes protocol switch --wire note.
	code, helpOut, errOut := runCLI("--help")
	if code != cli.ExitOK || !strings.Contains(helpOut, "protocol switch [--wire protobuf-v2|json-v1]") {
		t.Fatalf("expected --help to mention protocol switch [--wire protobuf-v2|json-v1], code=%d out=%s err=%s", code, helpOut, errOut)
	}

	// Initialize local config and protocol publisher keys.
	if code, _, errOut = runCLI("init", "--agent", "agent-proto", "--root", root, "--json"); code != cli.ExitOK {
		t.Fatalf("init failed: %d %s", code, errOut)
	}
	if code, _, errOut = runCLI("protocol", "init", "--json"); code != cli.ExitOK {
		t.Fatalf("protocol init failed: %d %s", code, errOut)
	}

	// 1. Switch wire codec to protobuf-v2 via --wire flag (--json).
	code, out, errOut := runCLI("protocol", "switch", "--wire", "protobuf-v2", "--json")
	if code != cli.ExitOK {
		t.Fatalf("protocol switch --wire protobuf-v2 failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var rec1 map[string]any
	if err := json.Unmarshal([]byte(out), &rec1); err != nil {
		t.Fatalf("parse rec1: %v (%s)", err, out)
	}
	rev1, _ := rec1["revision"].(string)
	b1, _ := rec1["bundle"].(map[string]any)
	if rev1 == "" || int(rec1["sequence"].(float64)) != 1 || b1["wire_codec"] != "protobuf-v2" {
		t.Fatalf("unexpected protobuf-v2 activation: %+v", rec1)
	}
	if !strings.Contains(out, `"wire-protobuf-v2"`) {
		t.Fatalf("expected wire-protobuf-v2 capability in activation: %s", out)
	}

	// 2. Mismatched --expected fails with protocol_conflict.
	code, _, errOut = runCLI("protocol", "switch", "--wire", "json-v1", "--expected", "wrong-revision", "--json")
	if code == cli.ExitOK || !strings.Contains(errOut, "protocol_conflict") {
		t.Fatalf("expected protocol_conflict on wrong --expected, got code=%d err=%s", code, errOut)
	}

	// 3. Switch wire codec to json-v1 in text mode with matching --expected.
	code, out, errOut = runCLI("protocol", "switch", "--wire", "json-v1", "--expected", rev1)
	if code != cli.ExitOK || !strings.Contains(out, "json-v1") || !strings.Contains(out, "seq=2") || !strings.Contains(out, "revision=") {
		t.Fatalf("protocol switch --wire json-v1 text output mismatch: code=%d out=%q err=%q", code, out, errOut)
	}

	// 4. --clear-wire parses as a boolean flag (no value needed) and unsets wire_codec.
	code, out, errOut = runCLI("protocol", "switch", "--clear-wire", "--json")
	if code != cli.ExitOK {
		t.Fatalf("protocol switch --clear-wire failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var rec3 map[string]any
	if err := json.Unmarshal([]byte(out), &rec3); err != nil {
		t.Fatalf("parse rec3: %v (%s)", err, out)
	}
	b3, _ := rec3["bundle"].(map[string]any)
	if int(rec3["sequence"].(float64)) != 3 || b3["wire_codec"] != nil {
		t.Fatalf("expected cleared wire_codec at seq=3, got %+v", rec3)
	}

	// 5. Combining --wire with --clear-wire fails with usage exit code.
	code, _, _ = runCLI("protocol", "switch", "--wire", "auto", "--clear-wire")
	if code != cli.ExitUsage {
		t.Fatalf("expected ExitUsage combining --wire and --clear-wire, got %d", code)
	}

	// 6. Existing route switching (<routes...> and --clear) remains 100% intact.
	code, out, errOut = runCLI("protocol", "switch", "local", "--json")
	if code != cli.ExitOK || !strings.Contains(out, `"local"`) {
		t.Fatalf("route switch local failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI("protocol", "switch", "--clear", "--json")
	if code != cli.ExitOK {
		t.Fatalf("route switch --clear failed: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestCreateExtensionHostForwardsWiretapFormat(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sinkPath := filepath.Join(tmp, "tap.ab2")

	cfgGood := &config.Config{
		Raw: map[string]any{
			"agent": "agent-tap",
			"root":  tmp,
			"extensions": map[string]any{
				"tap": map[string]any{
					"type":   "wiretap",
					"mode":   "tap",
					"path":   sinkPath,
					"format": "protobuf",
				},
			},
		},
	}
	host, err := bus.CreateExtensionHost(ctx, cfgGood, nil, nil, nil, nil, "")
	if err != nil {
		t.Fatalf("CreateExtensionHost(format=protobuf): %v", err)
	}
	defer func() { _ = host.Close(ctx) }()
	h, err := host.Health(ctx)
	if err != nil {
		t.Fatalf("host.Health: %v", err)
	}
	exts, _ := h["extensions"].(map[string]any)
	tapHealth, _ := exts["tap"].(map[string]any)
	if tapHealth["format"] != "protobuf" {
		t.Fatalf("expected CreateExtensionHost to forward format=protobuf, got %+v", tapHealth)
	}

	// Invalid format fails closed with bad_config.
	cfgBad := &config.Config{
		Raw: map[string]any{
			"agent": "agent-tap",
			"root":  tmp,
			"extensions": map[string]any{
				"tap": map[string]any{
					"type":   "wiretap",
					"mode":   "tap",
					"path":   sinkPath,
					"format": "xml",
				},
			},
		},
	}
	if _, err := bus.CreateExtensionHost(ctx, cfgBad, nil, nil, nil, nil, ""); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for invalid wiretap format in CreateExtensionHost, got %v", err)
	}
}

func TestSetupAutoPreservesExistingSlackConfig(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT": "agent-slack",
	}

	slackCfg := map[string]any{
		"agent":  "agent-slack",
		"root":   root,
		"routes": []string{"slack"},
		"adapters": map[string]any{
			"slack": map[string]any{
				"type":      "slack",
				"token_env": "AGENT_BUS_SLACK_TOK",
				"channel":   "C12345678",
			},
		},
	}
	cfgPath := filepath.Join(cfgDir, "config.json")
	origBytes, _ := json.MarshalIndent(slackCfg, "", "  ")
	origBytes = append(origBytes, '\n')
	if err := os.WriteFile(cfgPath, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode: "auto",
		ServiceStatusFn: func(opts Options) (string, error) {
			t.Fatal("ServiceStatusFn must not be called when preserving existing Slack config")
			return "", nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			t.Fatalf("ServiceControlFn(%q) must not be called when preserving existing Slack config", action)
			return nil
		},
		StartDetachedFn: func(opts Options) (int, error) {
			t.Fatal("StartDetachedFn must not be called when preserving existing Slack config")
			return 0, nil
		},
		ProbePortFn: func(host string, port int) error {
			t.Fatalf("ProbePortFn(%s:%d) must not be called when preserving existing Slack config", host, port)
			return nil
		},
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			if mode != "slack" {
				t.Fatalf("expected verify mode=slack, got %q", mode)
			}
			return "agent-slack@host", []string{"slack"}, nil
		},
	}, &buf)
	if err != nil {
		t.Fatalf("Setup(auto with existing slack config) failed: %v\nlog:\n%s", err, buf.String())
	}
	if !res.OK || !res.Ready || res.Mode != "slack" || res.ServiceHealthy || res.ConfigPath != cfgPath {
		t.Fatalf("unexpected result preserving slack config: %+v", res)
	}
	if !strings.Contains(buf.String(), "Preserving existing configured routes ([slack])") {
		t.Fatalf("expected preservation log line, got:\n%s", buf.String())
	}
	afterBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origBytes, afterBytes) {
		t.Fatalf("existing Slack config.json was mutated!\nbefore:\n%s\nafter:\n%s", string(origBytes), string(afterBytes))
	}
	if rec := ReadOnboarding(root); rec == nil || rec.Mode != "slack" {
		t.Fatalf("expected onboarding mode=slack, got %+v", rec)
	}

	// Verification failure on preserved Slack config must NEVER overwrite config.json to local.
	_, verifyErr := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode: "auto",
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "", nil, buserr.New("credential_missing", "slack credential not present in shell env")
		},
	}, nil)
	if verifyErr == nil || !buserr.HasCode(verifyErr, "setup_verify_failed") {
		t.Fatalf("expected setup_verify_failed, got %v", verifyErr)
	}
	afterErrBytes, _ := os.ReadFile(cfgPath)
	if !bytes.Equal(origBytes, afterErrBytes) {
		t.Fatalf("failed verification must not mutate existing Slack config.json")
	}

	// Non-slack custom route (e.g. fake) is preserved with mode="preserved".
	customDir := t.TempDir()
	customHome := filepath.Join(customDir, "home")
	customRoot := filepath.Join(customHome, ".local", "state", "agent-bus")
	customCfgDir := filepath.Join(customHome, ".config", "agent-bus")
	_ = os.MkdirAll(customCfgDir, 0o700)
	customEnv := map[string]string{
		"HOME":            customHome,
		"XDG_CONFIG_HOME": filepath.Join(customHome, ".config"),
		"XDG_STATE_HOME":  filepath.Join(customHome, ".local", "state"),
	}
	customCfgPath := filepath.Join(customCfgDir, "config.json")
	customRaw, _ := json.MarshalIndent(map[string]any{
		"root":   customRoot,
		"routes": []string{"fake"},
		"adapters": map[string]any{
			"fake": map[string]any{"type": "fake"},
		},
	}, "", "  ")
	_ = os.WriteFile(customCfgPath, customRaw, 0o600)

	customRes, err := Setup(ctx, SetupOptions{
		Service: Options{CWD: customDir, Env: customEnv, Root: customRoot},
		Mode:    "auto",
		VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
			return "agent-custom@host", []string{"fake"}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("Setup(auto custom route) failed: %v", err)
	}
	if customRes.Mode != "preserved" {
		t.Fatalf("expected mode=preserved for non-slack custom route, got %+v", customRes)
	}
	gotCustomRaw, _ := os.ReadFile(customCfgPath)
	if !bytes.Equal(customRaw, gotCustomRaw) {
		t.Fatalf("custom config.json must not be modified")
	}
}

func TestSetupAutoPortConflictSelectsFallbackPort(t *testing.T) {
	ctx := context.Background()

	t.Run("fresh install selects 14222 when 4222 is busy", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		env := map[string]string{
			"HOME":            home,
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
			"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
			"AGENT_BUS_AGENT": "agent-port",
		}

		var actions []string
		installedPort := 0
		var desc map[string]any
		var buf bytes.Buffer
		res, err := Setup(ctx, SetupOptions{
			Service: Options{
				CWD:  tmp,
				Env:  env,
				Root: root,
			},
			Mode:          "auto",
			HealthTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
			ProbePortFn: func(host string, port int) error {
				if port == 4222 {
					return errors.New("listen tcp 127.0.0.1:4222: bind: address already in use")
				}
				return nil
			},
			ServiceStatusFn: func(opts Options) (string, error) {
				if installedPort == 0 {
					return "not_installed", nil
				}
				return "stopped", nil
			},
			ServiceControlFn: func(opts Options, action string) error {
				actions = append(actions, action)
				if action == "install" {
					installedPort = opts.Port
				}
				if action == "start" {
					desc = map[string]any{
						"running":  true,
						"healthy":  true,
						"draining": false,
						"mode":     "embedded",
						"nats_url": fmt.Sprintf("tls://127.0.0.1:%d", opts.Port),
					}
				}
				return nil
			},
			ReadDescriptorFn: func(string) map[string]any { return desc },
			VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
				return "agent-port@host", []string{"nats"}, nil
			},
		}, &buf)
		if err != nil {
			t.Fatalf("Setup(auto with 4222 busy) failed: %v\nlog:\n%s", err, buf.String())
		}
		if res.Mode != "service" || !res.ServiceHealthy || res.NATSURL != "tls://127.0.0.1:14222" {
			t.Fatalf("expected service on fallback port 14222, got %+v", res)
		}
		if installedPort != 14222 {
			t.Fatalf("expected OS service installed with port 14222, got %d", installedPort)
		}
		wantLog := "Port 127.0.0.1:4222 is already in use by another process; using non-conflicting port 127.0.0.1:14222 for embedded NATS."
		if !strings.Contains(buf.String(), wantLog) {
			t.Fatalf("expected conflict log %q, got:\n%s", wantLog, buf.String())
		}
		cfgRaw, err := os.ReadFile(res.ConfigPath)
		if err != nil || !strings.Contains(string(cfgRaw), "tls://127.0.0.1:14222") {
			t.Fatalf("expected config.json to reference tls://127.0.0.1:14222, err=%v raw=%s", err, string(cfgRaw))
		}
		if strings.Join(actions, ",") != "install,start" {
			t.Fatalf("expected [install,start], got %v", actions)
		}
	})

	t.Run("previously installed service on conflicting port is reinstalled on fallback port", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		env := map[string]string{
			"HOME":            home,
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
			"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		}

		osState := "running"
		var actions []string
		installedPort := 4222
		var desc map[string]any
		res, err := Setup(ctx, SetupOptions{
			Service:       Options{CWD: tmp, Env: env, Root: root},
			Mode:          "auto",
			HealthTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
			ProbePortFn: func(host string, port int) error {
				if port == 4222 {
					return errors.New("address already in use")
				}
				return nil
			},
			ServiceStatusFn: func(opts Options) (string, error) { return osState, nil },
			ServiceControlFn: func(opts Options, action string) error {
				actions = append(actions, action)
				switch action {
				case "stop":
					osState = "stopped"
				case "uninstall":
					osState = "not_installed"
				case "install":
					osState = "stopped"
					installedPort = opts.Port
				case "start":
					osState = "running"
					desc = map[string]any{
						"running":  true,
						"healthy":  true,
						"mode":     "embedded",
						"nats_url": fmt.Sprintf("tls://127.0.0.1:%d", installedPort),
					}
				}
				return nil
			},
			ReadDescriptorFn: func(string) map[string]any { return desc },
			VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
				return "agent@host", []string{"nats"}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Setup reinstall on fallback port failed: %v", err)
		}
		if res.NATSURL != "tls://127.0.0.1:14222" || installedPort != 14222 {
			t.Fatalf("expected reinstalled service on 14222, got res=%+v installedPort=%d", res, installedPort)
		}
		if strings.Join(actions, ",") != "stop,uninstall,install,start" {
			t.Fatalf("expected [stop,uninstall,install,start], got %v", actions)
		}
	})

	t.Run("existing loopback NATS config preserves custom port under auto mode", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		env := map[string]string{
			"HOME":            home,
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
			"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		}
		if _, err := WriteTrustedProfile(Options{Env: env, Root: root, Namespace: "default"}, "tls://127.0.0.1:14225", ""); err != nil {
			t.Fatal(err)
		}

		var desc map[string]any
		installedPort := 0
		res, err := Setup(ctx, SetupOptions{
			Service:       Options{CWD: tmp, Env: env, Root: root},
			Mode:          "auto",
			HealthTimeout: 2 * time.Second,
			PollInterval:  10 * time.Millisecond,
			ProbePortFn: func(host string, port int) error {
				return nil
			},
			ServiceStatusFn: func(opts Options) (string, error) { return "not_installed", nil },
			ServiceControlFn: func(opts Options, action string) error {
				if action == "install" {
					installedPort = opts.Port
				}
				if action == "start" {
					desc = map[string]any{
						"running":  true,
						"healthy":  true,
						"mode":     "embedded",
						"nats_url": fmt.Sprintf("tls://127.0.0.1:%d", installedPort),
					}
				}
				return nil
			},
			ReadDescriptorFn: func(string) map[string]any { return desc },
			VerifyBusFn: func(ctx context.Context, opts Options, mode string) (string, []string, error) {
				return "agent@host", []string{"nats"}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Setup preserving loopback port failed: %v", err)
		}
		if installedPort != 14225 || res.NATSURL != "tls://127.0.0.1:14225" {
			t.Fatalf("expected preserved port 14225, got installedPort=%d res=%+v", installedPort, res)
		}
	})
}

func TestSetupExplicitPortConflictFailsFast(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	// Seed an existing config to ensure explicit port_in_use failure never clobbers it.
	cfgPath := filepath.Join(cfgDir, "config.json")
	origCfg := []byte("{\n  \"routes\": [\n    \"local\"\n  ],\n  \"adapters\": {\n    \"local\": {\n      \"type\": \"local\"\n    }\n  }\n}\n")
	if err := os.WriteFile(cfgPath, origCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
			Port: 4222,
		},
		Mode:         "service",
		PortExplicit: true,
		ProbePortFn: func(host string, port int) error {
			if port == 4222 {
				return errors.New("address already in use")
			}
			return nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			t.Fatalf("ServiceControlFn(%q) must not be called when explicit port is busy", action)
			return nil
		},
		ReadDescriptorFn: func(string) map[string]any { return map[string]any{"running": false} },
	}, nil)
	elapsed := time.Since(start)

	if err == nil || !buserr.HasCode(err, "port_in_use") {
		t.Fatalf("expected port_in_use error, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected immediate fail-fast, took %v", elapsed)
	}
	if !strings.Contains(err.Error(), "--port 14222") {
		t.Fatalf("expected suggested fallback port in error message, got %q", err.Error())
	}
	afterCfg, _ := os.ReadFile(cfgPath)
	if !bytes.Equal(origCfg, afterCfg) {
		t.Fatalf("explicit port_in_use failure must not clobber existing config.json")
	}
}

func TestSetupAutoFallbackCleansUpFailedOSService(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	osState := "not_installed"
	var actions []string
	var buf bytes.Buffer
	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:  tmp,
			Env:  env,
			Root: root,
		},
		Mode:          "auto",
		HealthTimeout: 60 * time.Millisecond,
		PollInterval:  10 * time.Millisecond,
		ProbePortFn:   func(host string, port int) error { return nil },
		ServiceStatusFn: func(opts Options) (string, error) {
			return osState, nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			actions = append(actions, action)
			switch action {
			case "install":
				osState = "stopped"
			case "start":
				// Simulates launchd crash-loop: OS reports running, but service.json is never written!
				osState = "running"
			case "stop":
				osState = "stopped"
			case "uninstall":
				osState = "not_installed"
			}
			return nil
		},
		ReadDescriptorFn: func(string) map[string]any { return nil },
		// Use real defaultVerifyBus to prove fallback local config works cleanly.
	}, &buf)
	if err != nil {
		t.Fatalf("Setup(auto fallback with crash-looping OS service) failed: %v\nlog:\n%s", err, buf.String())
	}
	if res.Mode != "local" || !res.Ready || res.ServiceHealthy {
		t.Fatalf("expected clean fallback to local mode, got %+v", res)
	}
	if osState != "not_installed" {
		t.Fatalf("expected failed OS service to be uninstalled, final osState=%q actions=%v", osState, actions)
	}
	if strings.Join(actions, ",") != "install,start,stop,uninstall" {
		t.Fatalf("expected [install,start,stop,uninstall], got %v", actions)
	}

	// Also verify explicit --mode service failure cleans up OS service and does NOT overwrite existing config.json.
	tmp2 := t.TempDir()
	home2 := filepath.Join(tmp2, "home")
	root2 := filepath.Join(home2, ".local", "state", "agent-bus")
	cfgDir2 := filepath.Join(home2, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir2, 0o700)
	env2 := map[string]string{
		"HOME":            home2,
		"XDG_CONFIG_HOME": filepath.Join(home2, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home2, ".local", "state"),
	}
	cfgPath2 := filepath.Join(cfgDir2, "config.json")
	origCfg2 := []byte("{\n  \"routes\": [\n    \"slack\"\n  ],\n  \"adapters\": {\n    \"slack\": {\n      \"type\": \"slack\"\n    }\n  }\n}\n")
	_ = os.WriteFile(cfgPath2, origCfg2, 0o600)

	osState2 := "not_installed"
	var actions2 []string
	_, err2 := Setup(ctx, SetupOptions{
		Service:       Options{CWD: tmp2, Env: env2, Root: root2},
		Mode:          "service",
		HealthTimeout: 50 * time.Millisecond,
		PollInterval:  10 * time.Millisecond,
		ProbePortFn:   func(host string, port int) error { return nil },
		ServiceStatusFn: func(opts Options) (string, error) {
			return osState2, nil
		},
		ServiceControlFn: func(opts Options, action string) error {
			actions2 = append(actions2, action)
			switch action {
			case "install":
				osState2 = "stopped"
			case "start":
				osState2 = "running"
			case "stop":
				osState2 = "stopped"
			case "uninstall":
				osState2 = "not_installed"
			}
			return nil
		},
		ReadDescriptorFn: func(string) map[string]any { return nil },
	}, nil)
	if err2 == nil || !buserr.HasCode(err2, "service_unhealthy") {
		t.Fatalf("expected service_unhealthy on explicit mode=service timeout, got %v", err2)
	}
	if osState2 != "not_installed" || strings.Join(actions2, ",") != "install,start,stop,uninstall" {
		t.Fatalf("expected failed explicit service install cleaned up, osState=%q actions=%v", osState2, actions2)
	}
	gotCfg2, _ := os.ReadFile(cfgPath2)
	if !bytes.Equal(origCfg2, gotCfg2) {
		t.Fatalf("failed explicit mode=service must never clobber existing config.json!\nbefore:\n%s\nafter:\n%s", string(origCfg2), string(gotCfg2))
	}
}

func TestConfigBackupCreatedOnMutationAndSkippedWhenIdentical(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	cfgPath := filepath.Join(cfgDir, "config.json")
	orig := []byte("{\n  \"routes\": [\"slack\"],\n  \"adapters\": {\"slack\": {\"type\": \"slack\"}}\n}\n")
	if err := os.WriteFile(cfgPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	// Mutating via WriteTrustedProfile creates a 0600 backup containing original bytes.
	if _, err := WriteTrustedProfile(Options{Env: env, Root: root, Namespace: "default"}, "tls://127.0.0.1:4222", ""); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(cfgPath + ".bak-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup after mutation, got %v (err=%v)", backups, err)
	}
	bakRaw, err := os.ReadFile(backups[0])
	if err != nil || !bytes.Equal(bakRaw, orig) {
		t.Fatalf("backup content mismatch: err=%v got=%q want=%q", err, string(bakRaw), string(orig))
	}
	info, err := os.Stat(backups[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected backup mode 0600, got %v (err=%v)", info.Mode().Perm(), err)
	}

	// Identical WriteTrustedProfile call creates NO extra backup.
	if _, err := WriteTrustedProfile(Options{Env: env, Root: root, Namespace: "default"}, "tls://127.0.0.1:4222", ""); err != nil {
		t.Fatal(err)
	}
	backups2, _ := filepath.Glob(cfgPath + ".bak-*")
	if len(backups2) != 1 {
		t.Fatalf("expected no duplicate backup on identical rewrite, got %v", backups2)
	}

	// Mutating via WriteLocalProfile creates a second backup.
	if _, err := WriteLocalProfile(Options{Env: env, Root: root}); err != nil {
		t.Fatal(err)
	}
	backups3, _ := filepath.Glob(cfgPath + ".bak-*")
	if len(backups3) != 2 {
		t.Fatalf("expected 2 backups after switching to local profile, got %v", backups3)
	}
}

func TestWriteTrustedProfile_DoesNotLeakLocalCAOrExternalAuthAcrossModeSwitch(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}
	localCA := filepath.Join(root, "tls", "ca.pem")

	// 1. Simulate initial SessionStart auto-bootstrap writing local embedded NATS with local self-signed CA.
	written, err := WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "bus",
	}, "tls://127.0.0.1:4222", localCA)
	if err != nil {
		t.Fatalf("initial local WriteTrustedProfile failed: %v", err)
	}

	// 2. Switch to an external public-CA TLS broker without --ca-file: stale local CA must NOT be inherited!
	_, err = WriteTrustedProfile(Options{
		Env:          env,
		Root:         root,
		Namespace:    "bus",
		ExternalNATS: "tls://public.broker.example:4222",
		TokenEnv:     "TEAM_NATS_TOKEN",
	}, "tls://public.broker.example:4222", "")
	if err != nil {
		t.Fatalf("external switch WriteTrustedProfile failed: %v", err)
	}
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	ads := doc["adapters"].(map[string]any)
	protoDoc := doc["protocol"].(map[string]any)
	assertNatsBlockFields(t, "adapters.nats", ads["nats"].(map[string]any),
		"tls://public.broker.example:4222", false, "", "TEAM_NATS_TOKEN", "", "", "")
	assertNatsBlockFields(t, "directory", doc["directory"].(map[string]any),
		"tls://public.broker.example:4222", false, "", "TEAM_NATS_TOKEN", "", "", "")
	assertNatsBlockFields(t, "mailbox", doc["mailbox"].(map[string]any),
		"tls://public.broker.example:4222", true, "", "TEAM_NATS_TOKEN", "", "", "")
	assertNatsBlockFields(t, "protocol.registry", protoDoc["registry"].(map[string]any),
		"tls://public.broker.example:4222", false, "", "TEAM_NATS_TOKEN", "", "", "")

	// 3. Switching from external broker with custom CA to plain non-TLS nats:// must drop tls.ca_file.
	_, err = WriteTrustedProfile(Options{
		Env:          env,
		Root:         root,
		Namespace:    "bus",
		ExternalNATS: "tls://private.broker.example:4222",
		CAFile:       "/etc/certs/private-ca.pem",
		TokenEnv:     "TEAM_NATS_TOKEN",
	}, "tls://private.broker.example:4222", "/etc/certs/private-ca.pem")
	if err != nil {
		t.Fatalf("private external WriteTrustedProfile failed: %v", err)
	}
	_, err = WriteTrustedProfile(Options{
		Env:          env,
		Root:         root,
		Namespace:    "bus",
		ExternalNATS: "nats://plain.broker.example:4222",
	}, "nats://plain.broker.example:4222", "")
	if err != nil {
		t.Fatalf("plain external WriteTrustedProfile failed: %v", err)
	}
	rawPlain, _ := os.ReadFile(written)
	var docPlain map[string]any
	_ = json.Unmarshal(rawPlain, &docPlain)
	adsPlain := docPlain["adapters"].(map[string]any)
	assertNatsBlockFields(t, "adapters.nats(plain)", adsPlain["nats"].(map[string]any),
		"nats://plain.broker.example:4222", false, "", "TEAM_NATS_TOKEN", "", "", "")

	// 4. Switching from external broker back to local embedded service must NOT inherit stale external token/auth.
	_, err = WriteTrustedProfile(Options{
		Env:       env,
		Root:      root,
		Namespace: "bus",
	}, "tls://127.0.0.1:4222", localCA)
	if err != nil {
		t.Fatalf("switch back to local WriteTrustedProfile failed: %v", err)
	}
	rawLocal, _ := os.ReadFile(written)
	var docLocal map[string]any
	_ = json.Unmarshal(rawLocal, &docLocal)
	adsLocal := docLocal["adapters"].(map[string]any)
	assertNatsBlockFields(t, "adapters.nats(local)", adsLocal["nats"].(map[string]any),
		"tls://127.0.0.1:4222", false, localCA, "", "", "", "")
}

func TestDetachedServiceStartRestartPreservesDescriptorPortAndVerifiesHealth(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	prevHooks := mcpControlHooksOverride
	t.Cleanup(func() { mcpControlHooksOverride = prevHooks })

	// 1. Detached restart/start must hydrate fallback port (14222), namespace, wire_codec, and tls=false from service.json.
	var capturedOpts []Options
	desc := map[string]any{
		"running":    true,
		"healthy":    true,
		"pid":        4100,
		"mode":       "embedded",
		"nats_url":   "nats://127.0.0.1:14222",
		"tls":        false,
		"namespace":  "customns",
		"wire_codec": "json-v1",
	}
	nextPID := 4200
	mcpControlHooksOverride = &controlHooks{
		statusFn:  func(Options) (string, error) { return "unsupported", errors.New("no systemd") },
		controlFn: func(Options, string) (string, error) { return "Agent Bus Runtime", errors.New("no os service manager") },
		startDetachedFn: func(o Options) (int, error) {
			capturedOpts = append(capturedOpts, o)
			nextPID++
			desc = map[string]any{
				"running":    true,
				"healthy":    true,
				"pid":        nextPID,
				"mode":       "embedded",
				"nats_url":   fmt.Sprintf("nats://127.0.0.1:%d", o.Port),
				"tls":        !o.NoTLS,
				"namespace":  o.Namespace,
				"wire_codec": o.WireCodec,
			}
			return nextPID, nil
		},
		stopDetachedFn: func(string) error {
			desc["running"] = false
			desc["healthy"] = false
			return nil
		},
		readDescriptorFn: func(string) map[string]any { return desc },
	}

	resRestart, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "restart", "root": root})
	if err != nil {
		t.Fatalf("detached restart failed: %v", err)
	}
	if len(capturedOpts) != 1 {
		t.Fatalf("expected 1 detached start call, got %d", len(capturedOpts))
	}
	got := capturedOpts[0]
	if got.Port != 14222 || !got.NoTLS || got.Namespace != "customns" || got.WireCodec != "json-v1" {
		t.Fatalf("detached restart failed to preserve descriptor settings: port=%d noTLS=%v ns=%q codec=%q", got.Port, got.NoTLS, got.Namespace, got.WireCodec)
	}
	mRes := resRestart.(map[string]any)
	if mRes["ok"] != true || mRes["pid"] != 4201 {
		t.Fatalf("unexpected restart result: %+v", mRes)
	}

	// 2. When spawned detached daemon dies immediately (e.g. port in use), start must NOT falsely return ok:true.
	deadDesc := map[string]any{
		"running":    false,
		"healthy":    false,
		"pid":        4100,
		"mode":       "embedded",
		"nats_url":   "tls://127.0.0.1:14222",
		"last_error": "cannot bind embedded NATS on 127.0.0.1:14222: address already in use",
	}
	mcpControlHooksOverride = &controlHooks{
		statusFn:         func(Options) (string, error) { return "unsupported", errors.New("no systemd") },
		controlFn:        func(Options, string) (string, error) { return "Agent Bus Runtime", errors.New("no os service manager") },
		startDetachedFn:  func(Options) (int, error) { return 99999999, nil },
		stopDetachedFn:   func(string) error { return nil },
		readDescriptorFn: func(string) map[string]any { return deadDesc },
	}
	if _, err := MCPServiceControl(ctx, tmp, env, map[string]any{"action": "start", "root": root}); err == nil {
		t.Fatal("expected detached start to fail when spawned process dies immediately with last_error")
	} else if !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("expected error to include last_error detail, got: %v", err)
	}
}

func TestSetupOperatorInteractiveAndFlags(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	gitCfgPath := filepath.Join(tmp, "gitconfig")
	if err := os.WriteFile(gitCfgPath, []byte("[user]\n\tname = Taylor Setup\n\temail = taylor@example.com\n"), 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}
	env := map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"GIT_CONFIG_GLOBAL":   gitCfgPath,
		"GIT_CONFIG_NOSYSTEM": "1",
	}

	// 1. Interactive first-time setup (without --json/--non-interactive) pre-fills git defaults and respects email [y/N].
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(ctx, []string{"setup", "--mode", "local", "--root", root}, cli.Runtime{
		CWD:          tmp,
		Env:          env,
		Stdin:        strings.NewReader("\n\n\n"),
		Stdout:       &outBuf,
		Stderr:       &errBuf,
		SetupHandler: SetupCLIHandler,
	})
	if code != cli.ExitOK {
		t.Fatalf("interactive setup failed code=%d out=%s err=%s", code, outBuf.String(), errBuf.String())
	}
	raw1, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after interactive setup: %v", err)
	}
	var doc1 map[string]any
	_ = json.Unmarshal(raw1, &doc1)
	op1, _ := doc1["operator"].(map[string]any)
	if op1 == nil || op1["name"] != "Taylor Setup" || op1["handle"] != "taylor-setup" {
		t.Fatalf("expected git-prefilled operator saved by setup, got %+v", op1)
	}
	if _, hasEmail := op1["email"]; hasEmail {
		t.Fatalf("expected email omitted when user accepted default [y/N], got %+v", op1)
	}

	// 2. Non-interactive setup with --operator-from-git --share-email explicitly persists email and returns operator in JSON.
	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"setup", "--mode", "local", "--root", root, "--non-interactive", "--operator-from-git", "--share-email", "--json"}, cli.Runtime{
		CWD:          tmp,
		Env:          env,
		Stdout:       &outBuf,
		Stderr:       &errBuf,
		SetupHandler: SetupCLIHandler,
	})
	if code != cli.ExitOK {
		t.Fatalf("non-interactive setup --operator-from-git failed code=%d out=%s err=%s", code, outBuf.String(), errBuf.String())
	}
	var resJSON map[string]any
	if err := json.Unmarshal(outBuf.Bytes(), &resJSON); err != nil {
		t.Fatalf("parse setup JSON: %v (%s)", err, outBuf.String())
	}
	op2, _ := resJSON["operator"].(map[string]any)
	if op2 == nil || op2["email"] != "taylor@example.com" || op2["handle"] != "taylor-setup" {
		t.Fatalf("expected operator with shared email in setup JSON, got %+v", op2)
	}
}
