package adapters

import (
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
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
