package bus

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/router"
)

const attentionRoom = "review"

type memberOptions struct {
	principal, title, session, handle string
	human, viewer                     bool
}

type attentionRoomFixture struct {
	t            *testing.T
	root, config string
	now          time.Time
	owner        *Context
}

func newAttentionRoom(t *testing.T) *attentionRoomFixture {
	t.Helper()
	root := t.TempDir()
	f := &attentionRoomFixture{t: t, root: root, config: filepath.Join(root, "bus.json"), now: time.Now().UTC()}
	writeLocalBusConfig(t, f.config, root, "lead")
	f.owner = f.join(memberOptions{principal: "lead", handle: "casey"})
	return f
}

func (f *attentionRoomFixture) join(in memberOptions) *Context {
	t := f.t
	t.Helper()
	if in.session == "" {
		in.session = in.principal
	}
	opts := OpenOptions{
		CWD: f.root, Env: map[string]string{"HOME": f.root, "AGENT_BUS_ROOT": f.root, "AGENT_BUS_CONFIG": f.config, "AGENT_BUS_AGENT": in.principal},
		Session: in.session, Host: "cli", Title: in.title, Now: func() time.Time { return f.now }, NeedProtocol: true,
	}
	if in.handle != "" {
		opts.Operator = &identity.OperatorInfo{Handle: in.handle, Name: "Test person"}
	}
	if in.human {
		opts.ActorKind = identity.ActorKindOperator
	}
	if in.viewer {
		opts.Presence = identity.PresenceViewing
		opts.ViewingRoom = attentionRoom
	}
	bc, err := Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bc.Close() })
	if f.owner == nil {
		private := false
		_, err = bc.Router.Rooms.Create(t.Context(), adapters.CreateRoomInput{Name: attentionRoom}, &private)
	} else {
		_, err = bc.Router.Rooms.Join(t.Context(), attentionRoom)
	}
	if err != nil {
		t.Fatal(err)
	}
	return bc
}

