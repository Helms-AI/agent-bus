package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/config"
)

func profileFixture(t *testing.T, path, doc string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertProfileContents(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("unexpected change to %s: %v", path, err)
	}
}

func TestInitTargetsOnlySelectedConfig(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	env := map[string]string{"HOME": home}
	init := func(flags ...string) initResult {
		t.Helper()
		code, text, stderr := runCLITest(t, cwd, env, "", append([]string{"init", "--json"}, flags...)...)
		var result initResult
		if code != ExitOK || json.Unmarshal([]byte(text), &result) != nil {
			t.Fatalf("init: %s %s", text, stderr)
		}
		return result
	}
	base := filepath.Join(home, ".config", "agent-bus")
	baseConfig := filepath.Join(base, "config.json")
	if result := init(); result.Path != baseConfig || !result.Created {
		t.Fatalf("wrong default target: %+v", result)
	}
	const original = `{"agent":"original"}`
	profileFixture(t, baseConfig, original)
	env["AGENT_BUS_PROFILE"] = "other"
	profileFixture(t, filepath.Join(base, "profiles", "other.json"), original)
	got := init("--profile", "team", "--agent", "beta")
	target := filepath.Join(base, "profiles", "team.json")
	if !got.Created || got.Path != target || got.Root != filepath.Join(config.DefaultRoot(env, home), "profiles", "team") {
		t.Fatalf("wrong profile target: %+v", got)
	}
	env["AGENT_BUS_PROFILE"] = "team"
	profileFixture(t, target, original)
	if result := init(); result.Created || result.Path != target {
		t.Fatalf("overwrote existing profile: %+v", result)
	}
	assertProfileContents(t, target, original)
	if result := init("--force", "--agent", "replacement", "--root", "local-state"); !result.Created || result.Path != target || result.Root != filepath.Join(cwd, "local-state") {
		t.Fatalf("wrong replacement: %+v", result)
	}
	if result := init("--config", "alt/config.json"); result.Path != filepath.Join(cwd, "alt", "profiles", "team.json") || !result.Created {
		t.Fatalf("wrong explicit target: %+v", result)
	}
	assertProfileContents(t, baseConfig, original)
	assertProfileContents(t, filepath.Join(base, "profiles", "other.json"), original)
}

func TestProfileWritesRefuseAmbiguousOrLinkedTargets(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENT_BUS_CREDENTIAL_STORE": "file"}
	config := filepath.Join(home, ".config", "agent-bus", "config.json")
	const original = `{"agent":"original"}`
	profileFixture(t, config, original)
	for _, flags := range [][]string{{"--profile="}, {"--config="}, {"--profile", "../outside"}, {"--profile", "a", "--profile", "b"}} {
		if code, _, _ := runCLITest(t, home, env, "", append([]string{"init", "--force"}, flags...)...); code == ExitOK {
			t.Fatalf("accepted ambiguous destination %q", flags)
		}
	}
	for _, directory := range []bool{true, false} {
		base, other := t.TempDir(), t.TempDir()
		env["XDG_CONFIG_HOME"] = base
		profiles := filepath.Join(base, "agent-bus", "profiles")
		link, dest := profiles, other
		if !directory {
			link = filepath.Join(profiles, "team.json")
			dest = filepath.Join(other, "team.json")
		}
		profileFixture(t, filepath.Join(other, "team.json"), original)
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dest, link); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"init", "--force"}, {"enroll", "key"}} {
			if code, _, _ := runCLITest(t, home, env, "", append(args, "--profile", "team")...); code == ExitOK {
				t.Fatalf("followed linked target %s for %v", link, args)
			}
		}
		assertProfileContents(t, filepath.Join(other, "team.json"), original)
	}
	assertProfileContents(t, config, original)
}

type enrollmentOutput struct {
	PublicKey string `json:"public_key"`
	Approver  string `json:"approver"`
	Words     string `json:"words"`
	Config    string `json:"config"`
	Registry  string `json:"registry"`
}

func TestEnrollmentAcceptWritesOnlySelectedProfile(t *testing.T) {
	home, admin, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	run := func(dir string, args ...string) enrollmentOutput {
		t.Helper()
		env := map[string]string{"HOME": dir, "AGENT_BUS_CREDENTIAL_STORE": "file"}
		code, text, stderr := runCLITest(t, cwd, env, "", append(args, "--json")...)
		var result enrollmentOutput
		if code != ExitOK || json.Unmarshal([]byte(text), &result) != nil {
			t.Fatalf("enrollment failed: %s", stderr)
		}
		return result
	}
	base := filepath.Join(home, ".config", "agent-bus")
	const other = `{"agent":"unrelated"}`
	profileFixture(t, filepath.Join(base, "config.json"), other)
	profileFixture(t, filepath.Join(base, "profiles", "registry.json"), other)
	profileFixture(t, filepath.Join(admin, ".config", "agent-bus", "config.json"), `{"agent":"owner","registry":{"approvers":["owner"],"agents":{"owner":{"may_send":"*"}}}}`)
	run(home, "init", "--profile", "team", "--agent", "beta")
	key := run(admin, "enroll", "key")
	requestFile, grantFile := filepath.Join(cwd, "request"), filepath.Join(cwd, "grant")
	request := run(home, "--profile", "team", "enroll", "request", "--to", key.Approver, "--approver-key", key.PublicKey, "--out", requestFile, "--adapters", "local")
	approve := append([]string{"enroll", "approve"}, strings.Fields(request.Words)...)
	run(admin, append(approve, "--in", requestFile, "--out", grantFile, "--adapters", "local")...)
	result := run(home, "--profile", "team", "enroll", "accept", "--in", grantFile, "--approver-key", key.PublicKey)
	if result.Config != filepath.Join(base, "profiles", "team.json") || result.Registry != filepath.Join(base, "profiles", "registries", "team.json") {
		t.Fatalf("wrong grant paths: %q and %q", result.Config, result.Registry)
	}
	loaded, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: map[string]string{"HOME": home, "AGENT_BUS_PROFILE": "team"}})
	if err != nil || loaded.Provenance["registry.agents"] != result.Registry {
		t.Fatalf("accepted registry was not reloaded: %v", err)
	}
	assertProfileContents(t, filepath.Join(base, "config.json"), other)
	assertProfileContents(t, filepath.Join(base, "profiles", "registry.json"), other)
}
