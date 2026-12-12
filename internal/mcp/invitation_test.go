package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

const testInviteURL = "tls://broker.example.test:4222"
const testInviteJSON = `{"version":"agent-bus/invite/v1","server":"tls://broker.example.test:4222","namespace":"bus","room":"review"}`

func inviteWithUserInfo() string {
	return (&url.URL{Scheme: "tls", Host: "broker.example.test:4222", User: url.UserPassword("user", "private-value")}).String()
}

func TestInvitationCreateFromActiveProfile(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENT_BUS_CONFIG": "config.json", "AGENT_BUS_PROFILE": "team", "AGENT_BUS_PROJECT_SCOPE": "exact"}
	srv := NewServer(ServerOptions{CWD: home, Env: env})
	if err := os.Mkdir(filepath.Join(home, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		"config.json": `{"routes":["nats"],"adapters":{"nats":{"server":"tls://other.example.test:4222"}}}`,
		filepath.Join("profiles", "team.json"): `{"isolated":true,"routes":["remote"],"adapters":{"remote":{
			"type":"nats","servers":["tls://broker.example.test:4222"],"namespace":"engineering",
			"user":"private-value","creds_file":"private-value.creds","tls":{"ca_file":"private-value.crt"}
		}}}`,
		// The project must never be read, even when the host's usual scope is exact.
		config.ProjectFile: `invalid project config`,
	} {
		if err := os.WriteFile(filepath.Join(home, path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := maps.Clone(env)
	for _, args := range []map[string]any{{"room": "review"}, {"namespace": "engineering", "room": "review"}} {
		text, failed, rpcErr := callToolJSON(t, srv, env, "invite_create", args)
		var result createdInvitation
		if failed || rpcErr != nil || json.Unmarshal([]byte(text), &result) != nil ||
			result.Invitation != strings.Replace(testInviteJSON, `"bus"`, `"engineering"`, 1) || strings.Contains(text, "private-value") {
			t.Fatalf("expected only the active profile's public route, got %q %v", text, rpcErr)
		}
	}
	text, failed, rpcErr := callToolJSON(t, srv, env, "invite_create", map[string]any{"namespace": "bus"})
	if !failed || rpcErr != nil || !strings.Contains(text, "namespace does not match") {
		t.Fatalf("accepted conflicting namespace %q %v", text, rpcErr)
	}
	delete(env, "AGENT_BUS_PROFILE")
	delete(before, "AGENT_BUS_PROFILE")
	text, failed, rpcErr = callToolJSON(t, srv, env, "invite_create", map[string]any{})
	var result createdInvitation
	if failed || rpcErr != nil || json.Unmarshal([]byte(text), &result) != nil ||
		result.Invitation != `{"version":"agent-bus/invite/v1","server":"tls://other.example.test:4222","namespace":"bus"}` {
		t.Fatalf("expected the active user route with default namespace, got %q %v", text, rpcErr)
	}
	if !maps.Equal(env, before) {
		t.Fatal("resolving a route changed the host environment")
	}
}

func TestInvitationCreateRequiresUnambiguousTrustedRoute(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json")}
	srv := NewServer(ServerOptions{CWD: home, Env: env})
	if err := os.WriteFile(filepath.Join(home, config.ProjectFile), []byte(`{"routes":["nats"],"adapters":{"nats":{"server":"tls://project.example.test:4222"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{
		`{}`, `{"agent":"invalid private-value"}`,
		`{"routes":["nats"],"adapters":{"nats":{}}}`,
		`{"routes":["nats","local"],"adapters":{"nats":{"server":"tls://broker.example.test:4222"}}}`,
		`{"routes":["nats"],"adapters":{"nats":{"servers":"tls://one.example.test:4222,tls://two.example.test:4222"}}}`,
		fmt.Sprintf(`{"routes":["nats"],"adapters":{"nats":{"server":%q}}}`, inviteWithUserInfo()),
		`{"routes":["nats"],"adapters":{"nats":{"server":"nats://broker.example.test:4222"}}}`,
		`{"routes":["nats"],"adapters":{"nats":{"server":"tls://broker.example.test:4222","tls":{"insecure":true}}}}`,
		`{"routes":["nats"],"adapters":{"nats":{"server":"tls://broker.example.test:4222","namespace":"invalid private-value"}}}`,
		`{"routes":["nats"],"adapters":{"nats":{"server":"tls://localhost:4222"}}}`,
		`{"routes":["nats"],"adapters":{"nats":{"server":"tls://127.0.0.2:4222"}}}`,
		`{"routes":["nats"],"adapters":{"nats":{"server":"tls://[::]:4222"}}}`,
	} {
		if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		text, failed, rpcErr := callToolJSON(t, srv, env, "invite_create", map[string]any{"room": "review"})
		if !failed || rpcErr != nil || !strings.Contains(text, "explicit tls://") || strings.Contains(text, "private-value") {
			t.Fatalf("guessed or disclosed a route for %s: %q %v", data, text, rpcErr)
		}
	}
}

func TestInvitationToolsAcrossProfiles(t *testing.T) {
	owner, guest := t.TempDir(), t.TempDir()
	hostEnv := map[string]string{"HOME": owner, "AGENT_BUS_INVITE_PASSWORD": "unshared-host-value"}
	host := NewServer(ServerOptions{CWD: owner, Env: hostEnv})
	// These are raw JSON-RPC fixtures. Each call goes through schema validation
	// and is decoded into the named MCP input type before use.
	text, failed, rpcErr := callToolJSON(t, host, hostEnv, "invite_create", map[string]any{"server": testInviteURL, "room": "review"})
	var created createdInvitation
	if failed || rpcErr != nil || json.Unmarshal([]byte(text), &created) != nil || created.Invitation != testInviteJSON || created.Sent || created.AccessGranted || strings.Contains(text, hostEnv["AGENT_BUS_INVITE_PASSWORD"]) {
		t.Fatalf("unexpected creation result %q %v", text, rpcErr)
	}
	if entries, err := os.ReadDir(owner); err != nil || len(entries) != 0 {
		t.Fatal("creating an inline invitation wrote to the host")
	}

	base := filepath.Join(guest, "config")
	env := map[string]string{"HOME": guest, "AGENT_BUS_CONFIG": filepath.Join(base, "config.json"), "AGENT_BUS_INVITE_PASSWORD": "unshared-local-value"}
	srv := NewServer(ServerOptions{CWD: guest, Env: env})
	text, failed, rpcErr = callToolJSON(t, srv, env, "invite_inspect", map[string]any{"invitation": created.Invitation})
	var inspected inspectedInvitation
	if failed || rpcErr != nil || json.Unmarshal([]byte(text), &inspected) != nil || inspected.Trusted || inspected.Server != testInviteURL || inspected.Namespace != "bus" || inspected.Room != "review" {
		t.Fatalf("unexpected inspection result %q %v", text, rpcErr)
	}
	if entries, err := os.ReadDir(guest); err != nil || len(entries) != 0 {
		t.Fatal("inspection wrote guest state")
	}

	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: base, Hosts: []string{"broker.example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	pin := strings.Repeat("b", 64)
	for _, item := range []struct{ profile, mailbox string }{{"team", "alice"}, {"team-reviewer", "reviewer"}} {
		args := map[string]any{
			"invitation": created.Invitation, "profile": item.profile, "trust_server": testInviteURL,
			"login": "alice", "password_env": "AGENT_BUS_INVITE_PASSWORD", "ca_file": filepath.Base(cert.CAFile),
			"peers": []any{"writer", "owner=" + pin},
		}
		if item.mailbox != "alice" {
			args["agent"] = item.mailbox
		}
		text, failed, rpcErr = callToolJSON(t, srv, env, "invite_join", args)
		var joined joinedInvitation
		if failed || rpcErr != nil || json.Unmarshal([]byte(text), &joined) != nil || !joined.ProfileCreated || joined.Connected || joined.RoomJoined || joined.Profile != item.profile || joined.Agent != item.mailbox || joined.Room != "review" {
			t.Fatalf("unexpected join result %q %v", text, rpcErr)
		}
		path, err := config.TargetUserConfigPath(env, item.profile)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, guest) || strings.Contains(text+string(raw), env["AGENT_BUS_INVITE_PASSWORD"]) || strings.Contains(string(raw), `"room"`) {
			t.Fatal("leaked private state or persisted suggested room")
		}
		var profile invitation.Profile
		if err := json.Unmarshal(raw, &profile); err != nil {
			t.Fatal(err)
		}
		conn := profile.Adapters["nats"]
		if !profile.Isolated || profile.Agent != item.mailbox || conn.User != "alice" || conn.PasswordEnv != "AGENT_BUS_INVITE_PASSWORD" || conn.Provision || conn.TLS.Insecure || conn.TLS.CAFile != cert.CAFile ||
			!slices.Equal(profile.Registry.Agents["owner"].Devices, []string{pin}) || !slices.Equal(conn.Servers, []string{testInviteURL}) ||
			profile.Root != filepath.Join(config.DefaultRoot(env, guest), "profiles", item.profile) {
			t.Fatalf("incorrect isolated profile: %+v", profile)
		}
		args["agent"] = "other"
		if _, failed, _ := callToolJSON(t, srv, env, "invite_join", args); !failed {
			t.Fatal("profile overwritten")
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != string(raw) {
			t.Fatal("existing profile changed")
		}
	}
	if _, err := os.Stat(env["AGENT_BUS_CONFIG"]); !os.IsNotExist(err) || env["AGENT_BUS_PROFILE"] != "" {
		t.Fatal("changed default profile")
	}
}

func TestInvitationToolsRejectUntrustedData(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, "config")
	env := map[string]string{"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(base, "config.json")}
	srv := NewServer(ServerOptions{CWD: home, Env: env})
	reject := func(name string, args map[string]any) {
		t.Helper()
		text, failed, rpcErr := callToolJSON(t, srv, env, name, args)
		if !failed || strings.Contains(text+fmt.Sprint(rpcErr), "private-value") {
			t.Fatalf("%s accepted or echoed invalid arguments: %q %v", name, text, rpcErr)
		}
	}
	reject("invite_create", map[string]any{"server": inviteWithUserInfo()})
	reject("invite_create", map[string]any{"server": testInviteURL, "out": "elsewhere"})
	join := map[string]any{"invitation": testInviteJSON, "profile": "team", "trust_server": testInviteURL, "login": "alice", "password_env": "AGENT_BUS_INVITE_PASSWORD"}
	for _, field := range []string{"invitation", "profile", "trust_server", "login", "password_env"} {
		args := maps.Clone(join)
		delete(args, field)
		reject("invite_join", args)
	}
	for _, input := range []string{
		testInviteJSON + "{}", strings.Repeat(" ", invitation.MaxSize) + testInviteJSON,
		strings.Replace(testInviteJSON, `"server"`, `"Server"`, 1),
		strings.Replace(testInviteJSON, "tls://", "nats://", 1),
		strings.TrimSuffix(testInviteJSON, "}") + `,"s\u0065rver":"tls://other:4222"}`,
		strings.TrimSuffix(testInviteJSON, "}") + `,"password":"<private-value>"}`,
		strings.TrimSuffix(testInviteJSON, "}") + `,"ca_file":"evil.pem"}`,
		strings.TrimSuffix(testInviteJSON, "}") + `,"peers":["other"]}`,
	} {
		reject("invite_inspect", map[string]any{"invitation": input})
		args := maps.Clone(join)
		args["invitation"] = input
		reject("invite_join", args)
	}
	for _, extra := range []map[string]any{
		{"force": true}, {"profile": "../bad"}, {"password": "<private-value>"}, {"config": "evil.json"},
		{"trust_server": "tls://other.example.test:4222"}, {"login": "ops"}, {"login": "authority"},
		{"password_env": "HOME"}, {"password_env": "AGENT_BUS_INVITE_SERVER"}, {"password_env": "OTHER_PASSWORD"},
		{"agent": "../other"}, {"password_env": "NAME=private-value"}, {"peers": []any{"*"}},
		{"peers": []any{"alice,bob"}}, {"peers": []any{"alice", "alice=" + strings.Repeat("c", 64)}},
		{"ca_file": "../invalid.pem"}, {"ca_file": filepath.Join(t.TempDir(), "absolute.pem")},
	} {
		args := maps.Clone(join)
		maps.Copy(args, extra)
		reject("invite_join", args)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("invalid input wrote local state")
	}
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(cert.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	join["ca_file"] = "ca.pem"
	for _, data := range []string{"private-value", string(pem) + strings.Repeat(" ", 1<<20)} {
		if err := os.WriteFile(filepath.Join(base, "ca.pem"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		reject("invite_join", join)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(cert.CAFile, filepath.Join(base, "link.pem")); err != nil {
			t.Fatal(err)
		}
		join["ca_file"] = "link.pem"
		reject("invite_join", join)
		delete(join, "ca_file")
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(base, "profiles")); err != nil {
			t.Fatal(err)
		}
		reject("invite_join", join)
		if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
			t.Fatal("wrote through profiles symlink")
		}
	}
}
