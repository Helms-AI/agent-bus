package adapters

import (
	"encoding/json"
	"slices"
	"testing"

	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestNatsRPCResultProjectionDoesNotFabricateMissingRooms(t *testing.T) {
	ad := NatsAdapter{}
	for _, tc := range []struct {
		op   string
		resp *agentbusv2.AuthorityRPCResponse
		want string
	}{
		{"health", nil, "null"},
		{"health", &agentbusv2.AuthorityRPCResponse{}, "null"},
		{"health", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Health{}}, "{}"},
		{"tail", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Tail{}}, `""`},
		{"history", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_History{}}, `{"messages":[],"more":false}`},
		{"update", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_UpdateRoom{}}, "null"},
		{"join", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_JoinRoom{}}, "null"},
		{"leave", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_LeaveRoom{}}, "null"},
		{"archive", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_ArchiveRoom{}}, "null"},
		{"lookup", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Lookup{}}, "null"},
		{"members", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Members{}}, "[]"},
		{"list", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_ListRooms{}}, "[]"},
		{"invite", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_Invite{}}, "[]"},
		{"protocol_barrier", &agentbusv2.AuthorityRPCResponse{Result: &agentbusv2.AuthorityRPCResponse_ProtocolBarrier{}}, "{}"},
	} {
		got, err := ad.protoRPCResultToJSON(tc.op, tc.resp)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s response for missing payload = %q (%v), want %q", tc.op, got, err, tc.want)
		}
	}
}

func TestNatsRPCResultProjectionRetainsDeliveryAndPagingMetadata(t *testing.T) {
	ad := NatsAdapter{name: "nats", paths: natsutil.NamespaceSubjects{Namespace: "review"}}
	raw, err := ad.protoRPCResultToJSON("send", &agentbusv2.AuthorityRPCResponse{
		Result: &agentbusv2.AuthorityRPCResponse_Send{Send: &agentbusv2.SendResponse{
			Id: "fixture", Delivered: []string{"reader"}, Duplicate: true,
		}},
	})
	var receipt SendReceipt
	if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.Adapter != "nats" || receipt.ID != "fixture" ||
		receipt.Ref != "nats:review/fixture" || !receipt.Duplicate || !slices.Equal(receipt.Delivered, []string{"reader"}) {
		t.Fatalf("legacy send receipt = %s (%v)", raw, err)
	}

	raw, err = ad.protoRPCResultToJSON("invite", &agentbusv2.AuthorityRPCResponse{
		Result: &agentbusv2.AuthorityRPCResponse_Invite{Invite: &agentbusv2.InviteResponse{
			Invited: []string{"reader"},
			Failed:  []*agentbusv2.InviteFailure{nil, {Target: "offline"}, {Target: "other", Reason: "not_member"}},
		}},
	})
	var outcomes []InviteOutcome
	want := []InviteOutcome{{Address: "reader", Status: "invited"}, {Address: "offline", Status: "failed"}, {Address: "other", Status: "not_member"}}
	if err != nil || json.Unmarshal(raw, &outcomes) != nil || !slices.Equal(outcomes, want) {
		t.Fatalf("legacy invite outcomes = %s (%v)", raw, err)
	}

	type historyRow struct {
		Cursor string `json:"cursor"`
		Seq    uint64 `json:"seq"`
	}
	type historyPage struct {
		Messages   []historyRow `json:"messages"`
		More       bool         `json:"more"`
		NextCursor string       `json:"next_cursor"`
	}
	raw, err = ad.protoRPCResultToJSON("history", &agentbusv2.AuthorityRPCResponse{
		Result: &agentbusv2.AuthorityRPCResponse_History{History: &agentbusv2.HistoryResponse{
			Rows:    []*agentbusv2.HistoryRow{nil, {Cursor: "8"}, {Cursor: "9", Seq: 9}},
			HasMore: true, NextCursor: "9",
		}},
	})
	var page historyPage
	if err != nil || json.Unmarshal(raw, &page) != nil || !page.More || page.NextCursor != "9" ||
		!slices.Equal(page.Messages, []historyRow{{Cursor: "8"}, {Cursor: "9", Seq: 9}}) {
		t.Fatalf("legacy history page = %s (%v)", raw, err)
	}
}
