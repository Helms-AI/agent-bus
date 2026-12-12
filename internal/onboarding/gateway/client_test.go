//go:build unix

package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

// Use the shipped client against the shipped handler. Only the private
// directory lookup is substituted so the test needs no real user or tunnel.
func TestPairedGuestClaimsOnceAcrossBothProfiles(t *testing.T) {
	root := privateRoot(t)
	pw := rand.Text()
	if err := exclusive(root, "broker.env", []byte("NATS_PASS_GUEST="+pw+"\n")); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	bundle, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: home})
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, err := tlsutil.ServerTLSConfig(bundle)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig.MinVersion = tls.VersionTLS13
	var calls atomic.Int32
	handler := &pickup{
		host: "localhost", root: root, issued: func(login string) bool { return login == "guest" },
		validate: func(_ context.Context, ip netip.Addr) (binding, error) {
			calls.Add(1)
			if !ip.IsLoopback() {
				return binding{}, denied
			}
			return sample(), nil
		},
	}
	server := httptest.NewUnstartedServer(handler)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	handler.authority = net.JoinHostPort(handler.host, port)
	server.TLS = tlsConfig
	server.StartTLS()
	t.Cleanup(server.Close)
	doc, err := invitation.Create(invitation.CreateOptions{Server: "tls://localhost:4222", Namespace: "example", Room: "development"})
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json"),
		"AGENT_BUS_INVITE_SERVER": doc.Server, "AGENT_BUS_INVITE_PICKUP_PORT": port,
	}
	_, err = invitation.Accept(env, doc, invitation.GuestOptions{
		Login: "guest", Name: "Guest Developer", Agent: "guest-dev", TrustServer: doc.Server, CAFile: bundle.CAFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, profile := range []string{"guest", "guest-dev"} {
		result, err := invitation.Pickup(t.Context(), env, invitation.CheckOptions{
			Profile: profile, TrustServer: doc.Server, PasswordEnv: "AGENT_BUS_INVITE_PASSWORD",
		})
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(result)
		if err != nil || strings.Contains(string(encoded), pw) || !result.Stored || result.Reused != (i > 0) || calls.Load() != 1 {
			t.Fatal("expected one private pickup shared by both profiles")
		}
	}
	if _, err := root.Lstat(consumedPath("guest")); err != nil {
		t.Fatal("guest claim was not consumed")
	}
}
