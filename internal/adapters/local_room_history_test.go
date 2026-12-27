package adapters

import (
	"fmt"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestLocalRoomHistoryMatchesAuthorityPaging(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sender, err := NewLocalAdapter(LocalOptions{Agent: "sender", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	joiner, err := NewLocalAdapter(LocalOptions{Agent: "joiner", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := NewLocalAdapter(LocalOptions{Agent: "outsider", Root: root})
	if err != nil {
		t.Fatal(err)
	}

	room := "public-log"
	if _, err := sender.CreateRoom(ctx, CreateRoomInput{Name: room, Private: false}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 7; i++ {
		r := room
		env, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: "sender", To: room, Room: &r, Thread: "t1", Marker: "PROGRESS", Subject: "Update", Body: fmt.Sprintf("Local msg %d.", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sender.Send(ctx, env, SendOptions{Recipients: []string{"sender"}}); err != nil {
			t.Fatal(err)
		}
	}

	// Join with replay_last=3 on public room -> gets last 3 messages chronologically.
	hc, ok := any(joiner).(RoomHistoryCapable)
	if !ok {
		t.Fatal("LocalAdapter does not implement RoomHistoryCapable")
	}
	jres, err := hc.JoinWithOptions(ctx, room, JoinRoomOptions{ReplayLast: 3})
	if err != nil {
		t.Fatalf("JoinWithOptions: %v", err)
	}
	if len(jres.Replayed) != 3 || jres.Replayed[0].Envelope.Body != "Local msg 5." || jres.Replayed[2].Envelope.Body != "Local msg 7." {
		t.Fatalf("replayed = %+v; want 5..7", jres.Replayed)
	}

	// Backward paging
	p1, err := hc.RoomHistory(ctx, RoomHistoryQuery{Room: room, Limit: 3})
	if err != nil {
		t.Fatalf("RoomHistory p1: %v", err)
	}
	if len(p1.Rows) != 3 || !p1.HasMore || p1.Rows[0].Envelope.Body != "Local msg 5." {
		t.Fatalf("p1 = %+v", p1)
	}
	p2, err := hc.RoomHistory(ctx, RoomHistoryQuery{Room: room, BeforeSeq: p1.NextBefore, Limit: 3})
	if err != nil {
		t.Fatalf("RoomHistory p2: %v", err)
	}
	if len(p2.Rows) != 3 || !p2.HasMore || p2.Rows[0].Envelope.Body != "Local msg 2." {
		t.Fatalf("p2 = %+v", p2)
	}

	// Forward paging
	fwd, err := hc.RoomHistory(ctx, RoomHistoryQuery{Room: room, AfterSeq: p2.Rows[0].Seq, Limit: 2})
	if err != nil {
		t.Fatalf("RoomHistory fwd: %v", err)
	}
	if len(fwd.Rows) != 2 || !fwd.HasMore || fwd.Rows[0].Envelope.Body != "Local msg 3." || fwd.Rows[1].Envelope.Body != "Local msg 4." {
		t.Fatalf("fwd = %+v", fwd)
	}

	// Non-member outsider gets not_member on public room
	outHC := any(outsider).(RoomHistoryCapable)
	if _, err := outHC.RoomHistory(ctx, RoomHistoryQuery{Room: room, Limit: 5}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("outsider RoomHistory err = %v; want not_member", err)
	}
}

func TestLocalRoomHistoryEnforcesPrivateRoomMembershipAndReplayPolicy(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	owner, err := NewLocalAdapter(LocalOptions{Agent: "owner", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	invitee, err := NewLocalAdapter(LocalOptions{Agent: "invitee", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := NewLocalAdapter(LocalOptions{Agent: "outsider", Root: root})
	if err != nil {
		t.Fatal(err)
	}

	room := "priv-local"
	if _, err := owner.CreateRoom(ctx, CreateRoomInput{Name: room, Private: true}); err != nil {
		t.Fatal(err)
	}
	r := room
	env, _ := envelope.CreateEnvelope(envelope.CreateInput{
		From: "owner", To: room, Room: &r, Thread: "t", Marker: "PROGRESS", Subject: "Secret", Body: "Private content.",
	})
	if _, err := owner.Send(ctx, env, SendOptions{Recipients: []string{"owner"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Invite(ctx, room, []string{"invitee"}); err != nil {
		t.Fatal(err)
	}

	outHC, ok := any(outsider).(RoomHistoryCapable)
	if !ok {
		t.Fatal("LocalAdapter does not implement RoomHistoryCapable")
	}
	if _, err := outHC.RoomHistory(ctx, RoomHistoryQuery{Room: room, Limit: 5}); !buserr.HasCode(err, "no_room") {
		t.Fatalf("outsider private RoomHistory err = %v; want no_room", err)
	}

	invHC := any(invitee).(RoomHistoryCapable)
	if _, err := invHC.JoinWithOptions(ctx, room, JoinRoomOptions{ReplayLast: 5}); !buserr.HasCode(err, "not_allowed") {
		t.Fatalf("private join replay_last=5 err = %v; want not_allowed", err)
	}

	// Owner enables replay_on_join=2 via UpdateRoom
	cap2 := 2
	if _, err := owner.UpdateRoom(ctx, UpdateRoomInput{Name: room, ReplayOnJoin: &cap2}); err != nil {
		t.Fatalf("UpdateRoom: %v", err)
	}
	res, err := invHC.JoinWithOptions(ctx, room, JoinRoomOptions{ReplayLast: 5})
	if err != nil {
		t.Fatalf("JoinWithOptions after opt-in: %v", err)
	}
	if len(res.Replayed) != 1 || res.Replayed[0].Envelope.Body != "Private content." {
		t.Fatalf("replayed = %+v; want 1 private msg", res.Replayed)
	}
}
