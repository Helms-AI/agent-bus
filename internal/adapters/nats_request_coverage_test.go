package adapters

import (
	"math"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

type legacyRoomPatchFixture struct {
	Name     string                `json:"name"`
	Purpose  string                `json:"purpose"`
	Subject  *string               `json:"subject"`
	Refs     []string              `json:"refs"`
	Protocol *envelope.ProtocolRef `json:"protocol,omitempty"`
}

func TestNatsRequestBuilderPreservesTypedAndLegacyRoomPatchIntent(t *testing.T) {
	subject := "Review thread"
	links := []string{"https://example.test/review"}
	ref := &envelope.ProtocolRef{ID: "protocol", Revision: "active", Sequence: 4}
	created := CreateRoomInput{Name: "review", Private: true, Subject: &subject, Refs: links}
	// Test both typed call paths. The legacy form goes through JSON below.
	for _, usePointer := range []bool{false, true} {
		request, mapping, err := buildProtoRPCRequest("create", created, ref)
		if usePointer {
			request, mapping, err = buildProtoRPCRequest("create_room", &created, ref)
		}
		if err != nil || request.GetCreateRoom() == nil {
			t.Fatalf("build room creation: %v (%v)", request, err)
		}
		room := request.GetCreateRoom()
		if !room.Private || room.Subject == nil || *room.Subject != subject || !slices.Equal(room.Refs, links) ||
			room.Protocol == nil || room.Protocol.Revision != "active" || mapping["name"] != "review" {
			t.Fatalf("room creation lost scoped values: %+v, %+v", room, mapping)
		}
		room.Refs[0] = "other"
		*room.Subject = "changed"
		if created.Refs[0] != "https://example.test/review" || subject != "Review thread" {
			t.Fatal("protobuf translation aliased mutable caller inputs")
		}
	}
	var noCreate *CreateRoomInput
	request, _, err := buildProtoRPCRequest("create", noCreate, nil)
	if err != nil || request.GetCreateRoom() == nil || request.GetCreateRoom().Name != "" {
		t.Fatalf("nil typed room input was not zero-valued: %v (%v)", request, err)
	}

	draft := UpdateRoomInput{Name: "review"}
	request, canonical, err := buildProtoRPCRequest("update", &draft, ref)
	if err != nil || request.GetUpdateRoom() == nil || request.GetUpdateRoom().ReplaceRefs ||
		request.GetUpdateRoom().ClearSubject || canonical["subject"] != nil {
		t.Fatalf("omitted patch fields became destructive: %v %+v (%v)", request, canonical, err)
	}
	result, projection, err := buildProtoRPCRequest("update_room", legacyRoomPatchFixture{
		Name: "review", Purpose: "Review", Refs: []string{}, Protocol: ref,
	}, nil)
	if err != nil || result.GetUpdateRoom() == nil || !result.GetUpdateRoom().ClearSubject ||
		!result.GetUpdateRoom().ReplaceRefs || result.GetUpdateRoom().Protocol == nil ||
		result.GetUpdateRoom().Protocol.GetSequence() != 4 {
		t.Fatalf("explicit clear or fallback protocol was discarded: %v (%v)", result, err)
	}
	legacySubject, present := projection["subject"]
	canonicalRefs, valid := projection["refs"].([]string)
	if !present || legacySubject != nil || !valid || canonicalRefs == nil || len(canonicalRefs) != 0 {
		t.Fatalf("explicit field clear did not survive canonical projection: %+v", projection)
	}
}

func TestNatsRequestBuilderPreservesHistoryBoundsAndLegacyInviteTargets(t *testing.T) {
	type historyInput struct {
		Since string `json:"since"`
		Limit uint64 `json:"limit"`
		Room  string `json:"room"`
	}
	for _, tc := range []struct {
		limit uint64
		want  uint32
	}{
		{17, 17}, {math.MaxUint32, math.MaxUint32}, {math.MaxUint32 + 1, 0},
	} {
		request, canonical, err := buildProtoRPCRequest("history", historyInput{Since: "11", Limit: tc.limit, Room: "review"}, nil)
		if err != nil || request.GetHistory() == nil || request.GetHistory().Limit != tc.want ||
			request.GetHistory().GetRoom() != "review" || canonical["since"] != "11" {
			t.Fatalf("history limit %d = %v %+v (%v)", tc.limit, request, canonical, err)
		}
		_, present := canonical["limit"]
		if present != (tc.want != 0) {
			t.Errorf("canonical history limit presence = %v for %+v", present, tc)
		}
	}
	type inviteInput struct {
		Room     string               `json:"room"`
		Targets  []string             `json:"targets"`
		Protocol envelope.ProtocolRef `json:"protocol"`
	}
	request, canonical, err := buildProtoRPCRequest("invite", inviteInput{
		Room: "review", Targets: []string{"reader"}, Protocol: envelope.ProtocolRef{ID: "fixture", Sequence: 1},
	}, nil)
	if err != nil || request.GetInvite() == nil || request.GetInvite().Room != "review" ||
		request.GetInvite().Protocol == nil || request.GetInvite().Protocol.GetId() != "fixture" {
		t.Fatalf("legacy invite target translation: %v (%v)", request, err)
	}
	targets, good := canonical["addresses"].([]string)
	if !good || !slices.Equal(targets, []string{"reader"}) {
		t.Fatalf("canonical invite target list = %+v", canonical)
	}
}
