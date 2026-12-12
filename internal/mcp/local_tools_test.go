package mcp

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/spi"
	"github.com/ryanhelms/agent-bus/internal/version"
)

// Send JSON-RPC fixtures through the public schema and decode the wire result.
func localToolResult[T any](t *testing.T, srv *Server, name string, args map[string]any) T {
	t.Helper()
	text, failed, rpc := callToolJSON(t, srv, srv.opts.Env, name, args)
	var out T
	if failed || rpc != nil || json.Unmarshal([]byte(text), &out) != nil {
		t.Fatalf("%s: unexpected result %s, %v", name, text, rpc)
	}
	return out
}

func readLocalFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestMCPLocalVersion(t *testing.T) {
	home := t.TempDir()
	srv := NewServer(ServerOptions{CWD: home, Env: map[string]string{"HOME": home}})
	if got := localToolResult[version.Info](t, srv, "version", map[string]any{}); !reflect.DeepEqual(got, version.Descriptor()) {
		t.Fatalf("MCP metadata differs from CLI: %+v", got)
	}
	if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
		t.Fatalf("version query changed local state: %v, %v", files, err)
	}
}

type localProfile struct {
	Agent    string                 `json:"agent"`
	Root     string                 `json:"root"`
	Routes   []string               `json:"routes"`
	Operator *identity.OperatorInfo `json:"operator"`
}

func TestMCPLocalInitProfile(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	delete(env, "AGENT_BUS_ROOT")
	base := readLocalFile(t, env["AGENT_BUS_CONFIG"])
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	args := map[string]any{"profile": "review", "agent": "reviewer"}
	first := localToolResult[config.InitResult](t, srv, "init", args)
	path := filepath.Join(filepath.Dir(env["AGENT_BUS_CONFIG"]), "profiles", "review.json")
	if !first.Created || first.Agent != "reviewer" || first.Path != path || first.Root != filepath.Join(root, "profiles", "review") {
		t.Fatalf("unexpected profile result: %+v", first)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("profile not private: %v, %v", info, err)
	}
	original := readLocalFile(t, path)
	var profile localProfile
	if json.Unmarshal([]byte(original), &profile) != nil || profile.Agent != first.Agent || profile.Root != first.Root || !slices.Equal(profile.Routes, []string{"local"}) {
		t.Fatalf("unexpected profile: %+v", profile)
	}
	args["agent"] = "replacement"
	second := localToolResult[config.InitResult](t, srv, "init", args)
	if second.Created || second.Path != path || readLocalFile(t, path) != original {
		t.Fatal("init replaced an existing profile without force")
	}
	args["force"] = true
	if replaced := localToolResult[config.InitResult](t, srv, "init", args); !replaced.Created || replaced.Agent != "replacement" || readLocalFile(t, path) == original {
		t.Fatal("explicit replacement was not applied")
	}
	bound := maps.Clone(env)
	bound["AGENT_BUS_PROFILE"] = "other"
	if _, failed, rpc := callToolJSON(t, srv, bound, "init", args); !failed || rpc != nil {
		t.Fatal("bound connection accepted another profile")
	}
	if readLocalFile(t, env["AGENT_BUS_CONFIG"]) != base {
		t.Fatal("profile initialization changed the base configuration")
	}
	for _, invalid := range []map[string]any{{"profile": "../escape"}, {"agent": "bad name"}, {"root": cwd}} {
		if _, _, rpc := callToolJSON(t, srv, env, "init", invalid); rpc == nil {
			t.Fatalf("accepted invalid init arguments %v", invalid)
		}
	}
}

type localOperatorResult struct {
	Configured bool                   `json:"configured"`
	Cleared    bool                   `json:"cleared"`
	ConfigPath string                 `json:"config_path"`
	Operator   *identity.OperatorInfo `json:"operator"`
}

