package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

// A private TLS JetStream broker and authority with preprovisioned mailboxes.
func guestBroker(t *testing.T, dir, pw string, setup ...func(*adapters.NatsAdapter)) (invitation.Document, string) {
	t.Helper()
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	tls, err := tlsutil.ServerTLSConfig(cert)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
		TLS: true, TLSConfig: tls, Username: "guest", Password: pw,
	})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("test broker did not start")
	}
	doc, err := invitation.Create(invitation.CreateOptions{Server: "tls://" + srv.Addr().String(), Namespace: "demo", Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	client := natsutil.ClientConfig{
		Servers: []string{doc.Server}, Namespace: doc.Namespace, Provision: true,
		User: "guest", Password: pw, TLS: &natsutil.TLSClientConfig{CAFile: cert.CAFile},
	}
	js, err := natsutil.OpenJetStream(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { js.Close() })
	directory, err := identity.OpenNatsDirectory(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { directory.Close() })
	buckets := []string{natsutil.DefaultProtocolBucket}
	for _, mailbox := range []string{"owner", "guest", "guest-dev", "dev-cli"} {
		names := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, mailbox)
		buckets = append(buckets, names.Mailbox, names.Records)
	}
	for _, bucket := range buckets {
		if _, err := js.KV(bucket, true); err != nil {
			t.Fatal(err)
		}
	}
	ready := make(chan struct{})
	auth, err := authority.New(js, authority.Options{Client: client, Directory: directory, Provision: true, OnReady: func() { close(ready) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- auth.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("test authority did not start")
	}
	if len(setup) > 0 {
		owner, err := identity.EnsureIdentity(t.Context(), identity.EnsureOptions{
			Root: t.TempDir(), CWD: t.TempDir(), Host: "cli", Principal: "owner", Session: "test", Directory: directory,
		})
		if err != nil {
			t.Fatal(err)
		}
		adapter, err := adapters.NewNatsAdapter(adapters.NatsOptions{
			Agent: owner.Address, Principal: "owner", Config: client, Identity: owner,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { adapter.Close() })
		for _, prepare := range setup {
			prepare(adapter)
		}
	}
	return doc, cert.CAFile
}

func TestInviteConnectResumesWithVerifiedSessions(t *testing.T) {
	const passwordName = "AGENT_BUS_INVITE_PASSWORD"
	dir, pw := t.TempDir(), rand.Text()
	doc, ca := guestBroker(t, dir, pw)
	if err := invitation.WriteFile(filepath.Join(dir, "project.json"), doc); err != nil {
		t.Fatal(err)
	}
	host := t.TempDir()
	hostEnv := map[string]string{"HOME": host, passwordName: pw}
	if _, err := invitation.Join(hostEnv, invitation.JoinOptions{
		Invite: doc, Profile: "owner", Agent: "owner", Login: "guest", PasswordEnv: passwordName, TrustServer: doc.Server, CAFile: ca,
		Peers: []string{"guest", "guest-dev", "dev-cli"},
	}); err != nil {
		t.Fatal(err)
	}
	hostRoom := func(args ...string) string {
		t.Helper()
		code, out, stderr := runCLITest(t, host, hostEnv, "", append([]string{"--profile", "owner", "--json", "room"}, args...)...)
		if code != ExitOK {
			t.Fatalf("room %s failed: %s", args[0], stderr)
		}
		return out
	}
	hostRoom("create", doc.Room, "--private")
	env := map[string]string{
		"HOME": dir, "AGENT_BUS_CONFIG": filepath.Join(dir, "config.json"), "AGENT_BUS_PROFILE": "unrelated",
		"AGENT_BUS_INVITE_SERVER": doc.Server, passwordName: pw, "AGENT_BUS_ROOT": filepath.Join(dir, "unrelated"),
	}
	before := maps.Clone(env)
	args := []string{"invite", "accept", "--in", "project.json", "--trust-server", doc.Server, "--namespace", doc.Namespace,
		"--room", doc.Room, "--ca-file", ca, "--login", "guest", "--agent", "guest-dev", "--name", "Guest User", "--peers", "owner,dev-cli", "--connect", "--json"}
	code, out, stderr := runCLITest(t, dir, env, "", args...)
	if code == ExitOK || !strings.Contains(stderr, "room join") || strings.Contains(out+stderr, pw) {
		t.Fatalf("unconfirmed room accepted: %d, %s", code, stderr)
	}
	hostRoom("invite", doc.Room, "guest", "guest-dev")
	var first invitation.GuestResult
	code, out, stderr = runCLITest(t, dir, env, "", args...)
	if code != ExitOK || strings.Contains(out+stderr, pw) || json.Unmarshal([]byte(out), &first) != nil ||
		!first.Connected || !first.RoomJoined || first.Person.Created || first.Agent.Created ||
		first.Person.Device == "" || first.Agent.Device == "" || first.Person.Device == first.Agent.Device {
		t.Fatalf("retry failed: %d, %s, %s", code, out, stderr)
	}
	// The same MCP request may reconnect the prepared identities, but a
	// launcher-bound connection must never impersonate the two guests.
	data, _ := json.Marshal(doc)
	request, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": map[string]any{
			"name": "invite_accept", "arguments": map[string]any{
				"invitation": string(data), "trust_server": doc.Server, "namespace": doc.Namespace, "room": doc.Room,
				"login": "guest", "name": "Guest User", "agent": "guest-dev", "peers": []string{"owner", "dev-cli"}, "ca_file": filepath.Base(ca), "connect": true,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, bound := range []bool{true, false} {
		cmd := []string{"mcp"}
		if bound {
			cmd = append(cmd, "--agent", "owner")
		}
		code, out, stderr = runCLITest(t, dir, env, string(request)+"\n", cmd...)
		if code != ExitOK || strings.Contains(out+stderr, pw) {
			t.Fatalf("MCP connection failed: %d", code)
		}
		if bound {
			if !strings.Contains(out, "unbound connection") {
				t.Fatalf("bound MCP accepted guest registration: %s", out)
			}
		} else if !strings.Contains(out, first.Person.Device) || !strings.Contains(out, first.Agent.Device) {
			t.Fatalf("MCP did not reuse both verified identities: %s", out)
		}
	}
	if _, err := os.Stat(env["AGENT_BUS_ROOT"]); !os.IsNotExist(err) || !maps.Equal(env, before) {
		t.Fatal("guest connection changed host state or environment")
	}
	if members := hostRoom("members", doc.Room); strings.Count(members, `"status": "member"`) != 3 {
		t.Fatalf("both mailboxes were not joined: %s", members)
	}
	t.Run("SignedRoomDelivery", func(t *testing.T) {
		if _, err := invitation.Join(hostEnv, invitation.JoinOptions{
			Invite: doc, Profile: "dev-cli", Agent: "dev-cli", Login: "guest", PasswordEnv: passwordName, TrustServer: doc.Server, CAFile: ca,
			Peers: []string{"owner", "guest", "guest-dev"},
		}); err != nil {
			t.Fatal(err)
		}
		hostRoom("invite", doc.Room, "dev-cli")
		code, out, stderr := runCLITest(t, host, hostEnv, "", "--profile", "dev-cli", "room", "join", doc.Room)
		if code != ExitOK {
			t.Fatalf("join: %d %s", code, stderr)
		}
		delete(env, "AGENT_BUS_ROOT")
		code, out, stderr = runCLITest(t, dir, env, "", "--profile", "guest-dev", "--host", "cli", "--session", first.Agent.Session,
			"send", doc.Room, "QUESTION", "Review", "Can you review this?", "--mention", "dev-cli", "--responder", "dev-cli", "--json")
		var post cliRoomPost
		if code != ExitOK || json.Unmarshal([]byte(out), &post) != nil || post.Envelope.ID == "" {
			t.Fatalf("guest send: %d, %s %s", code, out, stderr)
		}
		code, out, stderr = runCLITest(t, host, hostEnv, "", "--profile", "dev-cli", "--no-register", "inbox", "--room", doc.Room, "--json")
		if code != ExitOK || strings.Contains(out, post.Envelope.ID) {
			t.Fatalf("unauthenticated reader: %d %s %s", code, out, stderr)
		}
		for _, mailbox := range []string{"owner", "dev-cli"} {
			code, out, stderr = runCLITest(t, host, hostEnv, "", "--profile", mailbox, "inbox", "--room", doc.Room, "--peek", "--json")
			var alerts []cliRoomAlert
			if code != ExitOK || json.Unmarshal([]byte(out), &alerts) != nil {
				t.Fatalf("%s failed: %d %s %s", mailbox, code, out, stderr)
			}
			seen := false
			for _, item := range alerts {
				if item.ID == post.Envelope.ID && item.Mentioned == (mailbox == "dev-cli") {
					seen = true
				}
			}
			if !seen {
				t.Fatalf("%s lost the directed question or received the wrong mention flag", mailbox)
			}
		}
	})
}
