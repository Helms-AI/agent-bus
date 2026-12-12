package invitation

import (
	"crypto/rand"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

func guestFixture(t *testing.T) (map[string]string, Document, GuestOptions) {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": filepath.Join(dir, "config.json")}
	doc, err := Create(CreateOptions{Server: "tls://broker.example.test:4222", Namespace: "team", Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	return env, doc, GuestOptions{TrustServer: doc.Server, Login: "guest", Agent: "guest-dev", Name: "Sample Guest"}
}

func TestGuestPairOfflineAndResumable(t *testing.T) {
	env, doc, opts := guestFixture(t)
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: env["HOME"]})
	if err != nil {
		t.Fatal(err)
	}
	opts.CAFile = cert.CAFile
	opts.PersonProfile, opts.AgentProfile = "remote", "remote-dev"
	pin := strings.Repeat("a", 64)
	opts.Peers = []string{"host=" + pin, "guest-dev=" + pin}
	env["AGENT_BUS_INVITE_PASSWORD"] = rand.Text()
	before := maps.Clone(env)
	res, err := Accept(env, doc, opts)
	if err != nil || !res.Person.Created || !res.Agent.Created || res.Connected || res.RoomJoined || !maps.Equal(env, before) {
		t.Fatalf("unexpected offline result %+v, %v", res, err)
	}
	if res.Person.Verify != "agent-bus --profile remote --as-operator --agent guest --host cli --session guest-remote identity ensure --json" ||
		res.Agent.MCP != "agent-bus --profile remote-dev --actor-kind agent --agent guest-dev --host cli --session guest-remote-dev mcp" ||
		!strings.HasSuffix(res.Person.JoinRoom, "room join review") {
		t.Fatalf("wrong session guidance: %+v", res)
	}
	for _, member := range []GuestIdentity{res.Person, res.Agent} {
		p, err := checkedProfile(env, CheckOptions{Profile: member.Profile, TrustServer: doc.Server, PasswordEnv: "AGENT_BUS_INVITE_PASSWORD"})
		if err != nil || p.Agent != member.Mailbox || p.Mailbox.User != opts.Login || p.Mailbox.TLS.CAFile != opts.CAFile ||
			p.Root != filepath.Join(config.DefaultRoot(env, env["HOME"]), "profiles", member.Profile) {
			t.Fatalf("incorrect profile for %s: %+v, %v", member.Profile, p, err)
		}
		if p.Operator == nil || p.Operator.Handle != opts.Login || p.Operator.Name != opts.Name || p.Operator.Email != "" || p.Operator.Source != "explicit" {
			t.Fatal("missing explicit attribution or unexpected personal details")
		}
		if len(p.Registry.Agents) != 3 || !slices.Equal(p.Registry.Agents["host"].Devices, []string{pin}) ||
			!slices.Equal(p.Registry.Agents[opts.Agent].Devices, []string{pin}) {
			t.Fatal("peer pins changed")
		}
		data, err := json.Marshal(p)
		if err != nil || strings.Contains(string(data), env["AGENT_BUS_INVITE_PASSWORD"]) {
			t.Fatal("profile included credential material")
		}
		if _, err := os.Stat(p.Root); !os.IsNotExist(err) {
			t.Fatal("offline acceptance created identity state")
		}
	}
	personPath, _ := config.TargetUserConfigPath(env, opts.PersonProfile)
	agentPath, _ := config.TargetUserConfigPath(env, opts.AgentProfile)
	original, err := os.Stat(personPath)
	if err != nil || runtime.GOOS != "windows" && original.Mode().Perm() != 0o600 {
		t.Fatalf("incorrect permissions: %v, %v", original, err)
	}
	if err := os.Remove(agentPath); err != nil {
		t.Fatal(err)
	}
	for _, createAgent := range []bool{true, false} {
		again, err := Accept(env, doc, opts)
		if err != nil || again.Person.Created || again.Agent.Created != createAgent {
			t.Fatalf("could not resume safely: %+v, %v", again, err)
		}
		if current, err := os.Stat(personPath); err != nil || !os.SameFile(original, current) {
			t.Fatal("existing profile was replaced")
		}
	}
}

func TestGuestRejectsConflictsBeforePublication(t *testing.T) {
	for _, conflict := range []string{"profile", "registry", "state", "symlink"} {
		t.Run(conflict, func(t *testing.T) {
			env, doc, opts := guestFixture(t)
			person, _ := config.TargetUserConfigPath(env, opts.Login)
			target, _ := config.TargetUserConfigPath(env, opts.Agent)
			switch conflict {
			case "registry":
				target = filepath.Join(filepath.Dir(target), "registries", filepath.Base(target))
			case "state":
				target = filepath.Join(config.DefaultRoot(env, env["HOME"]), "profiles", opts.Agent)
			case "symlink":
				if runtime.GOOS == "windows" {
					return
				}
				if err := os.Symlink(t.TempDir(), filepath.Dir(target)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("preserve"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Accept(env, doc, opts); err == nil {
				t.Fatal("existing state accepted")
			}
			if data, err := os.ReadFile(target); err != nil || string(data) != "preserve" {
				t.Fatal("existing data changed")
			}
			if _, err := os.Stat(person); !os.IsNotExist(err) {
				t.Fatal("partial profile left after preflight conflict")
			}
		})
	}
}

func TestGuestRejectsInvalidChoices(t *testing.T) {
	env, doc, opts := guestFixture(t)
	for _, alter := range []func(*GuestOptions){
		func(o *GuestOptions) { o.TrustServer = "tls://other.example.test:4222" },
		func(o *GuestOptions) { o.Namespace = "other" },
		func(o *GuestOptions) { o.Room = "other" },
		func(o *GuestOptions) { o.PasswordEnv = "HOME" },
		func(o *GuestOptions) { o.Login = "authority" },
		func(o *GuestOptions) { o.Agent = o.Login },
		func(o *GuestOptions) { o.AgentProfile = o.Login },
		func(o *GuestOptions) { o.AgentProfile = "../invalid" },
		func(o *GuestOptions) { o.Name = " " },
		func(o *GuestOptions) { o.Peers = []string{"host=invalid"} },
	} {
		bad := opts
		alter(&bad)
		if _, err := Accept(env, doc, bad); err == nil {
			t.Fatalf("incorrectly accepted %+v", bad)
		}
	}
	if entries, err := os.ReadDir(env["HOME"]); err != nil || len(entries) != 0 {
		t.Fatal("invalid inputs altered local files")
	}
}
