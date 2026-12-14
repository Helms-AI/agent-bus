package wire

import (
	"encoding/json"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"google.golang.org/protobuf/proto"
)

func TestLegacyRPCResponsesInferOperationAndPreserveResults(t *testing.T) {
	cursor := natsutil.CursorFor(17)
	room := &agentbusv2.Room{Name: "review"}
	fixtures := []struct {
		name string
		wire string
		want *agentbusv2.AuthorityRPCResponse
	}{
		{"wrapped tail", `{"result":{"cursor":"` + cursor + `"}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Tail{Tail: &agentbusv2.TailResponse{Cursor: cursor}},
		}},
		{"scalar tail", `{"result":"` + cursor + `"}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Tail{Tail: &agentbusv2.TailResponse{Cursor: cursor}},
		}},
		{"legacy history rows", `{"result":{"rows":[{"cursor":"` + cursor + `","envelope":null},{"seq":18}],"has_more":true}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_History{History: &agentbusv2.HistoryResponse{
				Rows: []*agentbusv2.HistoryRow{{Seq: 17, Cursor: cursor}, {Seq: 18}}, HasMore: true,
			}},
		}},
		{"empty messages", `{"result":{"messages":[]}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_History{History: &agentbusv2.HistoryResponse{}},
		}},
		{"raw members", `{"room":"review","result":[{"address":"reader","status":"member"}]}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Members{Members: &agentbusv2.MembersResponse{
				Room: "review", Members: []*agentbusv2.RoomMember{{Address: "reader", Status: "member"}},
			}},
		}},
		{"wrapped members", `{"room":"outer","result":{"room":"review","members":[{"address":"reader"}]}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Members{Members: &agentbusv2.MembersResponse{
				Room: "review", Members: []*agentbusv2.RoomMember{{Address: "reader"}},
			}},
		}},
		{"wrapped invitations", `{"room":"outer","result":{"room":"review","invited":["reader"],"failed":[{"target":"other","reason":"already_member"}]}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Invite{Invite: &agentbusv2.InviteResponse{
				Room: "review", Invited: []string{"reader"},
				Failed: []*agentbusv2.InviteFailure{{Target: "other", Reason: "already_member"}},
			}},
		}},
		{"wrapped rooms", `{"result":{"rooms":[{"name":"review","id":"review"}]}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_ListRooms{ListRooms: &agentbusv2.ListRoomsResponse{Rooms: []*agentbusv2.Room{room}}},
		}},
		{"looked-up room", `{"result":{"name":"review","id":"review"}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Lookup{Lookup: &agentbusv2.LookupResponse{Room: room, Found: true}},
		}},
		{"not found", `{"result":{"found":false,"room":null}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Lookup{Lookup: &agentbusv2.LookupResponse{}},
		}},
		{"barrier sequence", `{"result":{"sequence":3}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_ProtocolBarrier{ProtocolBarrier: &agentbusv2.ProtocolBarrierResponse{Sequence: 3}},
		}},
		{"health response", `{"result":{"ok":true,"namespace":"fixture"}}`, &agentbusv2.AuthorityRPCResponse{
			Result: &agentbusv2.AuthorityRPCResponse_Health{Health: &agentbusv2.HealthResponse{Ok: true, Namespace: "fixture"}},
		}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			fixture.want.WireVersion = 1
			got, err := NewJSONv1Codec().UnmarshalRPCResponse([]byte(fixture.wire))
			if err != nil || !proto.Equal(got, fixture.want) {
				t.Fatalf("decode returned %v, %v; want %v", got, err, fixture.want)
			}
		})
	}
}

func TestJSONRPCResponseRejectsWrongResultShapes(t *testing.T) {
	t.Run("outer framing", func(t *testing.T) {
		for _, raw := range []string{"", "[]", `{"result":`} {
			got, err := NewJSONv1Codec().UnmarshalRPCResponse([]byte(raw))
			if got != nil || !buserr.HasCode(err, "invalid_json") {
				t.Errorf("decode %q returned %v, %v; want invalid_json", raw, got, err)
			}
		}
	})
	for _, op := range []string{"health", "tail", "history", "send", "create", "update", "invite", "join", "leave", "archive", "members", "lookup", "list", "protocol_barrier", "unknown"} {
		t.Run(op, func(t *testing.T) {
			raw := []byte(`{"op":"` + op + `","result":42}`)
			got, err := NewJSONv1Codec().UnmarshalRPCResponse(raw)
			if got != nil || !buserr.HasCode(err, "bad_response") {
				t.Fatalf("decode %q returned %v, %v; want bad_response", raw, got, err)
			}
		})
	}
	for _, raw := range []string{
		`{"sealed":"not base64"}`,
		`{"op":"update","result":{"room":true}}`,
		`{"op":"join","result":{"room":true}}`,
		`{"op":"invite","result":[7]}`,
		`{"op":"members","result":[7]}`,
		`{"op":"lookup","result":{"found":42}}`,
		`{"op":"lookup","result":{"name":42}}`,
		`{"op":"update","result":{"name":42}}`,
		`{"op":"leave","result":{"name":42}}`,
		`{"op":"list","result":[7]}`,
	} {
		got, err := NewJSONv1Codec().UnmarshalRPCResponse([]byte(raw))
		if got != nil || !buserr.HasCode(err, "bad_response") {
			t.Errorf("decode %q returned %v, %v; want bad_response", raw, got, err)
		}
	}
}

func TestJSONRPCResponseProjectsPartialOptionalResults(t *testing.T) {
	type legacyFrame struct {
		Operation string          `json:"op"`
		Result    json.RawMessage `json:"result"`
	}
	fixtures := []struct {
		op   string
		resp *agentbusv2.AuthorityRPCResponse
		want string
	}{
		{"health", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Health{}}, "{}"},
		{"tail", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Tail{}}, `""`},
		{"history", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_History{
			History: &agentbusv2.HistoryResponse{Rows: []*agentbusv2.HistoryRow{nil, {Cursor: "fixture"}}},
		}}, `{"messages":[{"cursor":"fixture"}],"more":false}`},
		{"send", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Send{
			Send: &agentbusv2.SendResponse{Id: "fixture"},
		}}, `{"delivered":[],"id":"fixture"}`},
		{"create", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_CreateRoom{}}, "{}"},
		{"update", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_UpdateRoom{}}, "null"},
		{"invite", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Invite{}}, "[]"},
		{"join", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_JoinRoom{}}, "null"},
		{"members", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Members{
			Members: &agentbusv2.MembersResponse{Members: []*agentbusv2.RoomMember{nil}},
		}}, "[]"},
		{"lookup", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Lookup{}}, "null"},
		{"list", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_ListRooms{
			ListRooms: &agentbusv2.ListRoomsResponse{Rooms: []*agentbusv2.Room{nil}},
		}}, "[]"},
		{"protocol_barrier", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_ProtocolBarrier{
			ProtocolBarrier: &agentbusv2.ProtocolBarrierResponse{},
		}}, `{"ok":false}`},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.op, func(t *testing.T) {
			raw, err := NewJSONv1Codec().MarshalRPCResponse(fixture.resp)
			if err != nil {
				t.Fatal(err)
			}
			var decoded legacyFrame
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.Operation != fixture.op || string(decoded.Result) != fixture.want {
				t.Fatalf("projected %s with operation %q; want %s with %q", decoded.Result, decoded.Operation, fixture.want, fixture.op)
			}
		})
	}
}
