package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCLIExplicitInvalidConfigNeverFallsBackToActiveProfile(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	f.Env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	active, err := os.ReadFile(f.Env["AGENT_BUS_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	releaseFixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(releaseFixture.Close)
	f.Env["AGENT_BUS_EXTENSION_API_BASE"] = releaseFixture.URL
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	const name = "malformed-profile.json"
	configPath := filepath.Join(f.Root, name)
	if err := os.WriteFile(configPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{"queue status", []string{"requests"}},
		{"timeout processing", []string{"timeouts", "--post"}},
		{"ack recovery", []string{"retry-acks"}},
		{"delivery retry", []string{"retry", "fixture-submission"}},
		{"message send", []string{"send", "fixture-user", "PROGRESS", "Review", "Fixture message."}},
		{"message reply", []string{"reply", "fixture-id", "Fixture reply."}},
		{"message watch", []string{"watch", "--once", "--timeout", "0"}},
		{"message wait", []string{"wait", "--timeout", "0"}},
		{"message acknowledgment", []string{"ack", "fixture-id", "--no-reply"}},
		{"message reaction", []string{"react", "fixture-id", "eyes"}},
		{"reaction inventory", []string{"reactions", "fixture-id"}},
		{"record queue read", []string{"records", "list", "--state", "pending"}},
		{"record queue claim", []string{"records", "claim"}},
		{"room creation", []string{"room", "create", "fixture-room"}},
		{"room inventory", []string{"room", "list"}},
		{"room synchronization", []string{"room", "sync", "fixture-room"}},
		{"protocol inspection", []string{"protocol", "status", "--agents"}},
		{"protocol activation", []string{"protocol", "resume"}},
		{"identity lookup", []string{"identity", "lookup", "fixture-user"}},
		{"identity listing", []string{"identity", "list"}},
		{"identity change", []string{"identity", "rename", "fixture-alias"}},
		{"enrollment inspection", []string{"enroll", "auto-status"}},
		{"enrollment pause", []string{"enroll", "auto", "--pause"}},
		{"extension inspection", []string{"extension", "installed"}},
		{"extension registry install", []string{"extension", "install", "example/fixture@v1.0.0", "--disabled"}},
		{"extension health", []string{"extension", "health", "fixture"}},
		{"extension begin", []string{"extension", "run", "fixture", "--once"}},
		{"extension supervisor", []string{"extension", "supervisor"}},
		{"extension restart", []string{"extension", "restart", "fixture"}},
		{"extension log read", []string{"extension", "logs", "fixture"}},
		{"dead-letter replay", []string{"extension", "dlq", "replay", "fixture"}},
		{"NATS namespace provision", []string{"nats", "provision"}},
		{"NATS mailbox provision", []string{"nats", "provision-mailbox", "fixture-user"}},
		{"NATS authority", []string{"nats", "serve", "--no-extensions"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--config", configPath, "--json"}, tc.args...)
			code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", args...)
			var response struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(stderr), &response); err != nil || code == ExitOK || stdout != "" ||
				!strings.Contains(response.Error.Message, name) || response.Error.Code == "" {
				t.Fatalf("invalid explicit configuration did not fail closed: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
		})
	}
	current, err := os.ReadFile(f.Env["AGENT_BUS_CONFIG"])
	if err != nil || !bytes.Equal(current, active) {
		t.Fatalf("invalid override touched the active profile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.Root, "state")); !os.IsNotExist(err) {
		t.Fatalf("rejected override created state for the active profile: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatal("an operation reached the extension release server despite invalid configuration")
	}
}
