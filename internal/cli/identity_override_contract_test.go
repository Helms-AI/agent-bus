package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIIdentityLaunchOverridesAreScopedToFixtureSession(t *testing.T) {
	base := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	sessionEnv := maps.Clone(base.Env)
	sessionEnv["AGENT_BUS_SESSION_ID"] = "separate-override-session"
	override := adminFixture{Root: base.Root, Env: sessionEnv}
	type publicSession struct {
		Address, Host, Session, Presence string
		Actor                            string            `json:"actor_kind"`
		ViewingRoom                      string            `json:"viewing_room"`
		Metadata                         map[string]string `json:"metadata"`
		Operator                         struct {
			Handle string
			Name   string
			Email  string
		}
	}
	ordinary := adminJSON[publicSession](t, base, "identity", "ensure", "--meta", "role=reviewer")
	if ordinary.Metadata["role"] != "reviewer" || ordinary.Operator.Handle != "" {
		t.Fatalf("unexpected base session before overrides: %+v", ordinary)
	}
	other := adminJSON[publicSession](t, override, "identity", "ensure", "--as-operator", "--agent", "local-operator",
		"--operator-handle", "local-operator", "--operator-email", "test-operator@example.test",
		"--viewing-room", "review", "--presence", "viewing", "--meta", "role=monitor")
	if other.Operator.Handle != "local-operator" || other.Operator.Name != "local-operator" ||
		other.Operator.Email != "test-operator@example.test" || other.Actor != "operator" ||
		other.ViewingRoom != "review" || other.Presence != "viewing" || other.Metadata["role"] != "monitor" ||
		other.Session == ordinary.Session {
		t.Fatalf("scoped identity overrides were not applied: %+v", other)
	}
	cleared := adminJSON[publicSession](t, override, "identity", "ensure", "--as-operator", "--agent", "local-operator",
		"--operator-handle", "local-operator", "--clear-viewing", "--no-meta", "--meta", "role=should-not-install")
	if cleared.Session != other.Session || cleared.ViewingRoom != "" || cleared.Presence != "active" ||
		cleared.Metadata["role"] != "monitor" {
		t.Fatalf("clear-viewing or no-meta changed the wrong state: %+v", cleared)
	}
	if current := adminJSON[publicSession](t, base, "identity", "show"); current.Session != ordinary.Session || current.Operator.Handle != "" || current.Metadata["role"] != "reviewer" {
		t.Fatalf("override leaked into another configured session: %+v", current)
	}
	for _, options := range [][]string{{"--operator-handle", "INVALID!"}, {"--meta", "missing-value"}, {"--meta", "=missing-key"}} {
		args := append([]string{"identity", "ensure", "--json"}, options...)
		code, out, logs := runCLITest(t, override.Root, override.Env, "", args...)
		if code == ExitOK || out != "" || !json.Valid([]byte(logs)) {
			t.Fatalf("invalid launch overrides were not rejected: %v result=%d, %q %q", options, code, out, logs)
		}
	}
}

func TestCLIBindingExportWritesOnlyToExplicitPrivateFile(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	type session struct {
		ID string `json:"session"`
	}
	which := adminJSON[session](t, f, "identity", "ensure")
	if which.ID == "" {
		t.Fatal("did not establish the fixture session")
	}
	dest := filepath.Join(f.Root, "exports", "binding.json")
	receipt := adminJSON[struct {
		Path string `json:"exported"`
	}](t, f, "identity", "export-binding", dest)
	if receipt.Path != dest {
		t.Fatalf("binding export returned unexpected path: %+v", receipt)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("binding file did not have private permissions: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	var binding struct {
		Version int    `json:"v"`
		Session string `json:"session"`
	}
	if err := json.Unmarshal(data, &binding); err != nil || binding.Version != 2 || binding.Session != which.ID {
		t.Fatalf("export did not include the established session: %v", err)
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "identity", "export-binding", f.Root, "--json"); code == ExitOK || stdout != "" || !strings.Contains(stderr, "directory") {
		t.Fatalf("export to directory should be rejected: %d %q %q", code, stdout, stderr)
	}
}
