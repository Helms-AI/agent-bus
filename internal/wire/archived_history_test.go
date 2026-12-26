package wire

import (
	"testing"

	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

func TestArchivedRoomHistoryRequestRoundTrip(t *testing.T) {
	req := &agentbusv2.AuthorityRPCRequest{
		WireVersion: 2,
		Op:          "archived_history",
		Nonce:       "n-1",
		Payload: &agentbusv2.AuthorityRPCRequest_ArchivedHistory{
			ArchivedHistory: &agentbusv2.ArchivedRoomHistoryRequest{
				Room:      "ticket-42",
				Log:       "log-1",
				BeforeSeq: 100,
				AfterSeq:  10,
				Limit:     25,
			},
		},
	}

	for _, codec := range []Codec{NewProtobufV2Codec(), NewJSONv1Codec()} {
		t.Run(codec.Name(), func(t *testing.T) {
			raw, err := codec.MarshalRPCRequest(req)
			if err != nil {
				t.Fatalf("MarshalRPCRequest: %v", err)
			}
			got, err := codec.UnmarshalRPCRequest(raw)
			if err != nil {
				t.Fatalf("UnmarshalRPCRequest: %v", err)
			}
			if got.Op != "archived_history" {
				t.Fatalf("Op = %q; want archived_history", got.Op)
			}
			ah := got.GetArchivedHistory()
			if ah == nil {
				t.Fatalf("ArchivedHistory payload is nil")
			}
			if ah.Room != "ticket-42" || ah.Log != "log-1" || ah.BeforeSeq != 100 || ah.AfterSeq != 10 || ah.Limit != 25 {
				t.Fatalf("unexpected decoded payload: %+v", ah)
			}
		})
	}
}
