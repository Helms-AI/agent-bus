package authority

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

func TestJournalReplayIgnoresIncompleteEventsWithoutReplacingState(t *testing.T) {
	a, err := New(nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	const name = "review"
	a.rooms[name] = &roomEntry{room: adapters.Room{Name: name, Owner: "writer", State: "open"},
		members: map[string]adapters.RoomMember{"writer": {Address: "writer", Status: "member"}}}
	a.bindings["reader-session"] = "reader"
	a.lastProtoID = "revision"
	for _, ev := range []*agentbusv2.BackboneEvent{
		nil,
		{},
		{Body: &agentbusv2.BackboneEvent_CreateRoom{}},
		{Body: &agentbusv2.BackboneEvent_CreateRoom{CreateRoom: &agentbusv2.CreateRoomEvent{Room: &agentbusv2.Room{}}}},
		{Body: &agentbusv2.BackboneEvent_UpdateRoom{UpdateRoom: &agentbusv2.UpdateRoomEvent{Name: name}}},
		{Body: &agentbusv2.BackboneEvent_UpdateRoom{UpdateRoom: &agentbusv2.UpdateRoomEvent{
			Name: "no-room", Changes: &agentbusv2.RoomUpdateChanges{ClearSubject: true},
		}}},
		{Body: &agentbusv2.BackboneEvent_Members{}},
		{Body: &agentbusv2.BackboneEvent_Members{Members: &agentbusv2.MembersEvent{
			Name: "no-room", Changes: []*agentbusv2.MemberChange{{Address: "reader", Status: "member"}},
		}}},
		{Body: &agentbusv2.BackboneEvent_ArchiveRoom{}},
		{Body: &agentbusv2.BackboneEvent_ArchiveRoom{ArchiveRoom: &agentbusv2.ArchiveRoomEvent{Name: "no-room"}}},
		{Body: &agentbusv2.BackboneEvent_Binding{}},
		{Body: &agentbusv2.BackboneEvent_Binding{Binding: &agentbusv2.BindingEvent{Endpoint: "reader-session"}}},
		{Body: &agentbusv2.BackboneEvent_Binding{Binding: &agentbusv2.BindingEvent{Principal: "reader"}}},
		{Body: &agentbusv2.BackboneEvent_ProtocolBarrier{}},
		{Body: &agentbusv2.BackboneEvent_ProtocolBarrier{ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{}}},
		{Body: &agentbusv2.BackboneEvent_ProtocolBarrier{ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{Ref: &agentbusv2.ProtocolRef{}}}},
		{Body: &agentbusv2.BackboneEvent_Post{}},
		{Body: &agentbusv2.BackboneEvent_Post{Post: &agentbusv2.PostEvent{Envelope: &agentbusv2.Envelope{}}}},
	} {
		a.applyTypedEventLocked(1, ev)
	}
	if len(a.rooms) != 1 || a.rooms[name].room.State != "open" || len(a.rooms[name].members) != 1 ||
		len(a.inboxes) != 0 || len(a.outboxes) != 0 || len(a.seenIDs) != 0 {
		t.Fatalf("incomplete event manufactured persisted state: %+v", a.rooms)
	}
	if len(a.bindings) != 1 || a.bindings["reader-session"] != "reader" || a.lastProtoID != "revision" {
		t.Fatalf("incomplete event rewrote bindings or protocol revision: %+v (%s)", a.bindings, a.lastProtoID)
	}
}