func TestMCPLocalOperatorConsent(t *testing.T) {
	cwd := t.TempDir()
	env := map[string]string{
		"HOME": cwd, "AGENT_BUS_CONFIG": "config.json", "AGENT_BUS_PROFILE": "review",
		"GIT_CONFIG_GLOBAL": filepath.Join(cwd, "gitconfig"), "GIT_CONFIG_NOSYSTEM": "1",
	}
	const privateEmail = "unshared@example.org"
	if err := os.WriteFile(env["GIT_CONFIG_GLOBAL"], []byte("[user]\n name = Sample Reviewer\n email = "+privateEmail+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	first := localToolResult[config.InitResult](t, srv, "init", map[string]any{"agent": "reviewer"})
	if first.Path != filepath.Join(cwd, "profiles", "review.json") {
		t.Fatalf("unexpected bound profile path: %s", first.Path)
	}
	for _, args := range []map[string]any{
		{"name": "Sample Reviewer", "handle": "sample-reviewer"},
		{"from_git": true},
		{"from_git": true, "share_email": true},
		{"clear": true},
	} {
		text, failed, rpc := callToolJSON(t, srv, env, "identity_set_operator", args)
		var result localOperatorResult
		if failed || rpc != nil || json.Unmarshal([]byte(text), &result) != nil || result.ConfigPath != first.Path {
			t.Fatalf("incorrect operator destination: %s, %v", text, rpc)
		}
		saved := readLocalFile(t, first.Path)
		var profile localProfile
		if json.Unmarshal([]byte(saved), &profile) != nil || profile.Agent != first.Agent || profile.Root != first.Root || !reflect.DeepEqual(profile.Operator, result.Operator) {
			t.Fatalf("unexpected operator profile: %+v", profile)
		}
		if args["clear"] == true {
			if result.Configured || !result.Cleared || result.Operator != nil || strings.Contains(saved, `"operator"`) {
				t.Fatal("clearing left operator fields behind")
			}
		} else if !result.Configured || result.Operator == nil || result.Operator.Handle != "sample-reviewer" {
			t.Fatal("operator was not configured")
		}
		if args["share_email"] == true {
			if result.Operator.Email != privateEmail {
				t.Fatal("explicit email consent was ignored")
			}
		} else if strings.Contains(text, privateEmail) || strings.Contains(saved, privateEmail) {
			t.Fatal("Git email escaped into MCP or a profile without consent")
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, "config.json")); !os.IsNotExist(err) || env["AGENT_BUS_CONFIG"] != "config.json" {
		t.Fatal("operator changes affected the base configuration or host environment")
	}
}

func TestMCPLocalRejectProfileSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		return // Directory symlink creation requires additional privileges.
	}
	for _, link := range []string{"directory", "file"} {
		t.Run(link, func(t *testing.T) {
			cwd, outside := t.TempDir(), t.TempDir()
			env := map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": filepath.Join(cwd, "config.json"), "AGENT_BUS_PROFILE": "review"}
			srv := NewServer(ServerOptions{CWD: cwd, Env: env})
			target := filepath.Join(outside, "review.json")
			const prior = `{"operator":{"handle":"outside"}}`
			if err := os.WriteFile(target, []byte(prior), 0o600); err != nil {
				t.Fatal(err)
			}
			profiles := filepath.Join(cwd, "profiles")
			if link == "directory" {
				if err := os.Symlink(outside, profiles); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(profiles, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(profiles, "review.json")); err != nil {
					t.Fatal(err)
				}
			}
			for name, args := range map[string]map[string]any{"init": {"force": true}, "identity_set_operator": {"clear": true}} {
				if _, failed, rpc := callToolJSON(t, srv, env, name, args); !failed || rpc != nil || readLocalFile(t, target) != prior {
					t.Fatalf("%s did not reject the linked %s", name, link)
				}
			}
		})
	}
}

func TestMCPLocalSPIRegistry(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	env["HARNESS_SPI_HOME"] = t.TempDir()
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	for _, name := range []string{"spi_register", "spi_status", "spi_unregister"} {
		for _, key := range []string{"command", "args", "exec", "health_path", "spi_home", "provider"} {
			if _, _, rpc := callToolJSON(t, srv, env, name, map[string]any{key: "override"}); rpc == nil {
				t.Fatalf("%s accepted a %s override", name, key)
			}
		}
	}
	disabled := maps.Clone(env)
	disabled["HARNESS_SPI_NO_REGISTER"] = "1"
	if _, failed, rpc := callToolJSON(t, srv, disabled, "spi_register", map[string]any{}); !failed || rpc != nil {
		t.Fatal("host registry write restriction was ignored")
	}
	if entries, err := os.ReadDir(env["HARNESS_SPI_HOME"]); err != nil || len(entries) != 0 {
		t.Fatalf("a rejected call changed the registry: %v, %v", entries, err)
	}
	providers := map[string]string{
		spi.ContractAgentMessaging: "agent-bus", spi.ContractContextProvider: "agent-bus",
		spi.ContractPolicyGuard: "agent-bus-guard", spi.ContractDLPSanitizer: "agent-bus-dlp",
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	registered := localToolResult[spi.Registration](t, srv, "spi_register", map[string]any{})
	if !registered.OK || len(registered.Files) != len(providers) {
		t.Fatalf("unexpected registration: %+v", registered)
	}
	if _, failed, rpc := callToolJSON(t, srv, disabled, "spi_unregister", map[string]any{}); !failed || rpc != nil {
		t.Fatal("host registry removal restriction was ignored")
	}
	status := localToolResult[spi.RegistryStatus](t, srv, "spi_status", map[string]any{})
	if status.SPIHome != env["HARNESS_SPI_HOME"] {
		t.Fatal("SPI lookup escaped the isolated home")
	}
	for contract, id := range providers {
		path := filepath.Join(spi.ContractProvidersDir(contract, env), id+".json")
		var desc spi.ProviderDescriptor
		if !slices.Contains(registered.Files, path) || json.Unmarshal([]byte(readLocalFile(t, path)), &desc) != nil || desc.Contract != contract || desc.ID != id {
			t.Fatalf("missing or incorrect descriptor: %s", path)
		}
		command := desc.Exec
		if desc.Transports != nil {
			command = desc.Transports.Exec
		}
		if command == nil || command.Command != exe || !slices.Equal(command.Args, []string{"spi", "exec"}) || len(command.Env) != 0 || desc.Health == nil || desc.Health.Path != exe {
			t.Fatalf("unexpected command in %s", path)
		}
		candidates := status.Contracts[contract].Candidates
		if len(candidates) != 1 || candidates[0].ID != id || candidates[0].Status != "eligible" {
			t.Fatalf("provider not resolved for %s: %+v", contract, candidates)
		}
	}
	other := filepath.Join(spi.ContractProvidersDir(spi.ContractAgentMessaging, env), "other.json")
	if err := os.WriteFile(other, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed := localToolResult[spi.Removal](t, srv, "spi_unregister", map[string]any{})
	if !removed.OK || len(removed.Removed) != len(providers) {
		t.Fatalf("unexpected removal: %+v", removed)
	}
	for _, path := range registered.Files {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected descriptor after removal: %s", path)
		}
	}
	if again := localToolResult[spi.Removal](t, srv, "spi_unregister", map[string]any{}); !again.OK || len(again.Removed) != 0 || readLocalFile(t, other) != "{}" {
		t.Fatal("repeat removal changed unrelated providers")
	}
}
