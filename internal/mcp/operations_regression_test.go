package mcp

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/config"
)

func TestDisabledOperationsRejectWithoutHostCallback(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: env})
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"setup_configure", map[string]any{"mode": "local"}},
		{"service_control", map[string]any{"action": "start"}},
		{"service_logs", map[string]any{"lines": 10}},
		{"update_check", map[string]any{}},
		{"update_apply", map[string]any{"dry_run": true}},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			result, isErr, rpcErr := callToolJSON(t, server, env, tc.tool, tc.args)
			if rpcErr != nil || !isErr || !strings.Contains(result, tc.tool+" is not enabled") {
				t.Fatalf("unexpected disabled tool result: text=%q error=%v rpc=%+v", result, isErr, rpcErr)
			}
		})
	}
}

func TestMCPNATSConfigProjection(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	cases := []struct {
		name, config, route, server, identity, protocol string
	}{
		{
			"active adapter overrides dormant adapter",
			`{"routes":["local","nats"],"adapters":{"local":{"type":"local"},"nats":{"servers":["tls://selected.example.test:4222"]},"a-dormant":{"type":"nats","servers":["tls://unused.example.test:4222"]}},"directory":{"bucket":"active_identities"},"identity":{"directory":{"bucket":"nested_identities"}},"protocol":{"registry":{"bucket":"active_revisions"}}}`,
			"nats", "tls://selected.example.test:4222", "active_identities", "active_revisions",
		},
		{
			"dormant adapters are considered in stable order",
			`{"routes":["local"],"adapters":{"local":{"type":"local"},"z-dormant":{"type":"nats","servers":["tls://unused.example.test:4222"]},"a-dormant":{"type":"nats","servers":["tls://selected.example.test:4222"]}},"identity":{"directory":{"bucket":"nested_identities"}}}`,
			"a-dormant", "tls://selected.example.test:4222", "nested_identities", "",
		},
		{
			"mailbox endpoint without adapter",
			`{"routes":["local"],"adapters":{"local":{"type":"local"}},"mailbox":{"type":"nats","servers":["tls://mailbox.example.test:4222"]}}`,
			"", "tls://mailbox.example.test:4222", "", "",
		},
		{
			"missing NATS transport",
			`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`,
			"", "", "", "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Root() != root {
				t.Fatalf("fixture escaped test root: %s", cfg.Root())
			}
			if name, _ := anyNATSAdapter(cfg); name != tc.route {
				t.Fatalf("selected adapter = %q, want %q", name, tc.route)
			}
			client, err := resolveNatsClientConfig(cfg)
			if tc.server == "" {
				if err == nil || !strings.Contains(err.Error(), "no NATS adapter") {
					t.Fatalf("missing transport returned %+v, %v", client, err)
				}
			} else if err != nil || !slices.Equal(client.Servers, []string{tc.server}) {
				t.Fatalf("client servers = %v, error %v, want only %s", client.Servers, err, tc.server)
			}
			wantIdentity := tc.identity
			if wantIdentity == "" {
				wantIdentity = resolveIdentityBucket(nil)
			}
			wantProtocol := tc.protocol
			if wantProtocol == "" {
				wantProtocol = resolveProtocolBucket(nil)
			}
			if got := resolveIdentityBucket(cfg); got != wantIdentity {
				t.Fatalf("identity bucket = %q, want %q", got, wantIdentity)
			}
			if got := resolveProtocolBucket(cfg); got != wantProtocol {
				t.Fatalf("protocol bucket = %q, want %q", got, wantProtocol)
			}
		})
	}
}

