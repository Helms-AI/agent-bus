//go:build unix

package mcp_test

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/ryanhelms/agent-bus/internal/cli"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

func TestPickupWithChatAndCLIThenVerifyMailbox(t *testing.T) {
	home := t.TempDir()
	bundle, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: home})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.LoadX509KeyPair(bundle.ServerCert, bundle.ServerKey)
	if err != nil {
		t.Fatal(err)
	}
	conf := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	pw, admin := rand.Text(), rand.Text()
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
		TLSConfig: conf.Clone(),
		Users: []*natsserver.User{
			{Username: "guest", Password: pw},
			{Username: "admin", Password: admin},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	defer ns.Shutdown()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("test broker unavailable")
	}
	_, port, _ := net.SplitHostPort(ns.Addr().String())
	server := "tls://localhost:" + port
	js, err := natsutil.OpenJetStream(t.Context(), natsutil.ClientConfig{
		Servers: []string{server}, User: "admin", Password: admin, TLS: &natsutil.TLSClientConfig{CAFile: bundle.CAFile},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	if _, err := js.KV(natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, "reviewer").Mailbox, true); err != nil {
		t.Fatal(err)
	}

	var requests atomic.Int32
	claim := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 || r.Header.Get("X-Agent-Bus-Claim") != "guest" || r.Method != http.MethodPost || r.URL.Path != "/pickup" {
			t.Error("unexpected or repeated claim")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, pw)
	}))
	claim.TLS = conf.Clone()
	claim.StartTLS()
	defer claim.Close()
	_, pickupPort, _ := net.SplitHostPort(claim.Listener.Addr().String())
	env := map[string]string{
		"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json"),
		"AGENT_BUS_INVITE_SERVER": server, "AGENT_BUS_INVITE_PICKUP_PORT": pickupPort,
	}
	doc, err := invitation.Create(invitation.CreateOptions{Server: server, Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = invitation.Accept(env, doc, invitation.GuestOptions{
		Login: "guest", Name: "Guest User", Agent: "reviewer", TrustServer: server, CAFile: bundle.CAFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	before := maps.Clone(env)
	run := func(input string, ok bool, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		code := cli.Run(t.Context(), args, cli.Runtime{Stdin: strings.NewReader(input), Stdout: &out, Stderr: &stderr, CWD: home, Env: env})
		if (code == cli.ExitOK) != ok || strings.Contains(out.String()+stderr.String(), pw) || !maps.Equal(before, env) {
			t.Fatal("incorrect status, exposed password or mutated host environment")
		}
		return out.String()
	}
	call := func(tool, profile, extra string, ok bool) string {
		t.Helper()
		frame := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"profile":%q,"trust_server":%q,"password_env":"AGENT_BUS_INVITE_PASSWORD"%s}}}`, tool, profile, server, extra)
		output := run(frame+"\n", true, "mcp")
		var reply statusReply
		if err := json.Unmarshal([]byte(output), &reply); err != nil {
			t.Fatal(err)
		}
		if ok != (len(reply.Error) == 0 && !reply.Result.IsError && len(reply.Result.Content) == 1) {
			t.Fatalf("unexpected %s reply: %s", tool, output)
		}
		if !ok {
			return ""
		}
		return reply.Result.Content[0].Text
	}
	for _, extra := range []string{"", `,"confirm":false`, `,"confirm":true,"url":"https://other.example.test/pickup"`, `,"confirm":true,"output":"somewhere"`, `,"confirm":true,"login":"admin"`, `,"confirm":true,"password":"invalid"`} {
		call("invite_pickup", "guest", extra, false)
	}
	argv := []string{"invite", "pickup", "--profile", "reviewer", "--trust-server", server, "--password-env", "AGENT_BUS_INVITE_PASSWORD", "--json"}
	run("", false, append(argv, "--url", "https://other.example.test")...)
	call("invite_check", "reviewer", "", false)
	if requests.Load() != 0 {
		t.Fatal("claim spent without confirmation")
	}
	text := call("invite_pickup", "guest", `,"confirm":true`, true)
	var picked invitation.PickupResult
	if json.Unmarshal([]byte(text), &picked) != nil || picked.Reused || !picked.Stored || picked.CredentialFile == "" {
		t.Fatal("incorrect initial pickup receipt")
	}
	var reused invitation.PickupResult
	if json.Unmarshal([]byte(run("", true, argv...)), &reused) != nil || !reused.Reused || picked.CredentialFile != reused.CredentialFile {
		t.Fatal("CLI did not reuse stored value")
	}
	verified := call("invite_check", "reviewer", "", true)
	var result invitation.CheckResult
	if json.Unmarshal([]byte(verified), &result) != nil || !result.Connected || !result.MailboxReady || result.Agent != "reviewer" || requests.Load() != 1 {
		t.Fatal("stored credential did not verify the expected guest mailbox exactly once")
	}
}
