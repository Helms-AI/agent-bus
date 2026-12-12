//go:build unix

package invitation

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

type pickupFixture struct {
	env      map[string]string
	opts     CheckOptions
	cert     *tlsutil.CertBundle
	requests atomic.Int32
}

func setupPickup(t *testing.T, handler http.HandlerFunc, version uint16) *pickupFixture {
	t.Helper()
	home := t.TempDir()
	certs, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: home})
	if err != nil {
		t.Fatal(err)
	}
	conf, err := tlsutil.ServerTLSConfig(certs)
	if err != nil {
		t.Fatal(err)
	}
	conf.MaxVersion = version
	f := &pickupFixture{cert: certs, opts: CheckOptions{Profile: "person", TrustServer: "tls://localhost:4222", PasswordEnv: "AGENT_BUS_INVITE_TEAM_PASSWORD"}}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/pickup" || r.Host != "localhost:"+f.env["AGENT_BUS_INVITE_PICKUP_PORT"] ||
			r.TLS == nil || r.TLS.ServerName != "localhost" || r.TLS.Version != tls.VersionTLS13 || r.ContentLength != 0 ||
			len(r.Header.Values("X-Agent-Bus-Claim")) != 1 || r.Header.Get("X-Agent-Bus-Claim") != "participant" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected pickup request")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		handler(w, r)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = conf
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	f.env = map[string]string{"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json"), "AGENT_BUS_INVITE_SERVER": f.opts.TrustServer, "AGENT_BUS_INVITE_PICKUP_PORT": port}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	doc, err := Create(CreateOptions{Server: f.opts.TrustServer, Namespace: "team", Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Accept(f.env, doc, GuestOptions{Login: "participant", Agent: "reviewer", Name: "Sample Guest", PersonProfile: "person", AgentProfile: "worker", TrustServer: doc.Server, PasswordEnv: f.opts.PasswordEnv, CAFile: f.cert.CAFile})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestPickupOneSharedPrivateCredential(t *testing.T) {
	pw := rand.Text()
	f := setupPickup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, pw) }, tls.VersionTLS13)
	before := maps.Clone(f.env)
	got, err := Pickup(t.Context(), f.env, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), pw) || strings.Contains(string(data), f.env["HOME"]) || !got.Stored || got.Reused || got.PasswordEnv != f.opts.PasswordEnv || filepath.Dir(got.CredentialFile) != "credentials" {
		t.Fatal("incorrect or unsafe pickup response")
	}
	path := filepath.Join(f.env["HOME"], got.CredentialFile)
	info, err := os.Lstat(path)
	if err != nil || !privateCredential(info, false) {
		t.Fatal("credential file is not private")
	}
	stored, err := os.ReadFile(path)
	if err != nil || string(stored) != pw {
		t.Fatal("incorrect credential contents")
	}
	worker := f.opts
	worker.Profile = "worker"
	reused, err := Pickup(t.Context(), f.env, worker)
	if err != nil || !reused.Reused || reused.CredentialFile != got.CredentialFile || f.requests.Load() != 1 {
		t.Fatal("second profile repeated pickup")
	}
	resolved, err := WithGuestCredential(f.env, worker)
	if err != nil || resolved[worker.PasswordEnv] != pw || !maps.Equal(before, f.env) {
		t.Fatal("could not resolve isolated credential without mutating host")
	}
	replacement := rand.Text()
	f.env[worker.PasswordEnv] = replacement
	resolved, err = WithGuestCredential(f.env, worker)
	if err != nil || resolved[worker.PasswordEnv] != replacement {
		t.Fatal("explicit environment did not take precedence")
	}
	delete(f.env, worker.PasswordEnv)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WithGuestCredential(f.env, worker); err == nil {
		t.Fatal("accepted insecure credential permissions")
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil || f.requests.Load() != 1 {
		t.Fatal("overwrote insecure credential")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(f.env["HOME"], "hardlink")); err != nil {
		t.Fatal(err)
	}
	if _, err := WithGuestCredential(f.env, worker); err == nil {
		t.Fatal("accepted a multiply linked credential")
	}
}

