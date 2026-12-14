package invitation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
)

type adeCheckFixture struct {
	env     map[string]string
	opts    CheckOptions
	path    string
	profile Profile
}

func adeCheckOffline(t *testing.T) adeCheckFixture {
	t.Helper()
	env, invite, guest := guestFixture(t)
	env["AGENT_BUS_INVITE_SERVER"] = invite.Server
	opts := CheckOptions{Profile: "review", TrustServer: invite.Server, PasswordEnv: "AGENT_BUS_INVITE_PASSWORD"}
	doc, err := BuildProfile(env, JoinOptions{
		Invite: invite, Profile: opts.Profile, TrustServer: opts.TrustServer,
		Login: guest.Login, Agent: guest.Agent, PasswordEnv: opts.PasswordEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	path, err := config.TargetUserConfigPath(env, opts.Profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return adeCheckFixture{env: env, opts: opts, path: path, profile: doc}
}

func (f adeCheckFixture) write(t *testing.T, p Profile) {
	t.Helper()
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Change the common connection consistently so that failures exercise its
// contract rather than differences between individual copies.
func adeCheckConnection(p Profile, edit func(*Connection)) Profile {
	conn := p.Mailbox
	edit(&conn)
	p.Mailbox = conn
	p.Directory = conn
	p.Protocol.Registry = conn
	p.Adapters = map[string]Connection{"nats": conn}
	return p
}

func TestADECheckProfileConsistency(t *testing.T) {
	f := adeCheckOffline(t)
	if !f.profile.validForProbe(f.opts) {
		t.Fatal("offline join produced an inconsistent profile")
	}
	for _, tc := range []struct {
		name string
		edit func(*Profile)
	}{
		{"shared config", func(p *Profile) { p.Isolated = false }},
		{"project scoped", func(p *Profile) { p.ProjectScope = "project" }},
		{"unexpected collision policy", func(p *Profile) { p.Identity.CollisionPolicy = "shared" }},
		{"invalid agent", func(p *Profile) { p.Agent = "bad id" }},
		{"reserved agent", func(p *Profile) { p.Agent = "prototype" }},
		{"no adapters", func(p *Profile) { p.Adapters = nil }},
		{"additional route", func(p *Profile) { p.Routes = []string{"nats", "local"} }},
		{"different adapter", func(p *Profile) { p.Adapters = map[string]Connection{"nats": {Type: "local"}} }},
		{"different directory", func(p *Profile) { p.Directory.Namespace = "other" }},
		{"different registry", func(p *Profile) { p.Protocol.Registry.User = "another" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := f.profile
			tc.edit(&p)
			if p.validForProbe(f.opts) {
				t.Fatal("accepted inconsistent profile")
			}
		})
	}
	for _, tc := range []struct {
		name string
		edit func(*Connection)
	}{
		{"wrong adapter kind", func(c *Connection) { c.Type = "local" }},
		{"provisioning requested", func(c *Connection) { c.Provision = true }},
		{"no server", func(c *Connection) { c.Servers = nil }},
		{"wrong variable", func(c *Connection) { c.PasswordEnv = "AGENT_BUS_INVITE_OTHER_PASSWORD" }},
		{"no login", func(c *Connection) { c.User = "" }},
		{"unrelated prefix", func(c *Connection) { c.InboxPrefix = "other" }},
		{"invalid namespace", func(c *Connection) { c.Namespace = "bad namespace" }},
		{"unverified transport", func(c *Connection) { c.TLS.Insecure = true }},
		{"unexpected client certificate", func(c *Connection) { c.TLS.CertFile = "client.crt" }},
		{"unexpected key file", func(c *Connection) { c.TLS.KeyFile = "client.key" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if adeCheckConnection(f.profile, tc.edit).validForProbe(f.opts) {
				t.Fatal("accepted incompatible connection")
			}
		})
	}
}

func TestADECheckProfileFiles(t *testing.T) {
	f := adeCheckOffline(t)
	f.write(t, f.profile)
	doc, err := checkedProfile(f.env, f.opts)
	if err != nil || !reflect.DeepEqual(doc, f.profile) {
		t.Fatalf("profile round trip: %v", err)
	}
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"unknown property", append([]byte(`{"unsupported":true,`), raw[1:]...)},
		{"truncated", raw[:len(raw)-1]},
		{"second object", append(bytes.Clone(raw), []byte("{}")...)},
		{"too large", append(bytes.Repeat([]byte(" "), 1<<20), raw...)},
		{"incomplete", []byte("{}")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(f.path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := checkedProfile(f.env, f.opts)
			if !buserr.HasCode(err, "bad_config") || strings.Contains(err.Error(), f.path) || !reflect.DeepEqual(got, Profile{}) {
				t.Fatalf("invalid file returned a profile or leaked the path: %v", err)
			}
		})
	}
	home := f.env["HOME"]
	for _, ca := range []string{string(filepath.Separator), filepath.Join(home, "roots.txt"), filepath.Join(home, "other", "roots.crt")} {
		p := adeCheckConnection(f.profile, func(c *Connection) { c.TLS.CAFile = ca })
		f.write(t, p)
		if _, err := checkedProfile(f.env, f.opts); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("invalid certificate location accepted: %v", err)
		}
	}
}

// Simulate a caller disconnecting immediately after the first cancellation
// check. The context is already canceled when the mailbox probe starts.
type adeCheckDisconnect struct {
	context.Context
	cancel context.CancelFunc
}

func (c adeCheckDisconnect) Err() error {
	err := c.Context.Err()
	c.cancel()
	return err
}

func TestADECheckOfflineFailures(t *testing.T) {
	f := adeCheckOffline(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := Check(ctx, f.env, f.opts); !errors.Is(err, context.Canceled) || !reflect.DeepEqual(result, CheckResult{}) {
		t.Fatalf("canceled check: %+v %v", result, err)
	}
	for _, tc := range []struct {
		name, code string
		edit       func(*CheckOptions)
	}{
		{"missing scheme", "usage", func(o *CheckOptions) { o.TrustServer = "broker.example.test:4222" }},
		{"unconfirmed endpoint", "usage", func(o *CheckOptions) { o.TrustServer = "tls://another.example.test:4222" }},
		{"unrelated environment variable", "usage", func(o *CheckOptions) { o.PasswordEnv = "HOME" }},
		{"invalid profile name", "bad_config", func(o *CheckOptions) { o.Profile = "bad name" }},
		{"missing profile", "bad_config", func(o *CheckOptions) { o.Profile = "absent" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := f.opts
			tc.edit(&opts)
			result, err := Check(t.Context(), f.env, opts)
			if !buserr.HasCode(err, tc.code) || !reflect.DeepEqual(result, CheckResult{}) {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}
	f.write(t, f.profile)
	if result, err := Check(t.Context(), f.env, f.opts); !errors.Is(err, missingCredential) || !reflect.DeepEqual(result, CheckResult{}) {
		t.Fatalf("missing local setup should stop the check: %v", err)
	}

	// Synthetic one-use value, never sent or written to the profile.
	f.env[f.opts.PasswordEnv] = rand.Text()
	bundle, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: f.env["HOME"]})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", bundle.CAFile} {
		f.write(t, adeCheckConnection(f.profile, func(c *Connection) { c.TLS.CAFile = name }))
		disconnected, stop := context.WithCancel(t.Context())
		result, err := Check(adeCheckDisconnect{disconnected, stop}, f.env, f.opts)
		stop()
		if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(result, CheckResult{}) {
			t.Fatalf("probe did not propagate cancellation: %v", err)
		}
	}
	ca := filepath.Join(f.env["HOME"], "roots.crt")
	p := adeCheckConnection(f.profile, func(c *Connection) { c.TLS.CAFile = ca })
	f.write(t, p)
	if err := os.WriteFile(ca, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := Check(t.Context(), f.env, f.opts); !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), "CA certificate") || !reflect.DeepEqual(result, CheckResult{}) {
		t.Fatalf("invalid CA should stop the check: %v", err)
	}
}
