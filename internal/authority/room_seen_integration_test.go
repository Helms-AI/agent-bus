package authority

import (
	"encoding/json"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/reactions"
)

func TestRoomSeenProjectsOnlyScopedReadReceipts(t *testing.T) {
	url, stop := startTestJetStreamServer(t)
	t.Cleanup(stop)
	ctx := t.Context()
	paths, err := natsutil.Subjects("seen-test")
	if err != nil {
		t.Fatal(err)
	}
	js, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{url}, Namespace: paths.Namespace}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	if _, err := js.ProvisionReactionBucket(paths.Namespace); err != nil {
		t.Fatal(err)
	}
	store, err := reactions.NewNatsReactionStoreWithClient(js, paths.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	room := "review"
	create := func(to string) *envelope.Envelope {
		t.Helper()
		message, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: "writer", To: to, Room: &room, Marker: "PROGRESS", Subject: "Review status",
		})
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	post, direct, misplaced := create(room), create("reader"), create(room)
	a := &Authority{
		js: js, paths: paths,
		inboxes: map[string][]storedRow{"reader": {{envelope: post}, {envelope: direct}, {envelope: misplaced}}},
		rooms:   map[string]*roomEntry{room: {members: map[string]adapters.RoomMember{"reader": {Status: "member"}}}},
	}
	session := &identity.SessionData{
		Address: "reader", Mailbox: "reader", ActorKind: identity.ActorKindOperator,
		Operator: &identity.OperatorInfo{Handle: "reader", Name: "Fixture Reader", Source: "explicit"},
	}
	roomRequest := func(req reactions.RoomRequest) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, tc := range []struct {
		request reactions.RoomRequest
		code    string
	}{
		{reactions.RoomRequest{Action: "add", ID: direct.ID, Emoji: "eyes"}, "not_member"},
		{reactions.RoomRequest{Action: "list", Limit: 501}, "usage"},
		{reactions.RoomRequest{Action: "unknown", ID: post.ID}, "usage"},
	} {
		if _, err := a.roomReactions(ctx, "reader", session, roomRequest(tc.request)); !buserr.HasCode(err, tc.code) {
			t.Errorf("%s error = %v, want %s", tc.request.Action, err, tc.code)
		}
	}
	if _, err := a.roomReactions(ctx, "reader", nil, roomRequest(reactions.RoomRequest{Action: "list"})); !buserr.HasCode(err, "identity") {
		t.Fatalf("anonymous room reaction error = %v", err)
	}
	for _, emoji := range []string{"eyes", "thumbsup"} {
		result, err := a.roomReactions(ctx, "reader", session, roomRequest(reactions.RoomRequest{Action: "add", ID: post.ID, Emoji: emoji}))
		if err != nil || result.Mutation == nil || !result.Mutation.Changed {
			t.Fatalf("add %q failed: %+v (%v)", emoji, result, err)
		}
	}
	for _, tc := range []struct {
		target *envelope.Envelope
		room   string
	}{
		{direct, room}, {misplaced, "different-room"},
	} {
		if _, err := store.Add(ctx, reactions.MutateInput{
			TargetID: tc.target.ID, Room: tc.room, Emoji: "eyes", Actor: "reader", ActorKind: identity.ActorKindOperator,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seen, err := a.roomSeen(ctx, "reader")
	if err != nil || len(seen.Rows) != 1 || seen.Rows[0].TargetID != post.ID || seen.Rows[0].Total != 1 {
		t.Fatalf("read receipts crossed a target or room boundary: %+v (%v)", seen, err)
	}
	groups := seen.Rows[0].Groups
	if len(groups) != 1 || groups[0].Emoji != "eyes" || len(groups[0].Actors) != 1 ||
		groups[0].Actors[0].Address != "reader" || groups[0].Actors[0].Operator != nil {
		t.Fatalf("room_seen exposed unrelated reaction or operator details: %+v", groups)
	}
	result, err := a.roomReactions(ctx, "reader", session, roomRequest(reactions.RoomRequest{Action: "get", ID: post.ID}))
	if err != nil || len(result.Rows) != 1 || result.Rows[0].Total != 2 {
		t.Fatalf("room_seen mutated the underlying reaction record: %+v (%v)", result, err)
	}
	if unseen, err := a.roomSeen(ctx, "unrelated"); err != nil || len(unseen.Rows) != 0 {
		t.Fatalf("unrelated agent got receipts: %+v (%v)", unseen, err)
	}
	removed, err := a.roomReactions(ctx, "reader", session, roomRequest(reactions.RoomRequest{Action: "remove", ID: post.ID, Emoji: "eyes"}))
	if err != nil || removed.Mutation == nil || !removed.Mutation.Changed {
		t.Fatalf("remove failed: %+v (%v)", removed, err)
	}
	if seen, err := a.roomSeen(ctx, "reader"); err != nil || len(seen.Rows) != 0 {
		t.Fatalf("removed receipt remains visible: %+v (%v)", seen, err)
	}
}
