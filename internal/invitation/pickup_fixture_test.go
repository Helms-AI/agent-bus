//go:build unix || windows

package invitation

import (
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/tlsutil"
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
