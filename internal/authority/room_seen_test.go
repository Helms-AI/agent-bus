package authority

import (
	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/reactions"
	"testing"
)

func TestPassiveReceiptTargetsRequireDeliveryAndCurrentMembership(t *testing.T) {
	room := "team"
	rows := []storedRow{
		{envelope: &envelope.Envelope{ID: "public", Room: &room, To: "room:team"}},
		{envelope: &envelope.Envelope{ID: "direct", Room: &room, To: "reader"}},
	}
	a := Authority{
		inboxes:  map[string][]storedRow{"reader": rows, "former": rows, "viewer": rows},
		outboxes: map[string][]storedRow{"sender": rows},
		rooms: map[string]*roomEntry{room: {members: map[string]adapters.RoomMember{
			"reader": {Status: "member"}, "sender": {Status: "member"}, "other": {Status: "member"},
			"former": {Status: "left"}, "viewer": {Status: "invited"},
		}}},
	}
	for actor, want := range map[string]int{"reader": 1, "sender": 1, "other": 0, "former": 0, "viewer": 0, "unknown": 0} {
		targets := a.reactionTargets(actor, reactions.RoomRequest{Action: "list"})
		if len(targets) != want || targets["direct"] != nil {
			t.Errorf("wrong targets for %s: %v", actor, targets)
		}
	}
}
