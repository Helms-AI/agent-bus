package authority

import (
	"testing"

	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

func TestProtobufRPCOperationNamesAcrossClientVersions(t *testing.T) {
	for _, tc := range []struct {
		request *agentbusv2.AuthorityRPCRequest
		want    string
	}{
		{nil, ""},
		{&agentbusv2.AuthorityRPCRequest{}, ""},
		{&agentbusv2.AuthorityRPCRequest{Op: "create_room"}, "create"},
		{&agentbusv2.AuthorityRPCRequest{Op: "update_room"}, "update"},
		{&agentbusv2.AuthorityRPCRequest{Op: "join_room"}, "join"},
		{&agentbusv2.AuthorityRPCRequest{Op: "leave_room"}, "leave"},
		{&agentbusv2.AuthorityRPCRequest{Op: "archive_room"}, "archive"},
		{&agentbusv2.AuthorityRPCRequest{Op: "list_rooms"}, "list"},
		{&agentbusv2.AuthorityRPCRequest{Op: "members"}, "members"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_Health{}}, "health"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_Tail{}}, "tail"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_History{}}, "history"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_Send{}}, "send"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_CreateRoom{}}, "create"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_UpdateRoom{}}, "update"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_Invite{}}, "invite"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_JoinRoom{}}, "join"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_LeaveRoom{}}, "leave"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_ArchiveRoom{}}, "archive"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_Members{}}, "members"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_Lookup{}}, "lookup"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_ListRooms{}}, "list"},
		{&agentbusv2.AuthorityRPCRequest{Payload: &agentbusv2.AuthorityRPCRequest_ProtocolBarrier{}}, "protocol_barrier"},
	} {
		if got := resolveProtoRPCOp(tc.request); got != tc.want {
			t.Errorf("operation for %v = %q, want %q", tc.request, got, tc.want)
		}
	}
}

func TestSessionProofTranslationRetainsCanonicalSignatures(t *testing.T) {
	for _, proof := range []*agentbusv2.SessionProof{
		{Session: "fixture-session", Device: "fixture-lease", TsMs: 42, Signature: []byte{1, 2, 3}},
		{Session: "fixture-session", Device: "fixture-lease", TsMs: 42, SignatureB64: "AQID",
			RawProofJson: `{"id":"should-not-override"}`},
	} {
		translated, err := sessionProofToMap(proof)
		if err != nil || translated["id"] != "fixture-session" || translated["lease"] != "fixture-lease" ||
			translated["at"] != proof.TsMs || translated["sig"] != "AQID" || len(translated) != 4 {
			t.Fatalf("canonical session proof = %+v (%v)", translated, err)
		}
	}
	legacy, err := sessionProofToMap(&agentbusv2.SessionProof{RawProofJson: `{"id":"legacy","lease":"device","at":12,"sig":"AQID"}`})
	if err != nil || legacy["id"] != "legacy" || legacy["sig"] != "AQID" {
		t.Fatalf("legacy proof did not survive bridge: %+v (%v)", legacy, err)
	}
	if _, err := sessionProofToMap(&agentbusv2.SessionProof{RawProofJson: `["unsupported"]`}); err == nil {
		t.Fatal("non-object legacy proof accepted")
	}
	if absent, err := sessionProofToMap(nil); err != nil || absent != nil {
		t.Fatalf("absent proof = %+v (%v)", absent, err)
	}
	if partial, err := sessionProofToMap(&agentbusv2.SessionProof{Session: "partial"}); err != nil || len(partial) != 0 {
		t.Fatalf("partial proof appeared authenticated: %+v (%v)", partial, err)
	}
}
