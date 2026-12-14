package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
)

func TestGatewayCertificateChecksHostAndPublicAuthority(t *testing.T) {
	root := privateRoot(t)
	const name = "host.test"
	svc := service{registry: registry{root: root}, cfg: host.Config{StateDir: root.Name(), ServerName: name}}
	bundle, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{
		Dir: filepath.Join(root.Name(), "certs"), Hosts: []string{name},
	})
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	withTrailing := append(append([]byte{}, ca...), []byte("\nfixture trailing data\n")...)
	if err := os.WriteFile(bundle.CAFile, withTrailing, 0o600); err != nil {
		t.Fatal(err)
	}
	cert, published, err := svc.certificate()
	if err != nil || cert.Leaf == nil || string(published) != string(ca) {
		t.Fatalf("published authority did not preserve the single public CA: %v", err)
	}

	svc.cfg.ServerName = "other.test"
	if _, published, err := svc.certificate(); published != nil || err == nil {
		t.Fatalf("certificate for a different host was accepted: %v", err)
	}
	svc.cfg.ServerName = name
	leaf, err := os.ReadFile(bundle.ServerCert)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{leaf, []byte("damaged PEM"), nil} {
		if invalid == nil {
			if err := os.Remove(bundle.CAFile); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(bundle.CAFile, invalid, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, payload, err := svc.certificate(); payload != nil || err == nil {
			t.Fatalf("invalid CA returned public authority: %v", err)
		}
	}
}

type statusDirectory struct {
	network network
	err     error
}

func (f statusDirectory) status(context.Context) (network, error) { return f.network, f.err }
func (f statusDirectory) lookup(context.Context, netip.Addr) (identity, error) {
	return identity{}, denied
}

func TestGatewayRequiresLiveMatchingPrivateInterface(t *testing.T) {
	const name = "host.test"
	cfg := host.Config{ServerName: name}
	for _, tc := range []struct {
		state    string
		dns      string
		ip       string
		contains string
	}{
		{"Stopped", name + ".", "", "must match"},
		{"Running", "different.test.", "", "must match"},
		{"Running", "HOST.TEST.", "", "no Tailscale address"},
		{"Running", name + ".", "127.0.0.1", "not authorized"},
	} {
		var status network
		status.BackendState = tc.state
		status.Self.DNSName = tc.dns
		if tc.ip != "" {
			status.Self.TailscaleIPs = []netip.Addr{netip.MustParseAddr(tc.ip)}
		}
		svc := service{registry: registry{directory: statusDirectory{network: status}}, cfg: cfg}
		if err := svc.serve(t.Context(), tls.Certificate{}); err == nil || !strings.Contains(err.Error(), tc.contains) {
			t.Fatalf("gateway accepted unusable address for %s %s: %v", tc.state, tc.ip, err)
		}
	}
	fixtureErr := errors.New("fixture local lookup unavailable")
	svc := service{registry: registry{directory: statusDirectory{err: fixtureErr}}, cfg: cfg}
	if err := svc.serve(t.Context(), tls.Certificate{}); !errors.Is(err, fixtureErr) {
		t.Fatalf("gateway hid discovery error: %v", err)
	}
}