func TestPickupScopeAndHostPin(t *testing.T) {
	pw := rand.Text()
	f := setupPickup(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, pw) }, tls.VersionTLS13)
	for key, values := range map[string][]string{
		"AGENT_BUS_INVITE_SERVER":      {"", "tls://localhost:5222"},
		"AGENT_BUS_INVITE_PICKUP_PORT": {"0", "65536", "4222", "abc", "4443/other"},
	} {
		for _, v := range values {
			env := maps.Clone(f.env)
			env[key] = v
			if _, err := Pickup(t.Context(), env, f.opts); err == nil {
				t.Fatal("accepted invalid host settings")
			}
		}
	}
	invalid := f.opts
	invalid.PasswordEnv = "HOME"
	if _, err := Pickup(t.Context(), f.env, invalid); err == nil {
		t.Fatal("accepted unrelated credential variable")
	}
	if f.requests.Load() != 0 {
		t.Fatal("unverified settings reached the gateway")
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err != nil {
		t.Fatal(err)
	}
	newDoc, err := Create(CreateOptions{Server: "tls://localhost:6222"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Accept(f.env, newDoc, GuestOptions{Login: "participant", Agent: "other-dev", Name: "Sample Guest", PersonProfile: "other", TrustServer: newDoc.Server, PasswordEnv: f.opts.PasswordEnv, CAFile: f.cert.CAFile})
	if err != nil {
		t.Fatal(err)
	}
	other := f.opts
	other.Profile = "other"
	other.TrustServer = newDoc.Server
	env := maps.Clone(f.env)
	env["AGENT_BUS_INVITE_SERVER"] = newDoc.Server
	if _, err := WithGuestCredential(env, other); err == nil {
		t.Fatal("reused credential for different broker")
	}
	sameDoc, err := Create(CreateOptions{Server: f.opts.TrustServer})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Accept(f.env, sameDoc, GuestOptions{Login: "separate", Agent: "separate-dev", Name: "Sample Guest", TrustServer: sameDoc.Server, PasswordEnv: f.opts.PasswordEnv, CAFile: f.cert.CAFile})
	if err != nil {
		t.Fatal(err)
	}
	other = f.opts
	other.Profile = "separate"
	if _, err := WithGuestCredential(f.env, other); err == nil {
		t.Fatal("reused credential for different login")
	}
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(cert.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.cert.CAFile, pem, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WithGuestCredential(f.env, f.opts); err == nil {
		t.Fatal("reused credential after CA rotation")
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil {
		t.Fatal("trusted a gateway with a different CA")
	}
	if err := os.WriteFile(f.cert.CAFile, bytes.Repeat(pem, 2), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil || f.requests.Load() != 1 {
		t.Fatal("reused a different or ambiguous CA")
	}
}

func TestPickupRejectsUnsafeStorage(t *testing.T) {
	f := setupPickup(t, func(http.ResponseWriter, *http.Request) { t.Error("unsafe destination spent a claim") }, tls.VersionTLS13)
	base := filepath.Join(f.env["HOME"], "credentials")
	if err := os.Symlink(t.TempDir(), base); err != nil {
		t.Fatal(err)
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil {
		t.Fatal("followed credentials directory link")
	}
	if err := os.Remove(base); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil {
		t.Fatal("accepted non-private credential directory")
	}
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	doc, err := checkedProfile(f.env, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := trustedPickup(f.opts, doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.cert.CAFile, filepath.Join(base, scope.name)); err != nil {
		t.Fatal(err)
	}
	if _, err := Pickup(t.Context(), f.env, f.opts); err == nil || f.requests.Load() != 0 {
		t.Fatal("followed credential file link")
	}
}

func TestPickupRejectsUnexpectedGatewayReplies(t *testing.T) {
	pw := rand.Text()
	for _, tc := range []struct {
		name string
		code int
		body string
		tls  uint16
	}{
		{"expired", 404, pw, tls.VersionTLS13}, {"redirect", 307, pw, tls.VersionTLS13}, {"short", 200, "short", tls.VersionTLS13},
		{"oversize", 200, strings.Repeat("x", 513), tls.VersionTLS13}, {"multiline", 200, pw + "\n", tls.VersionTLS13},
		{"control", 200, pw + "\x00", tls.VersionTLS13}, {"old TLS", 200, pw, tls.VersionTLS12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupPickup(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/again")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}, tc.tls)
			if _, err := Pickup(t.Context(), f.env, f.opts); err == nil || strings.Contains(err.Error(), pw) {
				t.Fatal("accepted or revealed invalid response")
			}
			if rows, err := os.ReadDir(filepath.Join(f.env["HOME"], "credentials")); err != nil || len(rows) != 0 {
				t.Fatal("unsuccessful claim left credential data")
			}
			want := int32(1)
			if tc.tls == tls.VersionTLS12 {
				want = 0
			}
			if count := f.requests.Load(); count != want {
				t.Fatalf("unexpected number of requests: %d", count)
			}
		})
	}
}
