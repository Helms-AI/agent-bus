package authority

import (
	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/reactions"
	"testing"
)

func TestReactionScopeRequiresDeliveryAndCurrentMembership(t *testing.T) {
	name := "shared"
	entry := &roomEntry{room: adapters.Room{Name: name}, members: map[string]adapters.RoomMember{"peer": {Status: "member"}, "late": {Status: "member"}}}
	rows := []storedRow{
		{envelope: &envelope.Envelope{ID: "public", Room: &name, To: name}},
		{envelope: &envelope.Envelope{ID: "context", Room: &name, To: "peer"}},
		{envelope: &envelope.Envelope{ID: "private", To: "peer"}},
	}
	a := &Authority{rooms: map[string]*roomEntry{name: entry}, inboxes: map[string][]storedRow{"peer": rows, "removed": rows}}
	for _, who := range []string{"late", "removed", "other"} {
		if len(a.reactionTargets(who, reactions.RoomRequest{Action: "list"})) != 0 {
			t.Fatalf("leak to %s", who)
		}
	}
	targets := a.reactionTargets("peer", reactions.RoomRequest{Action: "list"})
	if len(targets) != 1 || targets["public"] == nil {
		t.Fatal("direct or missing room reaction")
	}
	entry.room.State = "archived"
	if len(a.reactionTargets("peer", reactions.RoomRequest{Action: "add", ID: "public"})) != 0 {
		t.Fatal("archived write")
	}
	for _, session := range []*identity.SessionData{nil, {Address: "other"}, {Address: "peer", Presence: identity.PresenceViewing}} {
		if _, err := a.roomReactions(t.Context(), "peer", session, []byte(`{"action":"list"}`)); err == nil {
			t.Fatal("unbound or viewing session")
		}
	}
}
