package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

const inviteServer = "tls://broker.example.test:4222"

func inviteJoinArgs() []string {
	return []string{"invite", "join", "--in", "project.json", "--profile", "team", "--trust-server", inviteServer, "--login", "alice-dev", "--password-env", "TEAM_PASSWORD"}
}

func writeInviteFixture(t *testing.T, file, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInviteCreatesIsolatedProfile(t *testing.T) {
	cwd := t.TempDir()
	base := filepath.Join(cwd, "config")
	env := map[string]string{
		"HOME": cwd, "AGENT_BUS_CONFIG": filepath.Join(base, "config.json"),
		"TEAM_PASSWORD": "value-must-stay-in-env", "AGENT_BUS_NATS_PASSWORD": "other-login",
	}
	// Existing profiles still inherit all of these trusted settings.
	writeInviteFixture(t, env["AGENT_BUS_CONFIG"], `{
	  "adapters":{"nats":{"type":"nats","creds_file":"other.creds","user_env":"OLD_USER","tls":{"insecure":true}}},
	  "directory":{"token_env":"OLD_TOKEN"},
	  "mailbox":{"user_env":"OLD_USER"},
	  "protocol":{"registry":{"creds_file":"other.creds"}},
	  "extensions":{"other-bridge":{"enabled":true}},
	  "agent":"old-user","root":"other-state"
	}`)
	writeInviteFixture(t, filepath.Join(base, "registry.json"), `{"agents":{"old-peer":{}}}`)
	writeInviteFixture(t, filepath.Join(base, "profiles", "old.json"), `{}`)
	writeInviteFixture(t, filepath.Join(cwd, config.ProjectFile), `{"poll_ms":754321}`)

	create := []string{"invite", "create", "--out", "project.json", "--server", inviteServer, "--room", "review", "--namespace", "engineering", "--json"}
	code, out, stderr := runCLITest(t, cwd, env, "", create...)
	if code != ExitOK || !strings.Contains(out, inviteServer) {
		t.Fatalf("create failed %d %s %s", code, out, stderr)
	}
	file, err := os.ReadFile(filepath.Join(cwd, "project.json"))
	if err != nil || strings.Contains(string(file)+out, "alice") || strings.Contains(string(file)+out, env["TEAM_PASSWORD"]) {
		t.Fatalf("invitation contains private data or could not be read: %v", err)
	}
	if code, _, _ := runCLITest(t, cwd, env, "", create...); code == ExitOK {
		t.Fatal("replaced an invitation")
	}
	pin := strings.Repeat("a", 64)
	join := append(inviteJoinArgs(), "--agent", "reviewer", "--peers", "bob="+pin+",writer", "--json")
	code, out, stderr = runCLITest(t, cwd, env, "", join...)
	var result invitation.Result
	if code != ExitOK || json.Unmarshal([]byte(out), &result) != nil || result.Profile != "team" || result.Room != "review" || result.Agent != "reviewer" {
		t.Fatalf("join failed %d %s %s", code, out, stderr)
	}
	target := filepath.Join(base, "profiles", "team.json")
	if info, err := os.Stat(target); result.Path != target || err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("incorrect profile path or permissions %q %v", result.Path, err)
	}
	profile, err := os.ReadFile(target)
	if err != nil || strings.Contains(string(profile), `"room"`) || strings.Count(string(profile), `"provision": false`) != 4 {
		t.Fatalf("unexpected profile %s %v", profile, err)
	}
	cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env, Profile: "team"})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := json.Marshal(cfg.Raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{"other.creds", "OLD_USER", "OLD_TOKEN", "old-peer", "other-bridge", "754321", "insecure", env["TEAM_PASSWORD"], env["AGENT_BUS_NATS_PASSWORD"]} {
		if strings.Contains(string(resolved)+string(profile)+out+stderr, unsafe) {
			t.Errorf("inherited unexpected setting or printed a secret: %s", unsafe)
		}
	}
	var doc invitation.Profile
	if err := json.Unmarshal(resolved, &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Isolated || doc.ProjectScope != "global" || doc.Agent != "reviewer" || !slices.Equal(doc.Routes, []string{"nats"}) ||
		doc.Identity.CollisionPolicy != "name" || !slices.Equal(cfg.Sources, []string{target}) || len(doc.Registry.Agents) != 3 ||
		!slices.Equal(doc.Registry.Agents["bob"].Devices, []string{pin}) || cfg.Root() != filepath.Join(config.DefaultRoot(env, cwd), "profiles", "team") {
		t.Fatalf("incorrect trusted profile %+v", doc)
	}
	for _, c := range []invitation.Connection{doc.Adapters["nats"], doc.Directory, doc.Mailbox, doc.Protocol.Registry} {
		if c.Type != "nats" || !slices.Equal(c.Servers, []string{inviteServer}) || c.Namespace != "engineering" ||
			c.User != "alice-dev" || c.PasswordEnv != "TEAM_PASSWORD" || c.InboxPrefix != "_INBOX.alice_dev" || c.Provision || c.TLS.Insecure {
			t.Fatalf("unexpected NATS settings %+v", c)
		}
	}
	if code, _, _ := runCLITest(t, cwd, env, "", inviteJoinArgs()...); code == ExitOK {
		t.Fatal("replaced an existing profile")
	}
	if after, err := os.ReadFile(target); err != nil || string(after) != string(profile) {
		t.Fatal("profile changed after rejected join")
	}
	old, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: env, Profile: "old"})
	if err != nil || old.Agent() != "old-user" || !slices.Contains(old.Sources, env["AGENT_BUS_CONFIG"]) {
		t.Fatalf("existing profile no longer inherits settings: %v", err)
	}
}

