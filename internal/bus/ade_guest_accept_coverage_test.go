package bus

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func adeGuestRequest(doc invitation.Document) GuestAcceptance {
	return GuestAcceptance{Connect: true, GuestOptions: invitation.GuestOptions{
		Login: "guest", Agent: "guest-dev", Name: "Guest User", Peers: []string{"owner"},
		TrustServer: doc.Server, Namespace: doc.Namespace, Room: doc.Room,
	}}
}

func TestADEGuestAcceptExplicitConfirmation(t *testing.T) {
	doc, err := invitation.Create(invitation.CreateOptions{Server: "tls://127.0.0.1:4222", Namespace: "demo", Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	env := map[string]string{"HOME": dir, "AGENT_BUS_CONFIG": filepath.Join(dir, "bus.json"), "AGENT_BUS_INVITE_SERVER": doc.Server}
	req := adeGuestRequest(doc)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := AcceptGuest(ctx, dir, env, doc, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
	bound := WithHostActor(t.Context(), HostActor{Principal: "owner", Kind: identity.ActorKindAgent})
	if _, err := AcceptGuest(bound, dir, env, doc, req); !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), "unbound connection") {
		t.Fatalf("launcher-bound activation: %v", err)
	}
	for _, tc := range []struct {
		name, message string
		change        func(*GuestAcceptance)
	}{
		{"missing trust", "pin the verified broker", func(r *GuestAcceptance) { r.TrustServer = "" }},
		{"different broker", "pin the verified broker", func(r *GuestAcceptance) { r.TrustServer = "tls://127.0.0.1:4223" }},
		{"different namespace", "confirm the invitation", func(r *GuestAcceptance) { r.Namespace = "other" }},
		{"missing room", "confirm the invitation", func(r *GuestAcceptance) { r.Room = "" }},
		{"same mailbox", "distinct agent ID", func(r *GuestAcceptance) { r.Agent = r.Login }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := req
			tc.change(&changed)
			got, err := AcceptGuest(t.Context(), dir, env, doc, changed)
			if !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), tc.message) || got.Person.Created || got.Agent.Created || got.Connected {
				t.Fatalf("unexpected confirmation result: %+v, %v", got, err)
			}
		})
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("rejected request changed guest state: %v %v", entries, err)
	}

	req.Connect = false
	offline, err := AcceptGuest(bound, dir, env, doc, req)
	if err != nil || !offline.Person.Created || !offline.Agent.Created || offline.Connected || offline.RoomJoined || offline.Person.Device != "" || offline.Agent.Device != "" {
		t.Fatalf("offline preparation: %+v %v", offline, err)
	}
	if offline.Person.ActorKind != identity.ActorKindOperator || offline.Agent.ActorKind != identity.ActorKindAgent || offline.Person.Session == offline.Agent.Session {
		t.Fatal("expected independent operator and agent sessions")
	}
	req.Connect = true
	if _, err := AcceptGuest(t.Context(), dir, env, doc, req); !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), "profiles saved") {
		t.Fatalf("missing credential: %v", err)
	}
	req.Connect = false
	resumed, err := AcceptGuest(t.Context(), dir, env, doc, req)
	if err != nil || resumed.Person.Created || resumed.Agent.Created || resumed.Person.Session != offline.Person.Session || resumed.Agent.Session != offline.Agent.Session {
		t.Fatalf("interrupted registration lost guest profiles: %+v %v", resumed, err)
	}
}

