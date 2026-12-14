package authority

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

func TestProtoDispatchDistinguishesMissingPayloadsAndReadOnlyDefaults(t *testing.T) {
	a, err := New(nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	req := &agentbusv2.AuthorityRPCRequest{WireVersion: 2}
	ctx := t.Context()
	for _, tc := range []struct{ op, code string }{
		{"send", "invalid_envelope"}, {"create", "bad_room_name"},
		{"update", "no_room"}, {"invite", "no_room"}, {"join", "no_room"},
		{"leave", "no_room"}, {"archive", "no_room"}, {"members", "no_room"},
		{"unknown-operation", "usage"},
	} {
		if out, err := a.dispatchProto(ctx, "reader", tc.op, req); out != nil || !buserr.HasCode(err, tc.code) {
			t.Errorf("missing %s payload = %v (%v), want %s", tc.op, out, err, tc.code)
		}
	}
	lookup, err := a.dispatchProto(ctx, "reader", "lookup", req)
	if err != nil || lookup.GetLookup() == nil || lookup.GetLookup().Found || lookup.GetLookup().Room != nil {
		t.Fatalf("empty lookup fabricated a room: %v (%v)", lookup, err)
	}
	history, err := a.dispatchProto(ctx, "reader", "history", req)
	if err != nil || history.GetHistory() == nil || len(history.GetHistory().Rows) != 0 || history.GetHistory().HasMore {
		t.Fatalf("default empty history did not reflect empty mailbox: %v (%v)", history, err)
	}
	barrier, err := a.dispatchProto(ctx, "reader", "protocol_barrier", req)
	if err != nil || barrier.GetProtocolBarrier() == nil || !barrier.GetProtocolBarrier().Ok ||
		barrier.GetProtocolBarrier().Revision != "" || barrier.GetProtocolBarrier().ActiveWireCodec == "" {
		t.Fatalf("barrier without registry fabricated a protocol head or lost the codec: %v (%v)", barrier, err)
	}
	a.rooms["public"] = &roomEntry{room: adapters.Room{Name: "public", Owner: "owner", State: "open"}}
	a.rooms["private"] = &roomEntry{room: adapters.Room{Name: "private", Owner: "owner", Private: true, State: "open"}}
	list, err := a.dispatchProto(ctx, "reader", "list", req)
	if err != nil || list.GetListRooms() == nil || len(list.GetListRooms().Rooms) != 1 ||
		list.GetListRooms().Rooms[0].Name != "public" {
		t.Fatalf("unfiltered room list did not enforce visibility: %v (%v)", list, err)
	}
	if len(a.bindings) != 0 || a.lastSeq != 0 || len(a.inboxes) != 0 {
		t.Fatal("read defaults or invalid requests mutated authority state")
	}
}
