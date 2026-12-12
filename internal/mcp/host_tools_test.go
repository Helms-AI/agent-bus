package mcp

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/onboarding/host"
)

func TestHostToolsRequirePinnedLaunch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.json")
	cfg := host.Config{Name: "example", Owner: "owner", Namespace: "demo", Room: "development", StateDir: filepath.Join(dir, "private"), ServerName: "example.test", Listen: "127.0.0.1:4455", LocalAgents: []string{"reviewer"}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir}
	srv := NewServer(ServerOptions{CWD: dir, Env: env})
	env["AGENT_BUS_HOST_CONFIG"] = path
	if _, failed, _ := callToolJSON(t, srv, env, "host_status", map[string]any{}); !failed {
		t.Fatal("accepted a descriptor injected after launch")
	}
	srv = NewServer(ServerOptions{CWD: dir, Env: env})
	report := localToolResult[host.Status](t, srv, "host_status", map[string]any{})
	if report.State != "unconfigured" || report.Ready || report.Room != cfg.Room {
		t.Fatalf("incorrect status: %v", report)
	}
	input := map[string]any{"login": "visitor", "agents": []any{"guest-agent"}, "namespace": "demo", "room": "development"}
	for _, extra := range []map[string]any{{}, {"confirm": true}, {"config": path}, {"namespace": "other"}, {"room": "other"}, {"agents": []any{"../invalid"}}, {"login": "owner"}} {
		args := maps.Clone(input)
		maps.Copy(args, extra)
		if _, failed, rpc := callToolJSON(t, srv, env, "invite_provision", args); !failed && rpc == nil {
			t.Fatalf("accepted request %v", args)
		}
	}
	if _, e := os.Lstat(cfg.StateDir); !os.IsNotExist(e) {
		t.Fatal("MCP initialized an unavailable host")
	}
}
