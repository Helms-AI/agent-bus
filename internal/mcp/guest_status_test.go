package mcp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/ryanhelms/agent-bus/internal/authority"
	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/cli"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

type statusReply struct {
	Result statusContent   `json:"result"`
	Error  json.RawMessage `json:"error"`
}
type statusContent struct {
	IsError bool         `json:"isError"`
	Content []statusText `json:"content"`
}
type statusText struct {
	Text string `json:"text"`
}

type statusFixture struct {
	home   string
	config string
}

func newStatusFixture(t *testing.T, config string) statusFixture {
	t.Helper()
	f := statusFixture{home: t.TempDir()}
	f.config = filepath.Join(f.home, "config.json")
	if err := os.WriteFile(f.config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f statusFixture) run(t *testing.T, agent, input string, success bool, args ...string) string {
	t.Helper()
	env := map[string]string{
		"HOME": f.home, "AGENT_BUS_CONFIG": f.config, "AGENT_BUS_ROOT": filepath.Join(f.home, "state"),
		"AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": "test-" + agent,
	}
	if agent == "owner" {
		env["AGENT_BUS_OPERATOR_HANDLE"] = "operator"
		env["AGENT_BUS_OPERATOR_NAME"] = "Private Operator"
		env["AGENT_BUS_ACTOR_KIND"] = "operator"
	}
	var out, stderr bytes.Buffer
	code := cli.Run(t.Context(), append([]string{"--agent", agent}, args...), cli.Runtime{
		CWD: f.home, Env: env, Stdin: strings.NewReader(input), Stdout: &out, Stderr: &stderr,
	})
	if (code == cli.ExitOK) != success {
		t.Fatalf("unexpected result from %v: exit=%d, %s", args, code, stderr.String())
	}
	return out.String()
}

func (f statusFixture) mcp(t *testing.T, agent, args string, success bool) string {
	t.Helper()
	frame := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"invite_status","arguments":` + args + `}}` + "\n"
	raw := f.run(t, agent, frame, true, "mcp")
	var reply statusReply
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}
	if success != (len(reply.Error) == 0 && !reply.Result.IsError && len(reply.Result.Content) == 1) {
		t.Fatalf("unexpected guest status reply: %s", raw)
	}
	if !success {
		return raw
	}
	return reply.Result.Content[0].Text
}

// A passive read must preserve every file, including the host's signed lease,
// mailbox cursor, direct invite envelopes and room membership records.
func (f statusFixture) digest(t *testing.T) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(f.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		h.Write([]byte(path))
		if entry.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(h.Sum(nil))
}

const localStatusConfig = `{"routes":["local"],"identity":{"collision_policy":"name"}}`

func TestGuestStatusReadOnlyAcrossCLIAndMCP(t *testing.T) {
	f := newStatusFixture(t, localStatusConfig)
	f.run(t, "owner", "", true, "room", "create", "review", "--private", "--purpose", "Private invitation details.")
	f.run(t, "owner", "", true, "room", "invite", "review", "guest", "guest-dev", "pending", "departed", "other-mailbox")
	f.run(t, "guest-dev", "", true, "room", "join", "review")
	f.run(t, "pending", "", true, "identity", "show")
	f.run(t, "stranger", "", true, "identity", "show")
	f.run(t, "departed", "", true, "room", "join", "review")
	f.run(t, "departed", "", true, "room", "leave", "review")
	before := f.digest(t)
	want := []bus.GuestState{
		{ID: "guest", Membership: bus.GuestInvited},
		{ID: "guest-dev", Membership: bus.GuestJoined, Registered: true},
		{ID: "pending", Membership: bus.GuestInvited, Registered: true},
		{ID: "absent", Membership: bus.GuestAbsent},
		{ID: "departed", Membership: bus.GuestLeft, Registered: true},
		{ID: "stranger", Membership: bus.GuestAbsent, Registered: true},
		{ID: "operator", Membership: bus.GuestAbsent}, // Operator handle is not a mailbox ID.
	}
	ids := make([]string, len(want))
	for i, row := range want {
		ids[i] = row.ID
	}
	encoded, err := json.Marshal(bus.GuestStatusRequest{Room: "review", IDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []string{
		f.run(t, "owner", "", true, "invite", "status", "--room", "review", "--ids", strings.Join(ids, ","), "--json"),
		f.mcp(t, "owner", string(encoded), true),
		f.mcp(t, "owner", string(encoded), true),
	} {
		var got bus.GuestStatusResult
		decoder := json.NewDecoder(strings.NewReader(result))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&got); err != nil || got.Room != "review" || !slices.Equal(got.Guests, want) {
			t.Fatalf("guest states: %v %s", err, result)
		}
	}
	if got := f.digest(t); before != got {
		t.Fatal("status read changed the host, room or mailbox")
	}
}

func TestGuestStatusEnforcesVisibilityAndNoRegistration(t *testing.T) {
	f := newStatusFixture(t, localStatusConfig)
	f.run(t, "owner", "", true, "room", "create", "review", "--private")
	f.run(t, "owner", "", true, "room", "invite", "review", "guest")
	f.run(t, "stranger", "", true, "identity", "show")
	before := f.digest(t)
	for _, agent := range []string{"stranger", "new-host"} {
		text := f.mcp(t, agent, `{"room":"review","ids":["guest"]}`, false)
		if strings.Contains(text, "guest") || strings.Contains(text, f.home) || strings.Contains(text, "invited") {
			t.Fatalf("disclosed private state: %s", text)
		}
	}
	for _, args := range []string{
		`{"room":"review","ids":[]}`, `{"room":"review","ids":["guest","guest"]}`,
		`{"room":"review","ids":["*"]}`, `{"room":"review","ids":["constructor"]}`,
		`{"room":"review","ids":["guest"],"agent":"owner"}`, `{"room":"review","ids":["guest"],"profile":"other"}`,
		`{"room":"../review","ids":["guest"]}`, `{"room":"review"}`,
	} {
		f.mcp(t, "owner", args, false)
	}
	for _, args := range [][]string{{"--ids", "guest,"}, {"--ids", "guest,guest"}, {"--ids", "guest", "--takeover"}, {"--ids", "guest", "--ids", "other"}} {
		f.run(t, "owner", "", false, append([]string{"invite", "status", "--room", "review"}, args...)...)
	}
	if f.digest(t) != before {
		t.Fatal("rejected a request after creating or changing state")
	}
}

func TestGuestStatusIndependentNATSPeers(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	defer server.Shutdown()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("local broker did not start")
	}
	client := natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "guests", Provision: true}
	js, err := natsutil.OpenJetStream(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	dir, err := identity.OpenNatsDirectory(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	ready := make(chan struct{})
	auth, err := authority.New(js, authority.Options{
		Client: client, Directory: dir, Provision: true, OnReady: func() { close(ready) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- auth.Serve(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not start")
	}
	connection := fmt.Sprintf(`{"type":"nats","servers":[%q],"namespace":"guests","provision":true}`, server.ClientURL())
	config := fmt.Sprintf(`{"routes":["nats"],"identity":{"collision_policy":"name"},"adapters":{"nats":%[1]s},"directory":%[1]s,"mailbox":%[1]s}`, connection)
	host, guest := newStatusFixture(t, config), newStatusFixture(t, config)
	host.run(t, "owner", "", true, "room", "create", "review", "--private")
	host.run(t, "owner", "", true, "room", "invite", "review", "guest", "guest-dev")
	guest.run(t, "guest", "", true, "room", "join", "review")
	revision := func(bucket string) uint64 {
		t.Helper()
		info, err := js.JS.StreamInfo("KV_" + bucket)
		if err != nil {
			t.Fatal(err)
		}
		return info.State.LastSeq
	}
	mailbox := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, "owner").Mailbox
	directoryBefore, mailboxBefore := revision(natsutil.DefaultIdentityBucket), revision(mailbox)
	raw := host.mcp(t, "owner", `{"room":"review","ids":["guest","guest-dev"]}`, true)
	var got bus.GuestStatusResult
	want := []bus.GuestState{
		{ID: "guest", Membership: bus.GuestJoined, Registered: true},
		{ID: "guest-dev", Membership: bus.GuestInvited},
	}
	if json.Unmarshal([]byte(raw), &got) != nil || !slices.Equal(got.Guests, want) {
		t.Fatalf("unexpected remote guest status: %s", raw)
	}
	if revision(natsutil.DefaultIdentityBucket) != directoryBefore || revision(mailbox) != mailboxBefore {
		t.Fatal("status wrote to the directory or owner mailbox")
	}
}
