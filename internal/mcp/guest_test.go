package mcp

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

func TestInviteAcceptMCP(t *testing.T) {
	cwd := t.TempDir()
	dir := filepath.Join(cwd, "user")
	env := map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": "user/config.json", "AGENT_BUS_PROFILE": "original"}
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{
		"invitation": testInviteJSON, "trust_server": testInviteURL, "login": "guest", "agent": "guest-dev",
		"name": "Guest User", "person_profile": "person", "agent_profile": "worker", "peers": []any{"host"},
		"ca_file": filepath.Base(cert.CAFile), "password_env": "AGENT_BUS_INVITE_TEAM_PASSWORD",
	}
	for field, val := range map[string]string{"ca_file": "../other.pem", "password_env": "HOME", "password": "invalid", "config": "other", "handle": "other"} {
		bad := maps.Clone(args)
		bad[field] = val
		if _, _, rpc := callToolJSON(t, srv, env, "invite_accept", bad); rpc == nil {
			t.Fatalf("accepted unsafe %s", field)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "profiles")); !os.IsNotExist(err) {
		t.Fatal("invalid request wrote profiles")
	}
	before := maps.Clone(env)
	for _, created := range []bool{true, false} {
		text, failed, rpc := callToolJSON(t, srv, env, "invite_accept", args)
		var result invitation.GuestResult
		if failed || rpc != nil || json.Unmarshal([]byte(text), &result) != nil || result.Connected || result.RoomJoined ||
			result.Person.Created != created || result.Agent.Created != created || result.Person.Profile != "person" || result.Agent.Profile != "worker" ||
			!strings.Contains(result.Person.MCP, "--as-operator --agent guest") || strings.Contains(text, dir) || !maps.Equal(env, before) {
			t.Fatalf("unexpected accept response: %s, %v", text, rpc)
		}
	}
	for _, profile := range []string{"person", "worker"} {
		data, err := os.ReadFile(filepath.Join(dir, "profiles", profile+".json"))
		var p invitation.Profile
		if err != nil || json.Unmarshal(data, &p) != nil || p.Mailbox.TLS.CAFile != cert.CAFile || p.Mailbox.PasswordEnv != args["password_env"] {
			t.Fatalf("wrong trust settings for %s", profile)
		}
	}
}

func TestInviteAcceptConnectionRequiresIndependentConsent(t *testing.T) {
	cwd := t.TempDir()
	env := map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": filepath.Join(cwd, "config.json")}
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	args := map[string]any{
		"invitation": testInviteJSON, "trust_server": testInviteURL, "login": "guest", "name": "Guest User",
		"agent": "guest-dev", "namespace": "bus", "room": "review", "connect": true,
	}
	reject := func(want string) {
		t.Helper()
		text, failed, rpc := callToolJSON(t, srv, env, "invite_accept", args)
		if !failed || rpc != nil || !strings.Contains(text, want) {
			t.Fatalf("expected rejection %q, got %s, %v", want, text, rpc)
		}
	}
	reject("AGENT_BUS_INVITE_SERVER")
	env["AGENT_BUS_INVITE_SERVER"] = "tls://other.example.test:4222"
	reject("AGENT_BUS_INVITE_SERVER")
	env["AGENT_BUS_INVITE_SERVER"] = testInviteURL
	delete(args, "room")
	reject("confirm")
	args["room"] = "review"
	delete(args, "namespace")
	reject("confirm")
	if files, err := os.ReadDir(cwd); err != nil || len(files) != 0 {
		t.Fatal("missing trust confirmation changed local files")
	}
	args["namespace"] = "bus"
	reject("credential pickup")
	args["connect"] = false
	result := localToolResult[invitation.GuestResult](t, srv, "invite_accept", args)
	if result.Person.Created || result.Agent.Created || result.Connected || result.RoomJoined {
		t.Fatal("credential failure lost saved profiles or false requested live access")
	}
}
