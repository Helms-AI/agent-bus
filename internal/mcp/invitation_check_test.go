package mcp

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

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

func TestInvitationCheckReadOnlyTLSMailbox(t *testing.T) {
	dir := t.TempDir()
	cert, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, err := tlsutil.ServerTLSConfig(cert)
	if err != nil {
		t.Fatal(err)
	}
	// The guest can request metadata for precisely one stream. It cannot
	// register a session, provision a mailbox or read messages.
	bucket := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, "reviewer").Mailbox
	password := rand.Text()
	adminPassword := rand.Text()
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
		NoLog: true, NoSigs: true, TLSConfig: tlsConfig,
		Users: []*natsserver.User{
			{Username: "admin", Password: adminPassword},
			{Username: "alice", Password: password, Permissions: &natsserver.Permissions{
				Publish:   &natsserver.SubjectPermission{Allow: []string{"$JS.API.STREAM.INFO.KV_" + bucket}},
				Subscribe: &natsserver.SubjectPermission{Allow: []string{"_INBOX.alice.>"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	defer ns.Shutdown()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("TLS broker did not start")
	}
	url := "tls://" + ns.Addr().String()
	const passwordName = "AGENT_BUS_INVITE_TEAM_PASSWORD"
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(dir, "config.json"), "AGENT_BUS_PROFILE": "existing"}
	server := NewServer(ServerOptions{CWD: home, Env: env})
	text, failed, rpcErr := callToolJSON(t, server, env, "invite_create", map[string]any{"server": url})
	var invite createdInvitation
	if failed || rpcErr != nil || json.Unmarshal([]byte(text), &invite) != nil {
		t.Fatalf("unable to create invitation %s %v", text, rpcErr)
	}
	args := map[string]any{"profile": "team", "trust_server": url, "password_env": passwordName}
	join := maps.Clone(args)
	join["invitation"] = invite.Invitation
	join["login"] = "alice"
	join["agent"] = "reviewer"
	join["ca_file"] = filepath.Base(cert.CAFile)
	if text, failed, rpcErr := callToolJSON(t, server, env, "invite_join", join); failed || rpcErr != nil {
		t.Fatalf("unable to join %s %v", text, rpcErr)
	}
	profilePath := filepath.Join(dir, "profiles", "team.json")
	profileData, err := os.ReadFile(profilePath)
	var profile invitation.Profile
	if err != nil || json.Unmarshal(profileData, &profile) != nil {
		t.Fatalf("could not load invitation profile: %v", err)
	}
	if _, ok := profile.Registry.Agents["reviewer"]; !ok || len(profile.Registry.Agents) != 1 {
		t.Fatal("a login and no trusted peers must allow only the local mailbox ID")
	}
	checkFails := func(want string) {
		t.Helper()
		text, failed, rpcErr := callToolJSON(t, server, env, "invite_check", args)
		if !failed || rpcErr != nil || !strings.Contains(text, want) || strings.Contains(text, password) {
			t.Fatalf("check should fail with %q, received %q %v", want, text, rpcErr)
		}
	}
	checkFails("AGENT_BUS_INVITE_SERVER")
	env["AGENT_BUS_INVITE_SERVER"] = url
	checkFails("secret manager")
	env[passwordName] = password
	for _, changed := range []string{
		strings.Replace(string(profileData), `"provision": false`, `"provision": true`, 1),
		strings.Replace(string(profileData), `"user": "alice"`, `"user": "alice", "token_env": "OTHER_TOKEN"`, 1),
		strings.ReplaceAll(string(profileData), `"ca_file":`, `"insecure": true, "ca_file":`),
		string(profileData) + "{}",
	} {
		if err := os.WriteFile(profilePath, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		checkFails("isolated invitation profile")
	}
	if err := os.WriteFile(profilePath, profileData, 0o600); err != nil {
		t.Fatal(err)
	}
	args["trust_server"] = testInviteURL
	checkFails("AGENT_BUS_INVITE_SERVER")
	env["AGENT_BUS_INVITE_SERVER"] = testInviteURL
	checkFails("isolated invitation profile")
	args["trust_server"] = url
	env["AGENT_BUS_INVITE_SERVER"] = url
	env[passwordName] = rand.Text()
	checkFails("broker verification failed")
	env[passwordName] = password
	checkFails("mailbox unavailable")

	admin, err := natsutil.OpenJetStream(context.Background(), natsutil.ClientConfig{
		Servers: []string{url}, User: "admin", Password: adminPassword, TLS: &natsutil.TLSClientConfig{CAFile: cert.CAFile},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.KV(bucket, false); err == nil {
		t.Fatal("probe provisioned a missing mailbox")
	}
	box, err := admin.KV(bucket, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Put("marker", []byte("unread")); err != nil {
		t.Fatal(err)
	}
	before := maps.Clone(env)
	text, failed, rpcErr = callToolJSON(t, server, env, "invite_check", args)
	var checked invitation.CheckResult
	if failed || rpcErr != nil || json.Unmarshal([]byte(text), &checked) != nil || !checked.Connected || !checked.MailboxReady || checked.RoomJoined ||
		checked.Profile != "team" || checked.Agent != "reviewer" || checked.Server != url || checked.Namespace != "bus" ||
		len(checked.NextSteps) == 0 || strings.Contains(text, password) || strings.Contains(text, "unread") {
		t.Fatalf("unexpected check result %q %v", text, rpcErr)
	}
	if !maps.Equal(before, env) {
		t.Fatal("probe changed the host environment")
	}
	if entry, err := box.Get("marker"); err != nil || string(entry.Value()) != "unread" {
		t.Fatal("probe altered mailbox data")
	}
	if files, err := os.ReadDir(home); err != nil || len(files) > 0 {
		t.Fatal("probe created local state")
	}
}
