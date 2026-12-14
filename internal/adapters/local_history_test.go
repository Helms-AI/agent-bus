package adapters

import (
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestLocalHistoryResumesFilteredRoomMessagesWithoutReplay(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sender, err := NewLocalAdapter(LocalOptions{Agent: "sender", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := NewLocalAdapter(LocalOptions{Agent: "receiver", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	room := "review"
	if _, err := sender.CreateRoom(ctx, CreateRoomInput{Name: room}); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Join(ctx, room); err != nil {
		t.Fatal(err)
	}

	send := func(where *string, thread, subject string) *envelope.Envelope {
		t.Helper()
		to := "receiver"
		if where != nil {
			to = *where
		}
		msg, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: "sender", To: to, Room: where, Thread: thread, Marker: "PROGRESS", Subject: subject, Body: subject,
		})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := sender.Send(ctx, msg, SendOptions{Recipients: []string{"receiver"}})
		if err != nil || receipt.Duplicate || receipt.ID != msg.ID {
			t.Fatalf("send %s: %+v (%v)", subject, receipt, err)
		}
		return msg
	}
	first := send(&room, "release", "First check")
	direct := send(nil, "release", "Private check")
	unrelated := send(&room, "other-thread", "Other check")
	last := send(&room, "release", "Last check")
	before, err := sender.History(ctx, HistoryFilter{Box: "outbox"})
	if err != nil || len(before) != 4 || before[1].Envelope.ID != direct.ID || before[2].Envelope.ID != unrelated.ID {
		t.Fatalf("sender history omitted an outbox message: %+v (%v)", before, err)
	}

	filter := HistoryFilter{Room: &room, Thread: "release", Since: "invalid-cursor", Limit: 1}
	page, err := receiver.History(ctx, filter)
	if err != nil || len(page) != 1 || page[0].Envelope.ID != first.ID || page[0].Cursor == "" {
		t.Fatalf("first filtered page: %+v (%v)", page, err)
	}
	filter.Since = page[0].Cursor
	next, err := receiver.History(ctx, filter)
	if err != nil || len(next) != 1 || next[0].Envelope.ID != last.ID || next[0].Cursor == filter.Since ||
		next[0].Envelope.Refs == nil || next[0].Envelope.Via == nil {
		t.Fatalf("resuming the filtered history skipped the next room post: %+v (%v)", next, err)
	}

	filter.Since = next[0].Cursor
	updates := make(chan InboundMessage, 4)
	stop, err := receiver.Subscribe(ctx, filter, func(msg InboundMessage) { updates <- msg })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	want := send(&room, "release", "After subscription")
	select {
	case got := <-updates:
		if got.Envelope.ID != want.ID || got.Cursor == filter.Since {
			t.Fatalf("subscription replayed an old or unrelated post: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscription did not publish the new room post")
	}
	replayed, err := sender.Send(ctx, want, SendOptions{Recipients: []string{"receiver"}})
	if err != nil || !replayed.Duplicate {
		t.Fatalf("repeat send should be recognized as a duplicate: %+v (%v)", replayed, err)
	}
	final := send(&room, "release", "Next distinct post")
	select {
	case got := <-updates:
		if got.Envelope.ID != final.ID {
			t.Fatalf("subscription replayed a delivered post: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscription did not advance to the next post")
	}
	stop()
	stop()
}

func TestLocalDeliveryRestrictsPrivateRoomRecipientsAndSystemInvites(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	open := func(agent string) *LocalAdapter {
		t.Helper()
		adapter, err := NewLocalAdapter(LocalOptions{Agent: agent, Root: root, MaxSize: 16})
		if err != nil {
			t.Fatal(err)
		}
		return adapter
	}
	owner, invitee, outsider := open("owner"), open("invitee"), open("outsider")
	room := "private-release"
	if _, err := owner.CreateRoom(ctx, CreateRoomInput{Name: room, Private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Invite(ctx, room, []string{"invitee"}); err != nil {
		t.Fatal(err)
	}
	create := func(from, to, marker, body string, namedRoom *string) *envelope.Envelope {
		t.Helper()
		msg, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: from, To: to, Room: namedRoom, Marker: marker, Subject: "Reader invitation", Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}
	expectFailure := func(adapter *LocalAdapter, msg *envelope.Envelope, opts SendOptions, code string) {
		t.Helper()
		if receipt, err := adapter.Send(ctx, msg, opts); receipt != nil || !buserr.HasCode(err, code) {
			t.Fatalf("expected %s delivery refusal: %+v (%v)", code, receipt, err)
		}
	}

	expectFailure(owner, create("owner", "invitee", "PROGRESS", "ééééééééé", nil), SendOptions{}, "too_large")
	expectFailure(owner, create("owner", "invitee", "PROGRESS", "Post", &room), SendOptions{}, "not_member")
	expectFailure(owner, create("owner", "invitee", "PROGRESS", "Post", &room), SendOptions{System: true}, "not_member")
	expectFailure(outsider, create("outsider", "owner", "PROGRESS", "Post", &room), SendOptions{}, "not_member")
	expectFailure(owner, create("owner", "outsider", "INVITE", "Join", &room), SendOptions{System: true}, "not_member")

	invite := create("owner", "invitee", "INVITE", "Join", &room)
	if receipt, err := owner.Send(ctx, invite, SendOptions{System: true}); err != nil || receipt.ID != invite.ID {
		t.Fatalf("system invite to pending member was not delivered: %+v (%v)", receipt, err)
	}
	if _, err := invitee.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	expectFailure(owner, create("owner", "invitee", "PROGRESS", "Post", &room), SendOptions{Recipients: []string{"owner"}}, "not_member")
	if _, err := owner.ArchiveRoom(ctx, room); err != nil {
		t.Fatal(err)
	}
	expectFailure(owner, create("owner", "invitee", "PROGRESS", "Post", &room), SendOptions{}, "room_archived")

	history, err := invitee.History(ctx, HistoryFilter{Room: &room})
	if err != nil || len(history) != 1 || history[0].Envelope.ID != invite.ID {
		t.Fatalf("invitee received more than the authorized invitation: %+v (%v)", history, err)
	}
	history, err = outsider.History(ctx, HistoryFilter{})
	if err != nil || len(history) != 0 {
		t.Fatalf("outsider unexpectedly received room traffic: %+v (%v)", history, err)
	}
}
