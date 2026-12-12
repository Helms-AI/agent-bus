package host

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

func example(t *testing.T) Config {
	t.Helper()
	c, e := Load(filepath.Join("..", "..", "..", "deploy", "onboarding", "host.example.json"))
	if e != nil {
		t.Fatal(e)
	}
	c.StateDir = filepath.Join(t.TempDir(), "private")
	return c
}

func TestStrictHostConfiguration(t *testing.T) {
	cfg := example(t)
	invalid := map[string]func(*Config){
		"exposed":                 func(c *Config) { c.Listen = "0.0.0.0:4222" },
		"ipv6 wildcard":           func(c *Config) { c.Listen = "[::]:4222" },
		"missing port":            func(c *Config) { c.Listen = "127.0.0.1" },
		"named listen host":       func(c *Config) { c.Listen = "localhost:4222" },
		"invalid server":          func(c *Config) { c.ServerName = "tcp://other.invalid" },
		"credential URL":          func(c *Config) { c.ServerName = "user@example.org" },
		"duplicate local address": func(c *Config) { c.LocalAgents = []string{c.Owner} },
		"ambiguous credentials":   func(c *Config) { c.LocalAgents = []string{"local-a", "local_a"} },
		"directory traversal":     func(c *Config) { c.Owner = "../owner" },
		"namespace wildcard":      func(c *Config) { c.Namespace = "*" },
		"missing state":           func(c *Config) { c.StateDir = "" },
		"ops":                     func(c *Config) { c.Owner = "ops" },
	}
	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			bad := cfg
			mutate(&bad)
			filename := filepath.Join(t.TempDir(), "config.json")
			if e := save(filename, bad); e != nil {
				t.Fatal(e)
			}
			if _, e := Load(filename); e == nil {
				t.Error("accepted unsafe configuration")
			}
		})
	}
}

func TestPlanDoesNotGrantAccess(t *testing.T) {
	c := example(t)
	for _, agent := range []string{"visitor", "value,value", "*", "../value", "ops", "authority", c.Owner, "", strings.Repeat("a", 33)} {
		input := "test," + agent
		if _, _, e := c.plan(options{login: "visitor", agents: input}); e == nil {
			t.Error("ambiguous assignment accepted")
		}
	}
	initial, changed, e := c.plan(options{login: "visitor", agents: "tool,build"})
	if e != nil || !changed {
		t.Fatal("expected a valid guest plan")
	}
	if _, e := c.Guest("visitor"); e == nil {
		t.Fatal("planned login authorized")
	}
	if _, e := os.Stat(c.StateDir); !os.IsNotExist(e) {
		t.Fatal("dry run wrote state")
	}
	if e := privateDir(c.StateDir, true); e != nil {
		t.Fatal(e)
	}
	pass := make(credentials)
	initial.generate(pass)
	if e := initial.commit(pass, nil); e != nil {
		t.Fatal(e)
	}
	if _, changed, e := c.plan(options{login: "visitor", agents: "build,tool"}); e != nil || changed {
		t.Fatal("agent order changed access")
	}
	for _, o := range []options{{login: "visitor", agents: "extra"}, {login: "extra", agents: "tool"}, {login: c.Owner}, {login: "authority"}, {login: "ops"}} {
		if _, _, e := c.plan(o); e == nil {
			t.Fatal("implicit reassignment permitted")
		}
	}
	raw, _ := json.Marshal(initial.report("planned", false))
	for _, value := range pass {
		if bytes.Contains(raw, []byte(value)) {
			t.Fatal("credential in status")
		}
	}
}

func TestFailedPublicationRestoresCredentials(t *testing.T) {
	c := example(t)
	if e := privateDir(c.StateDir, true); e != nil {
		t.Fatal(e)
	}
	prev := inventory{Host: c}
	pass := make(credentials)
	prev.generate(pass)
	original := prev.encodePasswords(pass)
	if e := replace(c.file("broker.env"), original); e != nil {
		t.Fatal(e)
	}
	if e := os.Mkdir(c.file("guests.json"), 0700); e != nil {
		t.Fatal(e)
	}
	next := inventory{Host: c, Guests: []Guest{{Login: "visitor", Agents: []string{"visitor"}}}}
	next.generate(pass)
	if e := next.commit(pass, &prev); e == nil {
		t.Fatal("unexpected commit")
	}
	data, e := privateRead(c.file("broker.env"))
	if e != nil || !bytes.Equal(data, original) {
		t.Fatal("partial publication retained a new credential")
	}
}