func TestInviteRejectsUnsafeServer(t *testing.T) {
	for _, url := range []string{
		"nats://broker:4222", "tls://broker", "tls://:4222", "tls://broker:0", "tls://broker:65536",
		"tls://user@broker:4222", "tls://broker:4222#secret", "tls://broker:4222?insecure=true",
		"tls://broker:4222/other", "tls://broker,other:4222", "tls://broker:4222,tls://other:4222",
		"tls://broker%2cother:4222", "tls://./file:4222", "tls://bad host:4222", "tls://[::1%lo]:4222",
	} {
		if _, err := invitation.Create(invitation.CreateOptions{Server: url}); err == nil {
			t.Errorf("accepted %q", url)
		}
	}
	for _, url := range []string{inviteServer, "tls://[::1]:4222", "tls://127.0.0.1:4222"} {
		if _, err := invitation.Create(invitation.CreateOptions{Server: url}); err != nil {
			t.Errorf("rejected %q", url)
		}
	}
}

func TestInviteRejectsUntrustedFields(t *testing.T) {
	cwd := t.TempDir()
	env := map[string]string{"HOME": cwd}
	const valid = `{"version":"agent-bus/invite/v1","server":"tls://broker.example.test:4222","namespace":"bus"}`
	for _, item := range []string{
		`"profile":"../../elsewhere"`, `"config":"config.json"`, `"extensions":{"run":"untrusted"}`,
		`"peers":["bob"]`, `"creds_file":"relative.creds"`, `"password_env":"HOME"`, `"ca_file":"untrusted.pem"`,
		`"user":"operator"`, `"room":"../bad"`, `"room":null`, `"room":3`, `"room":"--help"`,
		`"namespace":"bus"`, `"Server":"tls://other:4222"`, `"s\u0065rver":"tls://broker.example.test:4222"`,
	} {
		writeInviteFixture(t, filepath.Join(cwd, "project.json"), strings.TrimSuffix(valid, "}")+","+item+"}")
		if code, _, stderr := runCLITest(t, cwd, env, "", inviteJoinArgs()...); code != ExitUsage || strings.Contains(stderr, "untrusted") {
			t.Fatalf("accepted or echoed untrusted field %q: %d %q", item, code, stderr)
		}
	}
	for _, item := range []string{
		"null", valid + "{}", valid + "!", strings.Repeat(" ", invitation.MaxSize) + valid, strings.Replace(valid, "v1", "v2", 1),
		strings.Replace(valid, "tls://", "nats://", 1), strings.Replace(valid, "broker.", "other.", 1),
		strings.Replace(valid, `"bus"`, `"bus.*"`, 1),
	} {
		writeInviteFixture(t, filepath.Join(cwd, "project.json"), item)
		if code, _, _ := runCLITest(t, cwd, env, "", inviteJoinArgs()...); code == ExitOK {
			t.Fatal("invalid or untrusted invitation accepted")
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, ".config")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid invitation wrote to the user directory")
	}
}

func TestInviteLocalConsentAndSymlinks(t *testing.T) {
	cwd := t.TempDir()
	env := map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": filepath.Join(cwd, "user", "config.json")}
	if code, _, stderr := runCLITest(t, cwd, env, "", "invite", "create", "--out", "project.json", "--server", inviteServer); code != ExitOK {
		t.Fatal(stderr)
	}
	for _, extra := range [][]string{{"--password", "literal"}, {"--force"}, {"--profile", "other"}, {"--agent", "../agent"}, {"--peers", "*"}, {"--peers", "id=bad"}, {"--peers", "id,id=" + strings.Repeat("a", 64)}, {"--ca-file", "project.json"}} {
		if code, _, stderr := runCLITest(t, cwd, env, "", append(inviteJoinArgs(), extra...)...); code != ExitUsage || strings.Contains(stderr, "literal") {
			t.Fatalf("invalid option accepted or echoed %v %d %s", extra, code, stderr)
		}
	}
	for _, name := range []string{"--login", "--profile", "--password-env", "--trust-server", "--in"} {
		args := inviteJoinArgs()
		idx := slices.Index(args, name)
		if code, _, _ := runCLITest(t, cwd, env, "", slices.Delete(args, idx, idx+2)...); code == ExitOK {
			t.Fatalf("joined without %s", name)
		}
	}
	code, out, stderr := runCLITest(t, cwd, env, "", inviteJoinArgs()...)
	if code != ExitOK || !strings.Contains(out, "No remote senders") || !strings.Contains(out, "alice-dev") {
		t.Fatalf("default join failed %d %s %s", code, out, stderr)
	}
	profilePath, err := config.TargetUserConfigPath(env, "team")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(profilePath)
	var profile invitation.Profile
	if err != nil || json.Unmarshal(data, &profile) != nil {
		t.Fatalf("could not load invitation profile: %v", err)
	}
	if _, ok := profile.Registry.Agents["alice-dev"]; !ok || len(profile.Registry.Agents) != 1 {
		t.Fatal("omitting peers must allow only the local agent")
	}
	if runtime.GOOS == "windows" {
		return
	}
	env["AGENT_BUS_CONFIG"] = filepath.Join(cwd, "config.json")
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(cwd, "profiles")); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLITest(t, cwd, env, "", inviteJoinArgs()...); code == ExitOK {
		t.Fatal("wrote into a symlinked profiles directory")
	}
	if files, err := os.ReadDir(other); err != nil || len(files) != 0 {
		t.Fatal("wrote outside the profile directory")
	}
}
