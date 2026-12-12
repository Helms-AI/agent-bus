//go:build unix

package invitation

import (
	"crypto/rand"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

func TestIsolatedPoolCredentialScope(t *testing.T) {
	env, doc, opts := guestFixture(t)
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: env["HOME"]})
	if err != nil {
		t.Fatal(err)
	}
	opts.CAFile = cert.CAFile
	pair, err := Accept(env, doc, opts)
	if err != nil {
		t.Fatal(err)
	}
	env["AGENT_BUS_INVITE_SERVER"] = doc.Server
	before := maps.Clone(env)
	pin := CheckOptions{TrustServer: doc.Server, Profile: opts.Agent, PasswordEnv: "AGENT_BUS_INVITE_PASSWORD"}
	scope, err := trustedPickup(pin, pair.AgentProfile)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := openCredentials(env, true)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	pw := rand.Text()
	if err := dir.WriteFile(scope.name, []byte(pw), 0600); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{opts.Login, opts.Agent} {
		cfg, err := config.LoadConfig(config.LoadOptions{CWD: env["HOME"], Env: env, Profile: profile})
		if err != nil {
			t.Fatal(err)
		}
		lookup := GuestLookup(env, env["HOME"], profile)
		// Config.Raw is the JSON deserialization boundary. Decode the live
		// connection just like the NATS adapter does.
		raw, ok := cfg.Raw["mailbox"].(map[string]any)
		if !ok || cfg.Raw["isolated"] != true {
			t.Fatal("expected isolated mailbox")
		}
		conn := natsutil.ClientConfigFromMap(raw)
		if got, err := lookup(conn); err != nil || got != pw {
			t.Fatalf("expected password only for verified connection: %v", err)
		}
		for _, edit := range []func(*natsutil.ClientConfig){
			func(c *natsutil.ClientConfig) { c.User = "another" },
			func(c *natsutil.ClientConfig) { c.TokenEnv = "OTHER" },
			func(c *natsutil.ClientConfig) { c.Namespace = "another" },
			func(c *natsutil.ClientConfig) { c.Provision = true },
			func(c *natsutil.ClientConfig) { c.Servers = []string{"tls://other.example.test:4222"} },
			func(c *natsutil.ClientConfig) { c.InboxPrefix = "other" },
			func(c *natsutil.ClientConfig) { c.TLS = &natsutil.TLSClientConfig{Insecure: true} },
			func(c *natsutil.ClientConfig) {
				c.TLS = &natsutil.TLSClientConfig{CAFile: filepath.Join(t.TempDir(), "other.pem")}
			},
		} {
			other := conn
			edit(&other)
			if got, e := lookup(other); e == nil || got != "" {
				t.Fatal("unapproved connection resolved stored credential")
			}
		}
		if !maps.Equal(env, before) {
			t.Fatal("credential escaped to host environment")
		}
	}
	if err := os.Remove(opts.CAFile); err != nil {
		t.Fatal(err)
	}
	if value, e := GuestLookup(env, env["HOME"], opts.Agent)(natsutil.ClientConfig{PasswordEnv: pin.PasswordEnv}); e == nil || value != "" {
		t.Fatal("trusted CA missing")
	}
}