func TestOnboardingDescriptorStatusAndCredentialRedaction(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: env})
	path := filepath.Join(root, "onboarding.json")
	if readOnboardingDescriptor("") != nil || readOnboardingDescriptor(root) != nil {
		t.Fatal("an absent descriptor should not count as onboarding")
	}
	for _, invalid := range []string{"{", "null", `{"fallback_reason":"missing mode"}`} {
		if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if readOnboardingDescriptor(root) != nil {
			t.Fatalf("malformed descriptor counted as onboarding: %s", invalid)
		}
	}
	fixtureKey := strings.Join([]string{"private", "key"}, "_")
	persisted, err := json.Marshal(map[string]string{
		"mode": "local", "fallback_reason": "  fixture unavailable  ", fixtureKey: "fixture-value",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, persisted, 0o600); err != nil {
		t.Fatal(err)
	}
	text, isErr, rpcErr := callToolJSON(t, server, env, "setup_status", map[string]any{})
	type status struct {
		Onboarded bool   `json:"onboarded"`
		Mode      string `json:"mode"`
		Reason    string `json:"onboarding_fallback"`
	}
	var result status
	if err := json.Unmarshal([]byte(text), &result); err != nil || rpcErr != nil || isErr {
		t.Fatalf("setup_status failed: text=%q decode=%v error=%v rpc=%+v", text, err, isErr, rpcErr)
	}
	if !result.Onboarded || result.Mode != "local" || result.Reason != "fixture unavailable" || strings.Contains(text, "fixture-value") {
		t.Fatalf("unexpected onboarding projection: %+v", result)
	}

	const host = "selected.example.test:4222"
	external := (&url.URL{Scheme: "tls", Host: host, User: url.UserPassword("member", "fixture-value")}).String()
	if got := scrubNATSURL(external); got != "tls://selected.example.test:4222" {
		t.Fatalf("NATS address failed redaction: %s", got)
	}
	for _, address := range []string{"nats://localhost:4222", "nats://127.0.0.1:4222", "nats://[::1]:4222", "invalid"} {
		if !isLoopbackNATSURL(address) {
			t.Fatalf("unexpected non-external address classification for %q", address)
		}
	}
	if isLoopbackNATSURL("tls://selected.example.test:4222") {
		t.Fatal("external address was classified as local")
	}
	if err := rejectURLCredentials(" , tls://selected.example.test:4222 , "); err != nil {
		t.Fatalf("credential-free list was rejected: %v", err)
	}
	if err := rejectURLCredentials("tls://selected.example.test:4222, " + external); err == nil ||
		!strings.Contains(err.Error(), "must not contain literal credentials") || strings.Contains(err.Error(), "fixture-value") {
		t.Fatalf("unexpected credential rejection: %v", err)
	}
}

func TestLocalPendingRequestsOnlyPresentOwnValidEntries(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "missing")
	if result := readLocalPendingRequests(missing, "agent-a"); len(result) != 0 {
		t.Fatalf("missing directory showed pending requests: %v", result)
	}
	if err := os.Mkdir(filepath.Join(base, "directory.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(missing, filepath.Join(base, "missing.json")); err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{
		"first.json":  `{"agent":"agent-a","created_at":"2025-01-01T00:00:00Z"}`,
		"second.json": `{"agent":"agent-a","created_at":"2025-02-01T00:00:00Z"}`,
		"other.json":  `{"agent":"agent-b","created_at":"2025-03-01T00:00:00Z"}`,
		"other.txt":   `{"agent":"agent-a","created_at":"2025-04-01T00:00:00Z"}`,
		"bad.json":    `{`,
		"null.json":   `null`,
	}
	for name, fixture := range fixtures {
		if err := os.WriteFile(filepath.Join(base, name), []byte(fixture), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	own := readLocalPendingRequests(base, "agent-a")
	if len(own) != 2 || own[0]["created_at"] != "2025-02-01T00:00:00Z" || own[1]["created_at"] != "2025-01-01T00:00:00Z" {
		t.Fatalf("expected newest valid own requests first: %v", own)
	}
	all := readLocalPendingRequests(base, "")
	if len(all) != 3 || all[0]["agent"] != "agent-b" {
		t.Fatalf("expected unfiltered requests with newest first: %v", all)
	}
}
