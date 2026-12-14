package authority

import (
	"slices"
	"testing"

	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

func TestProtoRoomTranslationKeepsAbsentAndClearedFieldsDistinct(t *testing.T) {
	const room = "review"
	ref := &agentbusv2.ProtocolRef{Id: "protocol", Sequence: 7, Revision: "revision", Digest: "fixture"}
	for _, request := range []*agentbusv2.AuthorityRPCRequest{
		nil,
		{Payload: &agentbusv2.AuthorityRPCRequest_History{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_Send{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_CreateRoom{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_UpdateRoom{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_Invite{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_JoinRoom{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_LeaveRoom{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_ArchiveRoom{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_Members{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_Lookup{}},
		{Payload: &agentbusv2.AuthorityRPCRequest_ListRooms{ListRooms: &agentbusv2.ListRoomsRequest{}}},
	} {
		if got := canonicalInputFromProtoRequest(request); len(got) != 0 {
			t.Errorf("omitted payload fabricated legacy fields: %+v for %v", got, request)
		}
	}

	subject, purpose := "Updated review", "room purpose"
	updates := []struct {
		payload *agentbusv2.UpdateRoomRequest
		want    string
	}{
		{&agentbusv2.UpdateRoomRequest{Name: room}, "absent"},
		{&agentbusv2.UpdateRoomRequest{Name: room, ClearSubject: true, ReplaceRefs: true}, "cleared"},
		{&agentbusv2.UpdateRoomRequest{Name: room, Subject: &subject, Purpose: &purpose,
			Refs: []string{"https://example.test/review"}, Protocol: ref}, "set"},
	}
	for _, tc := range updates {
		input := canonicalInputFromProtoRequest(&agentbusv2.AuthorityRPCRequest{
			Payload: &agentbusv2.AuthorityRPCRequest_UpdateRoom{UpdateRoom: tc.payload},
		})
		if input["name"] != room {
			t.Fatalf("update lost room name: %+v", input)
		}
		mappedSubject, subjectPresent := input["subject"]
		mappedRefs, refsPresent := input["refs"]
		switch tc.want {
		case "absent":
			if subjectPresent || refsPresent || len(input) != 1 {
				t.Errorf("no-op patch activated optional fields: %+v", input)
			}
		case "cleared":
			refs, typed := mappedRefs.([]string)
			if !subjectPresent || mappedSubject != nil || !refsPresent || !typed || refs == nil || len(refs) != 0 {
				t.Errorf("explicit clear became an omitted field: %+v", input)
			}
		case "set":
			refs, typed := mappedRefs.([]string)
			if !subjectPresent || mappedSubject != subject || input["purpose"] != purpose ||
				!typed || !slices.Equal(refs, tc.payload.Refs) || input["protocol"] == nil {
				t.Fatalf("nonempty patch did not translate: %+v", input)
			}
			refs[0] = "modified"
			if tc.payload.Refs[0] == "modified" {
				t.Fatal("legacy refs alias mutable protobuf request")
			}
		}
	}

	action := &agentbusv2.RoomActionRequest{Room: room, Protocol: ref}
	for _, request := range []*agentbusv2.AuthorityRPCRequest{
		{Payload: &agentbusv2.AuthorityRPCRequest_JoinRoom{JoinRoom: action}},
		{Payload: &agentbusv2.AuthorityRPCRequest_LeaveRoom{LeaveRoom: action}},
		{Payload: &agentbusv2.AuthorityRPCRequest_ArchiveRoom{ArchiveRoom: action}},
	} {
		input := canonicalInputFromProtoRequest(request)
		if input["name"] != room || input["protocol"] == nil {
			t.Errorf("legacy dispatch lost scoped action fields: %+v", input)
		}
	}
}

func TestProtoHistoryAndDistinctRecipientPresence(t *testing.T) {
	room := "review"
	history := canonicalInputFromProtoRequest(&agentbusv2.AuthorityRPCRequest{
		Payload: &agentbusv2.AuthorityRPCRequest_History{
			History: &agentbusv2.HistoryRequest{Room: &room, Since: "9", Limit: 5, Address: "reader", Box: "outbox", Thread: "thread"},
		},
	})
	if history["room"] != room || history["since"] != "9" || history["limit"] != uint32(5) ||
		history["address"] != "reader" || history["box"] != "outbox" || history["thread"] != "thread" {
		t.Fatalf("history selection did not survive translation: %+v", history)
	}
	for _, payload := range []*agentbusv2.SendRequest{
		{},
		{HasRecipients: true},
		{Recipients: []string{"reader"}, System: true},
	} {
		got := canonicalInputFromProtoRequest(&agentbusv2.AuthorityRPCRequest{
			Payload: &agentbusv2.AuthorityRPCRequest_Send{Send: payload},
		})
		raw, exists := got["recipients"]
		if exists != (payload.HasRecipients || len(payload.Recipients) > 0) {
			t.Fatalf("recipient presence changed: %+v → %+v", payload, got)
		}
		if exists {
			recs, typed := raw.([]string)
			if !typed || recs == nil || !slices.Equal(recs, payload.Recipients) {
				t.Fatalf("recipient list changed: %+v → %+v", payload, got)
			}
		}
		_, system := got["system"]
		if system != payload.System {
			t.Fatalf("internal delivery flag presence changed: %+v → %+v", payload, got)
		}
	}
}
