package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

type submissionReply struct {
	SubmissionID string            `json:"submission_id"`
	Envelope     envelope.Envelope `json:"envelope"`
	Delivered    []struct {
		Adapter string               `json:"adapter"`
		Receipt adapters.SendReceipt `json:"receipt"`
	} `json:"delivered"`
	Failed []json.RawMessage `json:"failed"`
}

func submissionTool(t *testing.T, f statusFixture, actor, tool, inputs string, success bool) submissionReply {
	t.Helper()
	frame := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + inputs + `}}` + "\n"
	raw := f.run(t, actor, frame, true, "mcp")
	var response statusReply
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		t.Fatal(err)
	}
	if success != (len(response.Error) == 0 && !response.Result.IsError && len(response.Result.Content) == 1) {
		t.Fatalf("%s success = %v, expected %v", tool, !success, success)
	}
	var result submissionReply
	if success {
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
	} else if strings.Contains(raw, "Private note") || strings.Contains(raw, "session_auth") || strings.Contains(raw, f.home) {
		t.Fatal("unconfirmed lookup exposed message or session data")
	}
	return result
}

func TestRoomSubmissionStatusIsReadOnlyAndBoundToSender(t *testing.T) {
	f := newStatusFixture(t, localStatusConfig)
	f.run(t, "owner", "", true, "room", "create", "review", "--private")
	f.run(t, "owner", "", true, "room", "create", "other", "--private")
	f.run(t, "owner", "", true, "room", "invite", "review", "guest")
	f.run(t, "guest", "", true, "room", "join", "review")
	const args = `{"room":"review","to":"review","marker":"PROGRESS","needs":"none","subject":"Update","body":"Private note.","submission_id":"post-1","mention_addresses":["guest"]}`
	sent := submissionTool(t, f, "owner", "send", args, true)
	before := f.digest(t)
	const status = "room_submission_status"
	for range 2 {
		got := submissionTool(t, f, "owner", status, args, true)
		if got.SubmissionID != "post-1" || got.Envelope.ID == "" || got.Envelope.ID != sent.Envelope.ID || got.Envelope.From != "owner" || got.Envelope.ReplyTo != nil || got.Envelope.Thread != sent.Envelope.Thread || got.Envelope.Body != "Private note." || len(got.Delivered) != 1 || got.Delivered[0].Receipt.Ref != sent.Delivered[0].Receipt.Ref || got.Failed == nil || len(got.Failed) > 0 {
			t.Fatal("did not return the original successful send result")
		}
	}
	for _, invalid := range []string{
		strings.ReplaceAll(args, "review", "other"), strings.Replace(args, "review", "guest", 1),
		strings.Replace(args, "post-1", "absent", 1), strings.Replace(args, "Private note.", "Changed note.", 1),
		strings.Replace(args, "Update", "Other", 1), strings.Replace(args, `["guest"]`, "[]", 1),
		strings.Replace(args, "PROGRESS", "NOTE", 1), strings.Replace(args, `"needs":"none"`, `"needs":"ack"`, 1),
		strings.Replace(args, `"submission_id":"post-1",`, "", 1), strings.Replace(args, "{", `{"from":"owner",`, 1),
	} {
		submissionTool(t, f, "owner", status, invalid, false)
	}
	submissionTool(t, f, "guest", status, args, false)
	submissionTool(t, f, "unregistered", status, args, false)
	sentTool(t, f, "owner", `{"room":"review","limit":10}`, false)
	if before != f.digest(t) {
		t.Fatal("receipt lookup wrote a file, changed a lease or replayed work")
	}
	const second = `{"room":"review","to":"review","marker":"PROGRESS","needs":"none","subject":"Update","body":"Private note.","submission_id":"post-2","mention_addresses":[]}`
	submissionTool(t, f, "guest", "send", second, true)
	submissionTool(t, f, "guest", status, second, true)
	f.run(t, "guest", "", true, "room", "leave", "review")
	submissionTool(t, f, "guest", status, second, false)
	f.run(t, "owner", "", true, "room", "archive", "review")
	submissionTool(t, f, "owner", status, args, false)
}

type sentPost struct {
	envelope.Envelope
	Cursor   string `json:"cursor"`
	Adapter  string `json:"adapter"`
	Verified bool   `json:"signature_verified"`
	Held     *bool  `json:"held"`
}

type sentPage struct {
	Room  string     `json:"room"`
	Posts []sentPost `json:"posts"`
}