func TestMentionDirectoryAndImmutableRetry(t *testing.T) {
	ctx := t.Context()
	f := newAttentionRoom(t)
	human := f.join(memberOptions{human: true, handle: "casey", session: "person"})
	reader := f.join(memberOptions{principal: "reader", title: "protocol-cli", handle: "casey"})
	f.join(memberOptions{principal: "assistant", handle: "casey"})
	viewer := f.join(memberOptions{human: true, handle: "observing", session: "watcher", viewer: true})
	f.now = f.now.Add(2 * time.Hour)
	// Expired leases must remain addressable. Neither the attributed agent
	// nor a read-only viewer should be resolved as the human.
	post := SendOptions{To: attentionRoom, Room: attentionRoom, Marker: "QUESTION", Subject: "Check",
		Body: "@protocol-cli verify the checkpoints and reply here. @casey FYI.", Mentions: []string{"@operator", "casey"},
		Responders: []string{"reader"}, SubmissionID: "one"}
	result, err := f.owner.SendTyped(ctx, post)
	if err != nil {
		t.Fatal(err)
	}
	q := result.Envelope
	a := envelope.AttentionFor(q)
	want := []string{reader.Endpoint, human.Endpoint}
	slices.Sort(want)
	if !slices.Equal(a.Mentions, want) || !slices.Equal(a.Responders, []string{reader.Endpoint}) || q.Needs != "answer" || q.Body != post.Body || !reader.Identity.VerifyEnvelope(q) {
		t.Fatalf("unexpected targets %+v", a)
	}
	altered := *q
	altered.Refs = []string{envelope.Attention{Mentions: want, Responders: []string{human.Endpoint}}.Reference()}
	if reader.Identity.VerifyEnvelope(&altered) {
		t.Fatal("tampered responders still verify")
	}

	other := f.join(memberOptions{principal: "other", title: "protocol-cli"})
	f.join(memberOptions{human: true, handle: "casey", session: "second-human"})
	fresh := post
	fresh.SubmissionID = ""
	if _, err := f.owner.SendTyped(ctx, fresh); !buserr.HasCode(err, "ambiguous_address") {
		t.Fatalf("collision: %v", err)
	}
	retry, err := f.owner.SendTyped(ctx, post)
	if err != nil || retry.Envelope.ID != q.ID || !slices.Equal(retry.Envelope.Refs, q.Refs) || !retry.Receipts[0].Duplicate {
		t.Fatalf("replay changed: %v", err)
	}
	batch, err := other.Router.Receive(ctx, router.ReceiveFilter{DryRun: true})
	if err != nil || len(batch.Messages) != 0 {
		t.Fatal("replayed old post to new member")
	}
	post.Responders = []string{other.Endpoint}
	if _, err := f.owner.SendTyped(ctx, post); !buserr.HasCode(err, "submission_conflict") {
		t.Fatalf("responder changed on retry: %v", err)
	}
	for _, name := range []string{"@operator", "@casey", "@everyone", "@channel", "@unknown", "@observing", "@" + viewer.Endpoint, "@" + f.owner.Endpoint} {
		opts := SendOptions{To: attentionRoom, Room: attentionRoom, Marker: "PROGRESS", Subject: "Note", Body: name + " Please check."}
		if _, err := f.owner.SendTyped(ctx, opts); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestDirectedAnswerAndTimeoutReconciliation(t *testing.T) {
	ctx := t.Context()
	f := newAttentionRoom(t)
	first := f.join(memberOptions{principal: "reader", session: "first"})
	sibling := f.join(memberOptions{principal: "reader", session: "sibling"})
	second := f.join(memberOptions{principal: "editor"})
	ttl := float64(5)
	res, err := f.owner.SendTyped(ctx, SendOptions{To: attentionRoom, Room: attentionRoom, Marker: "QUESTION",
		Subject: "Request", Body: "Please confirm.", Responders: []string{first.Endpoint, second.Endpoint}, TTLSeconds: &ttl})
	if err != nil {
		t.Fatal(err)
	}
	q := res.Envelope
	f.now = f.now.Add(6 * time.Second)
	check := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		rows, failures, err := f.owner.Router.Outstanding(ctx)
		timeouts, tErr := f.owner.Router.Timeouts(ctx, false)
		if err != nil || tErr != nil || len(failures) != 0 {
			t.Fatal(err, tErr, failures)
		}
		if len(want) == 0 {
			if len(rows) != 0 || len(timeouts.Timeouts) != 0 {
				t.Fatal("answered request still pending")
			}
			return
		}
		if len(rows) != 1 || !slices.Equal(rows[0].Awaiting, want) || len(timeouts.Timeouts) != 1 || !slices.Equal(timeouts.Timeouts[0].Awaiting, want) {
			t.Fatalf("wanted %v, got %+v %+v", want, rows, timeouts)
		}
	}
	for _, test := range []struct {
		sender                 *Context
		marker, thread, id, to string
	}{
		{sibling, "ANSWER", q.Thread, q.ID, attentionRoom},
		{first, "PROGRESS", q.Thread, q.ID, attentionRoom},
		{first, "ANSWER", "other", q.ID, attentionRoom},
		{first, "ANSWER", q.Thread, "unrelated", attentionRoom},
		{first, "ANSWER", q.Thread, q.ID, f.owner.Endpoint},
	} {
		_, err := test.sender.SendTyped(ctx, SendOptions{To: test.to, Room: attentionRoom, Marker: test.marker, Subject: "Response", Body: "Checking.", Thread: test.thread, ReplyTo: test.id})
		if err != nil {
			t.Fatal(err)
		}
		check(first.Endpoint, second.Endpoint)
	}
	_, rows, err := f.owner.Inbox(ctx, InboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row["closed"] == true {
			t.Fatal("unrelated reply was closed")
		}
	}
	forged, err := envelope.CreateEnvelope(envelope.CreateInput{From: first.Endpoint, To: attentionRoom, Room: q.Room, Marker: "ANSWER", Thread: q.Thread, ReplyTo: &q.ID, Subject: "Response", Body: "Confirmed."})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := sibling.Identity.SignEnvelope(forged)
	if err != nil || f.owner.Identity.VerifyEnvelope(signed) {
		t.Fatalf("accepted mismatched signer: %v", err)
	}
	msg := router.SentMessage{Envelope: q}
	if msg.MatchesReply(router.InboxItem{Envelope: forged}) {
		t.Fatal("unsigned answer fulfilled a targeted request")
	}
	if _, err := first.Reply(ctx, ReplyOptions{ID: q.ID, Body: "Confirmed."}); err != nil {
		t.Fatal(err)
	}
	check(second.Endpoint)
	for i := 0; i < 2; i++ {
		result, err := f.owner.Router.Timeouts(ctx, true)
		if err != nil || len(result.Timeouts) != 1 || result.Timeouts[0].SentNow != (i == 0) {
			t.Fatalf("timeout %d: %+v %v", i, result, err)
		}
	}
	if _, err := second.Reply(ctx, ReplyOptions{ID: q.ID, Body: "Confirmed."}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestRoomContextDoesNotBroadenDirectReplies(t *testing.T) {
	ctx := t.Context()
	f := newAttentionRoom(t)
	target := f.join(memberOptions{principal: "reader"})
	other := f.join(memberOptions{principal: "bystander"})
	res, err := f.owner.SendTyped(ctx, SendOptions{To: target.Endpoint, Room: attentionRoom, Marker: "QUESTION", Subject: "Private", Body: "Check privately.", Needs: "answer"})
	if err != nil {
		t.Fatal(err)
	}
	for _, sender := range []*Context{f.owner, target} {
		reply, err := sender.Reply(ctx, ReplyOptions{ID: res.Envelope.ID, Body: "Private response."})
		if err != nil {
			t.Fatal(err)
		}
		e := reply["envelope"].(*envelope.Envelope)
		if e.IsBroadcast() || e.To == sender.Endpoint || e.Room == nil || *e.Room != attentionRoom {
			t.Fatalf("private reply changed audience: %s", e.To)
		}
	}
	rcv, err := other.Router.Receive(ctx, router.ReceiveFilter{IncludeHandled: true})
	if err != nil || len(rcv.Messages) != 0 {
		t.Fatal("bystander saw private thread")
	}
}

func TestPrivateReplyAndReceiptIgnoreSameNamedRoom(t *testing.T) {
	ctx := t.Context()
	f := newAttentionRoom(t)
	peer := f.join(memberOptions{principal: "reader"})
	other := f.join(memberOptions{principal: "witness"})
	private := false
	name := f.owner.Endpoint
	if _, err := peer.Router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: name}, &private); err != nil {
		t.Fatal(err)
	}
	for _, member := range []*Context{other, f.owner} {
		if _, err := member.Router.Rooms.Join(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	question := SendOptions{To: peer.Endpoint, Marker: "QUESTION", Subject: "Check", Body: "Please check privately.", Needs: "answer"}
	q, err := f.owner.SendTyped(ctx, question)
	if err != nil {
		t.Fatal(err)
	}
	if err := QueueAck(ctx, peer.Router, q.Envelope); err != nil {
		t.Fatal(err)
	}
	if sent, failed, err := FlushAcks(ctx, peer.Router); err != nil || len(failed) > 0 || len(sent) != 1 {
		t.Fatalf("private receipt: %v %v %v", sent, failed, err)
	}
	if _, err := peer.Reply(ctx, ReplyOptions{ID: q.Envelope.ID, Body: "Confirmed."}); err != nil {
		t.Fatal(err)
	}
	question.Room = name
	collision, err := f.owner.SendTyped(ctx, question)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Reply(ctx, ReplyOptions{ID: collision.Envelope.ID, Body: "Still private."}); !buserr.HasCode(err, "ambiguous_address") {
		t.Fatalf("unrepresentable audience must fail closed: %v", err)
	}
	inbox, err := other.Router.Receive(ctx, router.ReceiveFilter{IncludeHandled: true})
	if err != nil || len(inbox.Messages) != 0 {
		t.Fatal("private response posted to a same-named room", err)
	}
}

type unavailableRoute struct {
	adapters.Adapter
	adapters.RoomCapable
}

func (a unavailableRoute) Send(context.Context, *envelope.Envelope, adapters.SendOptions) (*adapters.SendReceipt, error) {
	return nil, buserr.New("network", "test route unavailable")
}

func TestRequestAndTimeoutRecoveryAfterOutage(t *testing.T) {
	ctx := t.Context()
	f := newAttentionRoom(t)
	peer := f.join(memberOptions{principal: "reader"})
	r := f.owner.Router
	local := r.Adapters["local"]
	unavailable := unavailableRoute{local, local.(adapters.RoomCapable)}
	r.Adapters["local"] = unavailable
	ttl := float64(3)
	in := SendOptions{To: attentionRoom, Room: attentionRoom, Marker: "QUESTION", Subject: "Check", Body: "Please check.", Responders: []string{peer.Endpoint}, SubmissionID: "check", TTLSeconds: &ttl}
	if res, err := f.owner.SendTyped(ctx, in); err == nil && len(res.Failed) == 0 {
		t.Fatal("expected failure")
	}
	f.now = f.now.Add(time.Minute)
	if pending, _, err := r.Outstanding(ctx); err != nil || len(pending) > 0 {
		t.Fatal("undelivered intent became a request", err)
	}
	r.Adapters["local"] = local
	if err := r.State.SetPaused(ctx, "local", true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RetrySubmission(ctx, in.SubmissionID); !buserr.HasCode(err, "paused") {
		t.Fatalf("paused retry: %v", err)
	}
	if err := r.State.SetPaused(ctx, "local", false); err != nil {
		t.Fatal(err)
	}
	if res, err := r.RetrySubmission(ctx, in.SubmissionID); err != nil || len(res.Receipts) != 1 {
		t.Fatal("retry failed", err)
	}
	r.Adapters["local"] = unavailable
	if result, err := r.Timeouts(ctx, true); err != nil || len(result.Timeouts) != 1 || result.Timeouts[0].Error == "" {
		t.Fatalf("expected timeout delivery failure: %+v %v", result, err)
	}
	f.now = f.now.Add(2 * time.Minute)
	r.Adapters["local"] = local
	if result, err := r.Timeouts(ctx, true); err != nil || len(result.Timeouts) != 1 || !result.Timeouts[0].SentNow {
		t.Fatalf("timeout retry: %+v %v", result, err)
	}
}
