package natsutil

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestMailboxProbeChecksProvisioningOnVerifiedTLSBroker(t *testing.T) {
	certFixture := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certFixture.Close)
	cert := certFixture.Certificate()
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	caPath := filepath.Join(t.TempDir(), "fixture-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	const login = "fixture-reader"
	value := rand.Text()
	broker, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
		Username: login, Password: value, TLS: true,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: certFixture.TLS.Certificates},
	})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(broker.Shutdown)
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("fixture broker did not start")
	}
	endpoint := "tls://" + broker.Addr().String()

	const userEnv, passwordEnv = "FIXTURE_LOGIN", "AGENT_BUS_INVITE_FIXTURE_PASSWORD"
	cfg := ClientConfig{
		Servers: []string{endpoint}, Name: "fixture mailbox verifier", InboxPrefix: InboxPrefixFor(login),
		UserEnv: userEnv, PasswordEnv: passwordEnv, TimeoutMS: 1000, TLS: &TLSClientConfig{CAFile: caPath},
	}
	env := map[string]string{userEnv: login, passwordEnv: value, "AGENT_BUS_INVITE_SERVER": endpoint}
	js, err := OpenJetStream(t.Context(), cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	mailbox := MailboxBuckets(DefaultMailboxBucket, "reader").Mailbox
	if _, err := js.KV(mailbox, true); err != nil {
		t.Fatal(err)
	}
	probe := MailboxProbe{Server: endpoint, Agent: "reader", User: login, Password: value, RootCAs: roots}
	if err := ProbeMailbox(t.Context(), probe); err != nil {
		t.Fatalf("provisioned mailbox did not verify: %v", err)
	}
	missing := probe
	missing.Agent = "unprovisioned"
	if err := ProbeMailbox(t.Context(), missing); !buserr.HasCode(err, "network") {
		t.Fatalf("unprovisioned mailbox verification = %v", err)
	}
	invalid := probe
	invalid.User = ""
	if err := ProbeMailbox(t.Context(), invalid); !buserr.HasCode(err, "usage") {
		t.Fatalf("missing login verification = %v", err)
	}
	invalid = probe
	other := rand.Text()
	invalid.Password = other
	if err := ProbeMailbox(t.Context(), invalid); !buserr.HasCode(err, "network") {
		t.Fatalf("incorrect credential verified: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ProbeMailbox(ctx, probe); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled mailbox verification = %v", err)
	}
	env[passwordEnv] = rand.Text()
	if got, err := OpenNats(t.Context(), cfg, env); !buserr.HasCode(err, "nats_auth") {
		if got != nil {
			got.Close()
		}
		t.Fatalf("incorrect broker credential error = %v", err)
	}
}