func sentTool(t *testing.T, fixture statusFixture, actor, args string, success bool) sentPage {
	t.Helper()
	frame := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"room_sent","arguments":` + args + `}}` + "\n"
	raw := fixture.run(t, actor, frame, true, "mcp")
	var response statusReply
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		t.Fatal(err)
	}
	if success != (len(response.Error) == 0 && !response.Result.IsError && len(response.Result.Content) == 1) {
		t.Fatalf("room_sent success=%v, expected %v, RPC=%s", !success, success, response.Error)
	}
	var page sentPage
	if success {
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		if page.Room != "review" || page.Posts == nil {
			t.Fatal("incorrect sent page contract")
		}
	}
	return page
}

func TestRoomSentAfterRestartUsesOnlyOwnSignedBroadcasts(t *testing.T) {
	broker, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	defer broker.Shutdown()
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("broker unavailable")
	}
	client := natsutil.ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: "sent", Provision: true}
	js, err := natsutil.OpenJetStream(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	directory, err := identity.OpenNatsDirectory(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	ready := make(chan struct{})
	auth, err := authority.New(js, authority.Options{Client: client, Directory: directory, Provision: true, OnReady: func() { close(ready) }})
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
		t.Fatal("authority unavailable")
	}
	conn := fmt.Sprintf(`{"type":"nats","servers":[%q],"namespace":"sent","provision":true}`, broker.ClientURL())
	config := fmt.Sprintf(`{"routes":["nats"],"identity":{"collision_policy":"name"},"adapters":{"nats":%[1]s},"directory":%[1]s,"mailbox":%[1]s}`, conn)
	host, guest := newStatusFixture(t, config), newStatusFixture(t, config)
	host.run(t, "owner", "", true, "room", "create", "review", "--private")
	host.run(t, "owner", "", true, "room", "invite", "review", "guest")
	guest.run(t, "guest", "", true, "room", "join", "review")
	const args = `{"room":"review","to":"review","marker":"PROGRESS","needs":"none","subject":"Update","body":"Private note."}`
	first := submissionTool(t, host, "owner", "send", args, true)
	submissionTool(t, guest, "guest", "send", args, true)
	submissionTool(t, host, "owner", "send", strings.Replace(args, `"to":"review"`, `"to":"guest"`, 1), true)
	submissionTool(t, host, "owner", "send", strings.Replace(args, `"marker"`, `"reply_to":"`+first.Envelope.ID+`","marker"`, 1), true)
	last := submissionTool(t, host, "owner", "send", args, true)
	revision := func(bucket string) uint64 {
		info, err := js.JS.StreamInfo("KV_" + bucket)
		if err != nil {
			t.Fatal(err)
		}
		return info.State.LastSeq
	}
	mailbox := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, "owner").Mailbox
	before, mailRev, dirRev := host.digest(t), revision(mailbox), revision(natsutil.DefaultIdentityBucket)
	const read = `{"room":"review","limit":100}`
	page := sentTool(t, host, "owner", read, true)
	if len(page.Posts) != 2 || page.Posts[0].ID != first.Envelope.ID || page.Posts[1].ID != last.Envelope.ID {
		t.Fatal("expected only the two original broadcasts in order")
	}
	for _, post := range page.Posts {
		seq, ok := natsutil.ParseCursor(post.Cursor)
		if !ok || seq == 0 || natsutil.CursorFor(seq) != post.Cursor || post.Adapter != "nats" || post.Held == nil || *post.Held || !post.Verified || post.From != "owner" || post.To != "review" || !post.IsBroadcast() || post.ReplyTo != nil || post.Body != first.Envelope.Body {
			t.Fatal("invalid sent post")
		}
	}
	if got := sentTool(t, host, "owner", `{"room":"review","limit":1}`, true); len(got.Posts) != 1 || got.Posts[0].ID != last.Envelope.ID {
		t.Fatal("limit did not bound the newest page")
	}
	if got := sentTool(t, guest, "guest", `{"room":"review","limit":1}`, true); len(got.Posts) != 0 {
		t.Fatal("returned another mailbox or searched older pages")
	}
	for _, invalid := range []string{`{"room":"review","limit":0}`, `{"room":"review","limit":101}`, `{"room":"review"}`, `{"room":"review","limit":1,"from":"guest"}`, `{"room":"other","limit":5}`} {
		sentTool(t, host, "owner", invalid, false)
	}
	if before != host.digest(t) || mailRev != revision(mailbox) || dirRev != revision(natsutil.DefaultIdentityBucket) {
		t.Fatal("room_sent modified the session or mailbox")
	}
	guest.run(t, "guest", "", true, "room", "leave", "review")
	sentTool(t, guest, "guest", read, false)
	host.run(t, "owner", "", true, "room", "archive", "review")
	sentTool(t, host, "owner", read, false)
}