// The production guest profiles require a pinned TLS endpoint. Provision only
// this fixture's mailboxes and use the real authority for private room joins.
func adeGuestBroker(t *testing.T, pw string) (invitation.Document, string) {
	t.Helper()
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := tlsutil.ServerTLSConfig(cert)
	if err != nil {
		t.Fatal(err)
	}
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
		TLS: true, TLSConfig: serverTLS, Username: "guest", Password: pw,
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("guest broker startup timed out")
	}
	doc, err := invitation.Create(invitation.CreateOptions{Server: "tls://" + server.Addr().String(), Namespace: "guestdemo"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := natsutil.ClientConfig{Servers: []string{doc.Server}, Namespace: doc.Namespace, Provision: true,
		User: "guest", Password: pw, TLS: &natsutil.TLSClientConfig{CAFile: cert.CAFile}}
	js, err := natsutil.OpenJetStream(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	dir, err := identity.OpenNatsDirectory(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	buckets := []string{natsutil.DefaultProtocolBucket}
	for _, mailbox := range []string{"owner", "guest", "guest-dev"} {
		names := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, mailbox)
		buckets = append(buckets, names.Mailbox, names.Records)
	}
	for _, bucket := range buckets {
		if _, err := js.KV(bucket, true); err != nil {
			t.Fatal(err)
		}
	}
	ready := make(chan struct{})
	auth, err := authority.New(js, authority.Options{Client: cfg, Directory: dir, Provision: true, OnReady: func() { close(ready) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = auth.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-ready:
	case <-done:
		t.Fatal("guest authority stopped before becoming ready")
	case <-time.After(5 * time.Second):
		t.Fatal("guest authority startup timed out")
	}
	return doc, cert.CAFile
}

func TestADEGuestAcceptResumesPartialRoomJoin(t *testing.T) {
	ctx := t.Context()
	const passwordName = "AGENT_BUS_INVITE_PASSWORD"
	pw := rand.Text()
	doc, ca := adeGuestBroker(t, pw)
	guestHome := t.TempDir()
	env := map[string]string{"HOME": guestHome, "AGENT_BUS_CONFIG": filepath.Join(guestHome, "config.json"),
		"AGENT_BUS_INVITE_SERVER": doc.Server, passwordName: pw, "AGENT_BUS_PROFILE": "unrelated",
		"AGENT_BUS_ROOT": filepath.Join(guestHome, "unrelated")}
	original := maps.Clone(env)
	req := adeGuestRequest(doc)
	req.CAFile = ca

	// Registration alone must not automatically join a room.
	pair, err := AcceptGuest(ctx, guestHome, env, doc, req)
	if err != nil || !pair.Connected || pair.RoomJoined || !pair.Person.Created || !pair.Agent.Created {
		t.Fatalf("register guest without a room: %v", err)
	}
	if !envelope.Hex64Re.MatchString(pair.Person.Device) || !envelope.Hex64Re.MatchString(pair.Agent.Device) || pair.Agent.Device == pair.Person.Device {
		t.Fatal("expected two distinct device fingerprints")
	}

	doc.Room = "review"
	req.Room = doc.Room
	ownerHome := t.TempDir()
	ownerEnv := map[string]string{"HOME": ownerHome, passwordName: pw, "HARNESS_SPI_NO_REGISTER": "1"}
	if _, err := invitation.Join(ownerEnv, invitation.JoinOptions{Invite: doc, Profile: "owner", Agent: "owner", Login: req.Login,
		TrustServer: doc.Server, PasswordEnv: passwordName, CAFile: ca, Peers: []string{req.Login, req.Agent}}); err != nil {
		t.Fatal(err)
	}
	owner, err := Open(ctx, OpenOptions{CWD: ownerHome, Env: ownerEnv, Profile: "owner", Host: "cli", Session: "room-host", NeedProtocol: true})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	private := true
	rooms := owner.Router.Rooms
	if _, err := rooms.Create(ctx, adapters.CreateRoomInput{Name: doc.Room}, &private); err != nil {
		t.Fatal(err)
	}
	if _, err := rooms.Invite(ctx, doc.Room, []string{req.Login}); err != nil {
		t.Fatal(err)
	}
	partial, err := AcceptGuest(ctx, guestHome, env, doc, req)
	if err == nil || !strings.Contains(err.Error(), "room join for "+req.Agent) || !strings.Contains(err.Error(), "Earlier joins") || strings.Contains(err.Error(), pw) || partial.RoomJoined || partial.Connected {
		t.Fatal("expected actionable agent join failure without a completed registration result")
	}

	assertJoined := func(wantAgent bool) {
		t.Helper()
		rows, err := rooms.Members(ctx, doc.Room)
		if err != nil {
			t.Fatal(err)
		}
		joined := make(map[string]bool)
		for _, row := range rows {
			if row.Status == "member" {
				joined[row.Address] = true
			}
		}
		if !joined[req.Login] || joined[req.Agent] != wantAgent {
			t.Fatalf("unexpected joined mailboxes: %v", joined)
		}
	}
	assertJoined(false)
	if _, err := rooms.Invite(ctx, doc.Room, []string{req.Agent}); err != nil {
		t.Fatal(err)
	}
	resumed, err := AcceptGuest(ctx, guestHome, env, doc, req)
	if err != nil || !resumed.RoomJoined || !resumed.Connected || resumed.Person.Created || resumed.Agent.Created {
		t.Fatalf("resume room join: %v", err)
	}
	assertJoined(true)
	if pair.Person.Device != resumed.Person.Device || pair.Agent.Device != resumed.Agent.Device || !strings.Contains(strings.Join(resumed.NextSteps, " "), "identity_ensure") {
		t.Fatal("retry must retain both devices and direct the guest to resume separate connections")
	}
	if _, err := os.Stat(env["AGENT_BUS_ROOT"]); !errors.Is(err, os.ErrNotExist) || !maps.Equal(original, env) {
		t.Fatal("guest activation changed host configuration or state")
	}
}

func TestADEGuestAcceptMissingMailbox(t *testing.T) {
	pw := rand.Text()
	doc, ca := adeGuestBroker(t, pw)
	dir := t.TempDir()
	env := map[string]string{"HOME": dir, "AGENT_BUS_INVITE_SERVER": doc.Server, "AGENT_BUS_INVITE_PASSWORD": pw}
	req := adeGuestRequest(doc)
	req.Agent = "unprovisioned"
	req.CAFile = ca
	result, err := AcceptGuest(t.Context(), dir, env, doc, req)
	if err == nil || !strings.Contains(err.Error(), "Could not open "+req.Agent) || strings.Contains(err.Error(), pw) || result.Connected || result.Person.Device != "" {
		t.Fatal("missing mailbox must produce a sanitized registration error and no partial result")
	}
	req.Connect = false
	saved, err := AcceptGuest(t.Context(), dir, env, doc, req)
	if err != nil || saved.Person.Created || saved.Agent.Created || saved.Agent.Mailbox != req.Agent {
		t.Fatalf("profiles were not reusable after opening the second mailbox failed: %v", err)
	}
}
