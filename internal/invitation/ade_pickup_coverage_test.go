//go:build unix

package invitation

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestADEPickupOfflineChecks(t *testing.T) {
	f := setupPickup(t, func(http.ResponseWriter, *http.Request) { t.Error("offline checks contacted a gateway") }, tls.VersionTLS13)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Pickup(ctx, f.env, f.opts); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation", err)
	}
	for _, change := range []func(*CheckOptions){
		func(opts *CheckOptions) { opts.TrustServer = "invalid" },
		func(opts *CheckOptions) { opts.TrustServer = "tls://localhost:6222" },
		func(opts *CheckOptions) { opts.PasswordEnv = "OTHER" },
		func(opts *CheckOptions) { opts.Profile = "missing" },
	} {
		opts := f.opts
		change(&opts)
		if _, err := Pickup(t.Context(), f.env, opts); err == nil {
			t.Fatal("invalid options accepted")
		}
		if env, err := WithGuestCredential(f.env, opts); env != nil || err == nil {
			t.Fatal("invalid profile yielded a local environment")
		}
	}
	if env, err := WithGuestCredential(f.env, f.opts); env != nil || !errors.Is(err, missingCredential) {
		t.Fatal("missing local state should require pickup")
	}
	if _, err := os.Stat(filepath.Join(f.env["HOME"], "credentials")); !os.IsNotExist(err) {
		t.Fatal("check created storage")
	}
	if _, err := openCredentials(map[string]string{"AGENT_BUS_CONFIG": filepath.Join(t.TempDir(), "missing", "config.json")}, false); !errors.Is(err, badStorage) {
		t.Fatal("missing base path treated as available")
	}
	lookup := GuestLookup(map[string]string{"HOME": t.TempDir()}, t.TempDir(), "missing")
	if got, err := lookup(natsutil.ClientConfig{}); got != "" || err != nil {
		t.Fatal("unrelated connection should be ignored")
	}
	env := maps.Clone(f.env)
	env["AGENT_BUS_CONFIG"] = "config.json"
	lookup = GuestLookup(env, f.env["HOME"], "missing")
	if got, err := lookup(natsutil.ClientConfig{PasswordEnv: f.opts.PasswordEnv}); got != "" || err == nil || env["AGENT_BUS_CONFIG"] != "config.json" {
		t.Fatal("relative config lookup mutated input or ignored missing profile")
	}
	if f.requests.Load() != 0 {
		t.Fatal("unexpected remote operation")
	}
}

func TestADEPickupGuestMetadata(t *testing.T) {
	f := setupPickup(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected pickup") }, tls.VersionTLS13)
	doc, err := checkedProfile(f.env, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*CheckOptions, *Profile){
		func(opts *CheckOptions, p *Profile) { opts.TrustServer = "missing-port" },
		func(opts *CheckOptions, p *Profile) { opts.TrustServer = "tls://127.0.0.1:4222" },
		func(opts *CheckOptions, p *Profile) { p.Operator = nil },
		func(opts *CheckOptions, p *Profile) { p.Mailbox.User = "other" },
		func(opts *CheckOptions, p *Profile) { p.Operator.Source = "unknown" },
		func(opts *CheckOptions, p *Profile) { p.Mailbox.TLS.CAFile = "" },
		func(opts *CheckOptions, p *Profile) { p.Operator.Handle = ""; p.Mailbox.User = "" },
	} {
		local, opts := doc, f.opts
		op := *doc.Operator
		local.Operator = &op
		edit(&opts, &local)
		if _, err := trustedPickup(opts, local); err == nil {
			t.Fatal("incomplete operator metadata accepted")
		}
	}
	ca, err := os.ReadFile(f.cert.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := os.ReadFile(f.cert.ServerCert)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{
		[]byte("empty"), []byte("-----BEGIN CERTIFICATE-----"),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")}),
		append(bytes.Clone(ca), ca...), leaf,
	} {
		local := doc
		local.Mailbox.TLS.CAFile = filepath.Join(t.TempDir(), "fixture.pem")
		if err := os.WriteFile(local.Mailbox.TLS.CAFile, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := trustedPickup(f.opts, local); err == nil {
			t.Fatal("expected a single valid CA")
		}
	}
}

func TestADEPickupStoredValues(t *testing.T) {
	dir, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for _, tc := range []struct {
		name  string
		size  int
		fill  byte
		valid bool
	}{
		{"short", 23, 'x', false}, {"minimum", 24, 'x', true}, {"space", 24, ' ', false}, {"control", 24, 0x7f, false}, {"maximum", maxPickupSize, 'x', true}, {"long", maxPickupSize + 1, 'x', false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := bytes.Repeat([]byte{tc.fill}, tc.size)
			if err := dir.WriteFile(tc.name, fixture, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := storedValue(dir, tc.name)
			if tc.valid {
				if err != nil || !bytes.Equal(got, fixture) {
					t.Fatal("valid fixture did not round trip")
				}
			} else if !errors.Is(err, badStorage) || got != nil {
				t.Fatal("invalid fixture returned content")
			}
		})
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := storedValue(dir, "minimum"); !errors.Is(err, badStorage) || got != nil {
		t.Fatal("closed store returned content")
	}
}
func TestADEPickupInterruptedResponse(t *testing.T) {
	f := setupPickup(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 32))
	}, tls.VersionTLS13)
	if result, err := Pickup(t.Context(), f.env, f.opts); err == nil || result.Stored {
		t.Fatal("partial response was accepted")
	}
	if entries, err := os.ReadDir(filepath.Join(f.env["HOME"], "credentials")); err != nil || len(entries) != 0 || f.requests.Load() != 1 {
		t.Fatal("interrupted delivery retried or left partial data")
	}
}

func TestADEPickupImplicitPortWithLocalRecord(t *testing.T) {
	f := setupPickup(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected pickup") }, tls.VersionTLS13)
	doc, err := checkedProfile(f.env, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := trustedPickup(f.opts, doc)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := openCredentials(f.env, true)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := dir.WriteFile(scope.name, bytes.Repeat([]byte("x"), 24), 0600); err != nil {
		t.Fatal(err)
	}
	delete(f.env, "AGENT_BUS_INVITE_PICKUP_PORT")
	// A cached result cannot require a network connection, including on the default port.
	result, err := Pickup(t.Context(), f.env, f.opts)
	if err != nil || !result.Stored || !result.Reused || f.requests.Load() != 0 {
		t.Fatal("expected local record reuse")
	}
}

func TestADEPickupIncompleteSetup(t *testing.T) {
	for _, truncated := range []string{`{"version":"1"`, `{"version":"1"]`} {
		if _, err := Parse([]byte(truncated)); err == nil {
			t.Fatal("invalid document terminator accepted")
		}
	}
	virtual := fstest.MapFS{"fixture": {Mode: 0600}}
	info, err := virtual.Stat("fixture")
	if err != nil {
		t.Fatal(err)
	}
	if privateCredential(info, false) {
		t.Fatal("file with no operating system owner accepted")
	}
	f := adeCheckOffline(t)
	bad := "invalid"
	f.opts.TrustServer = bad
	f.env["AGENT_BUS_INVITE_SERVER"] = bad
	f.write(t, adeCheckConnection(f.profile, func(c *Connection) { c.Servers = []string{bad} }))
	lookup := GuestLookup(f.env, f.env["HOME"], f.opts.Profile)
	if val, err := lookup(natsutil.ClientConfig{PasswordEnv: f.opts.PasswordEnv}); val != "" || err == nil {
		t.Fatal("invalid endpoint accepted")
	}
}
