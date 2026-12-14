package invitation

import (
	"crypto/rand"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestADEInvitationMailboxReadiness(t *testing.T) {
	env, _, guest := guestFixture(t)
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: env["HOME"]})
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := tlsutil.ServerTLSConfig(cert)
	if err != nil {
		t.Fatal(err)
	}
	pw := rand.Text()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
		TLS: true, TLSConfig: serverTLS, Username: guest.Login, Password: pw,
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("disposable server not ready")
	}
	doc, err := Create(CreateOptions{Server: "tls://" + server.Addr().String(), Namespace: "review", Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	guest.TrustServer = doc.Server
	guest.CAFile = cert.CAFile
	opts := CheckOptions{Profile: guest.Agent, TrustServer: doc.Server, PasswordEnv: "AGENT_BUS_INVITE_PASSWORD"}
	env["AGENT_BUS_INVITE_SERVER"] = doc.Server
	env[opts.PasswordEnv] = pw
	if _, err := Accept(env, doc, guest); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// A read-only check cannot provision its own missing mailbox.
	for range 2 {
		got, err := Check(ctx, env, opts)
		if !buserr.HasCode(err, "network") || got.Connected || got.MailboxReady {
			t.Fatal("missing mailbox reported ready")
		}
	}
	cfg := natsutil.ClientConfig{Servers: []string{doc.Server}, Namespace: doc.Namespace, Provision: true, User: guest.Login, Password: pw, TLS: &natsutil.TLSClientConfig{CAFile: cert.CAFile}}
	js, err := natsutil.OpenJetStream(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	if _, err := js.KV(natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, guest.Agent).Mailbox, true); err != nil {
		t.Fatal(err)
	}
	got, err := Check(ctx, env, opts)
	if err != nil || !got.Connected || !got.MailboxReady || got.RoomJoined || got.Profile != opts.Profile || got.Agent != guest.Agent || got.Namespace != doc.Namespace || got.Server != doc.Server || len(got.NextSteps) != 2 {
		t.Fatalf("unexpected readiness %+v: %v", got, err)
	}
}