func TestOnlineActivationNeverBootstrapsWhenServingStops(t *testing.T) {
	c := example(t)
	if e := privateDir(c.StateDir, true); e != nil {
		t.Fatal(e)
	}
	s := inventory{Host: c, Guests: []Guest{}}
	pass := make(credentials)
	s.generate(pass)
	if e := s.commit(pass, nil); e != nil {
		t.Fatal(e)
	}
	if e := privateDir(c.file(".serving"), true); e != nil {
		t.Fatal(e)
	}
	if e := replace(c.file(".serving", "ready"), []byte("ready")); e != nil {
		t.Fatal(e)
	}
	g := Guest{Login: "visitor", Agents: []string{"visitor"}}
	if e := os.Mkdir(c.file(".update"), 0700); e != nil {
		t.Fatal(e)
	}
	if _, e := c.AddGuest(t.Context(), g, true); e == nil {
		t.Fatal("concurrent activation accepted")
	}
	if e := os.Remove(c.file(".update")); e != nil {
		t.Fatal(e)
	}
	if e := os.RemoveAll(c.file(".serving")); e != nil {
		t.Fatal(e)
	}
	if e := c.activateOnline(t.Context(), options{login: g.Login, apply: true}, s); e == nil {
		t.Fatal("offline activation accepted")
	}
	for _, path := range []string{".serving", "jetstream", "certs"} {
		if _, e := os.Lstat(c.file(path)); !os.IsNotExist(e) {
			t.Fatal("created offline resources")
		}
	}
}

func TestRestrictedBroker(t *testing.T) {
	c := example(t)
	listener, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	c.Listen = listener.Addr().String()
	listener.Close()
	s, _, e := c.plan(options{login: "visitor", agents: "bot"})
	if e != nil {
		t.Fatal(e)
	}
	if e := privateDir(c.StateDir, true); e != nil {
		t.Fatal(e)
	}
	if e := c.provision(t.Context(), s); e != nil {
		t.Fatal(e)
	}
	pass := make(credentials)
	s.generate(pass)
	srv, e := s.restricted(pass)
	if e != nil {
		t.Fatal(e)
	}
	defer stopBroker(srv)
	if srv.Addr().String() != c.Listen {
		t.Fatal("unexpected listener")
	}
	conn := natsutil.ClientConfig{Servers: []string{"tls://" + c.Listen}, Namespace: c.Namespace, User: "visitor", PasswordEnv: passwordEnv, InboxPrefix: natsutil.InboxPrefixFor("visitor"), TLS: &natsutil.TLSClientConfig{CAFile: c.file("certs", "ca.pem")}}
	env := map[string]string{passwordEnv: pass["visitor"]}
	js, e := natsutil.OpenJetStream(t.Context(), conn, env)
	if e != nil {
		t.Fatal("restricted login failed")
	}
	defer js.Close()
	for _, id := range []string{"visitor", "bot"} {
		name := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, id)
		if _, e := js.KV(name.Mailbox, false); e != nil {
			t.Fatal("missing assigned mailbox")
		}
	}
	for _, denied := range []string{"ops", "authority", c.Owner, "bot", "unknown"} {
		conn.User = denied
		if bad, e := natsutil.OpenJetStream(t.Context(), conn, env); e == nil {
			bad.Close()
			t.Fatal("guest credentials accepted as another login")
		}
	}
}

func TestOperatorMCPIsPinnedAndOptIn(t *testing.T) {
	c := example(t)
	t.Setenv("AGENT_BUS_HOST_CONFIG", "other")
	t.Setenv("AGENT_BUS_HOST_INVITES", "")
	descriptor := filepath.Join(t.TempDir(), "project.json")
	cl := client{config: c, binary: os.Args[0], hostDescriptor: descriptor}
	for _, enabled := range []string{"", "1"} {
		t.Setenv("AGENT_BUS_HOST_INVITES", enabled)
		for _, id := range append(c.local(), "authority") {
			cmd := cl.command(t.Context(), id, "mcp")
			env := strings.Join(cmd.Env, "\n")
			if strings.Contains(env, "AGENT_BUS_HOST_CONFIG=other") {
				t.Fatal("inherited wrong host descriptor")
			}
			if strings.Contains(env, "AGENT_BUS_HOST_CONFIG="+descriptor) != (id == c.Owner) {
				t.Fatal("invalid operator context")
			}
			if strings.Contains(env, "AGENT_BUS_HOST_INVITES=1") != (id == c.Owner && enabled == "1") {
				t.Fatal("invalid invitation capability scope")
			}
		}
	}
}
