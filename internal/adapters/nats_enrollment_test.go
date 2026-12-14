package adapters

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func fixtureNatsAdapter(t *testing.T, options NatsOptions) *NatsAdapter {
	t.Helper()
	adapter, err := NewNatsAdapter(options)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func TestNatsEnrollmentRequiresProvisioningOutsideUnauthenticatedLoopback(t *testing.T) {
	cases := []struct {
		name    string
		config  natsutil.ClientConfig
		env     map[string]string
		allowed bool
	}{
		{name: "default loopback", allowed: true},
		{name: "explicit loopback failover", config: natsutil.ClientConfig{Servers: []string{
			"nats://localhost:4222", "nats://127.0.0.1:4333", "nats://[::1]:4222",
		}}, allowed: true},
		{name: "remote failover", config: natsutil.ClientConfig{Servers: []string{
			"nats://127.0.0.1:4222", "nats://broker.example:4222",
		}}},
		{name: "invalid address", config: natsutil.ClientConfig{Servers: []string{"nats://%"}}},
		{name: "token configured", config: natsutil.ClientConfig{TokenEnv: "FIXTURE_BROKER_TOKEN"}},
		{name: "user variable configured", config: natsutil.ClientConfig{UserEnv: "FIXTURE_BROKER_USER"}},
		{name: "password variable configured", config: natsutil.ClientConfig{PasswordEnv: "FIXTURE_BROKER_PASSWORD"}},
		{name: "credentials file configured", config: natsutil.ClientConfig{CredsFile: "fixture.creds"}},
		{name: "login present", env: map[string]string{"AGENT_BUS_NATS_USER": "operator"}},
		{name: "password present", env: map[string]string{"AGENT_BUS_NATS_PASSWORD": "demo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := fixtureNatsAdapter(t, NatsOptions{Agent: "reviewer", Config: tc.config, Env: tc.env})
			if adapter.Principal() != "reviewer" {
				t.Fatalf("unexpected default principal %q", adapter.Principal())
			}
			result, err := adapter.Mint("joining-agent", "review", nil)
			if tc.allowed {
				if err != nil || result == nil || len(result.Credentials) != 0 {
					t.Fatalf("anonymous loopback mint returned unexpected credentials or error: %v", err)
				}
			} else if result != nil || !buserr.HasCode(err, "credential_missing") {
				t.Fatalf("mint should require per-agent provisioning: %v", err)
			}
		})
	}
}

func TestNatsEnrollmentLoadsOnlyProvisionedAgentCredentials(t *testing.T) {
	root := t.TempDir()
	adapter := fixtureNatsAdapter(t, NatsOptions{
		Agent: "administrator", Principal: "reviewer", EnrollmentCredentialsDir: root,
		Config: natsutil.ClientConfig{
			Servers: []string{"nats://broker.example:4222"}, Namespace: "review",
			UserEnv: "FIXTURE_BROKER_USER", PasswordEnv: "FIXTURE_BROKER_PASSWORD",
		},
	})
	if adapter.Principal() != "reviewer" {
		t.Fatalf("explicit principal missing: %q", adapter.Principal())
	}
	spec := adapter.CredentialSpec()
	if len(spec) != 2 || spec[0].Env != "FIXTURE_BROKER_USER" || spec[1].Env != "FIXTURE_BROKER_PASSWORD" ||
		spec[1].Kind != "secret" || spec[1].Scope != "per-agent" {
		t.Fatalf("unexpected configured credential metadata: %+v", spec)
	}
	defaultSpec := fixtureNatsAdapter(t, NatsOptions{Agent: "reviewer"}).CredentialSpec()
	if defaultSpec[0].Env != "AGENT_BUS_NATS_USER" || defaultSpec[1].Env != "AGENT_BUS_NATS_PASSWORD" {
		t.Fatalf("unexpected default credential metadata: %+v", defaultSpec)
	}

	const agent = "joining-agent"
	const demo = "demo"
	scopedFile, err := json.Marshal(map[string]string{
		"user": "joining-user", "password": demo, "unexpected": "ignored",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, natsutil.AgentToken(agent)+".json")
	cases := []struct {
		name  string
		file  string
		code  string
		creds map[string]string
	}{
		{name: "missing", code: "credential_missing"},
		{name: "malformed", file: "{", code: "bad_config"},
		{name: "empty and wrong field types", file: `{"user":"","password":17}`, code: "credential_missing"},
		{name: "user only", file: `{"user":"joining-user"}`, creds: map[string]string{"AGENT_BUS_NATS_USER": "joining-user"}},
		{name: "scoped login", file: string(scopedFile),
			creds: map[string]string{"AGENT_BUS_NATS_USER": "joining-user", "AGENT_BUS_NATS_PASSWORD": demo}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.file != "" {
				if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := adapter.Mint(agent, "review", nil)
			if tc.code != "" {
				if result != nil || !buserr.HasCode(err, tc.code) {
					t.Fatalf("mint should fail with %s: %v", tc.code, err)
				}
			} else if err != nil || result == nil || !maps.Equal(result.Credentials, tc.creds) {
				t.Fatalf("mint returned unexpected credential fields or values: %v", err)
			}
		})
	}
	if result, err := adapter.Mint("other-agent", "review", nil); result != nil || !buserr.HasCode(err, "credential_missing") {
		t.Fatalf("credentials should be scoped to the requested agent: %v", err)
	}

	issued, err := adapter.Issue(agent, "review", func(key string) string {
		if key == "NATS_USER" {
			return "legacy-user"
		}
		return ""
	})
	if err != nil || issued == nil || !maps.Equal(issued.Credentials, map[string]string{"NATS_USER": "legacy-user"}) {
		t.Fatalf("issue did not retain the supported legacy login field: %v", err)
	}
	raw, err := json.Marshal(issued.Config)
	if err != nil || string(raw) != `{"namespace":"review","servers":["nats://broker.example:4222"],"type":"nats"}` {
		t.Fatalf("issue did not retain the broker config: %s (%v)", raw, err)
	}
	issued, err = adapter.Issue(agent, "review", nil)
	if err != nil || issued == nil || len(issued.Credentials) != 0 {
		t.Fatalf("issue without lookup should configure the adapter without credentials: %v", err)
	}

	config, err := adapter.OnEnroll(agent, nil)
	if err != nil || config["type"] != "nats" {
		t.Fatalf("default enrollment config: %+v (%v)", config, err)
	}
	requested := map[string]any{"type": "nats", "namespace": "review"}
	config, err = adapter.OnEnroll(agent, requested)
	if err != nil || !reflect.DeepEqual(config, requested) {
		t.Fatalf("enrollment should preserve supplied config: %+v (%v)", config, err)
	}
	guidance, err := adapter.Revoke(agent)
	if err != nil || !slices.Equal(guidance.Rotate, []string{"AGENT_BUS_NATS_PASSWORD"}) ||
		len(guidance.Notes) != 1 || !strings.Contains(guidance.Notes[0], agent) {
		t.Fatalf("revocation should identify the login to remove and credential to rotate: %+v (%v)", guidance, err)
	}
}
