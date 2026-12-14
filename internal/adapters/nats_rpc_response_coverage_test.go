package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestNatsRPCResponseValidationAndProtocolAttachment(t *testing.T) {
	url, stop := startAdapterTestNATS(t)
	t.Cleanup(stop)
	cfg := natsutil.ClientConfig{Servers: []string{url}, Namespace: "rpc-fixture", TimeoutMS: 1200}
	paths, err := natsutil.Subjects(cfg.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)

	var calls atomic.Int32
	sub, err := peer.Subscribe(paths.RPC+natsutil.AgentToken("reader"), func(m *nats.Msg) {
		var request agentbusv2.AuthorityRPCRequest
		if !hasWireMagicV2(m.Data) || request.UnmarshalVT(m.Data[len(wireMagicV2):]) != nil {
			t.Error("expected a protobuf RPC request")
			return
		}
		n := calls.Add(1)
		if n == 2 {
			create := request.GetCreateRoom()
			if create == nil || create.Name != "review" || create.Protocol == nil ||
				create.Protocol.Revision != "active" || create.Protocol.Sequence != 7 {
				t.Errorf("room operation lost current protocol ref: %+v", create)
			}
		}
		var data []byte
		switch n {
		case 1:
			data = []byte(`{"v":1,"result":{"ok":true}}`)
		case 2, 4, 5:
			reply := &agentbusv2.AuthorityRPCResponse{WireVersion: 2}
			switch n {
			case 2:
				reply.Result = &agentbusv2.AuthorityRPCResponse_CreateRoom{CreateRoom: &agentbusv2.CreateRoomResponse{
					Created: true, Room: &agentbusv2.Room{Name: "review", Owner: "reader", State: agentbusv2.RoomState_ROOM_STATE_OPEN},
				}}
			case 4:
				reply.WireVersion = 99
			case 5:
				reply.Error = &agentbusv2.BusError{Code: "forbidden", Message: "fixture policy denied request"}
			}
			raw, err := reply.MarshalVT()
			if err != nil {
				t.Errorf("marshal fixture protobuf reply: %v", err)
				return
			}
			data = append(append([]byte{}, wireMagicV2[:]...), raw...)
		case 3:
			// The transport delivered an empty payload, distinguish it from a
			// valid authority response with an empty result.
		default:
			t.Errorf("unexpected authority request %d", n)
			return
		}
		if err := m.Respond(data); err != nil {
			t.Errorf("publish fixture authority reply: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}

	ad, err := NewNatsAdapter(NatsOptions{Agent: "reader", Config: cfg, WireCodec: wireCodecProtobufV2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ad.Close() })
	unavailable := errors.New("fixture protocol registration failed")
	ad.SetProtocolRef(func(context.Context) (*envelope.ProtocolRef, error) { return nil, unavailable })
	if _, err := ad.CreateRoom(t.Context(), CreateRoomInput{Name: "review"}); !errors.Is(err, unavailable) || calls.Load() != 0 {
		t.Fatalf("mutation went to authority despite missing protocol registration: %v calls=%d", err, calls.Load())
	}
	// Read-like health queries do not require the mutation protocol callback.
	raw, err := ad.RPC(t.Context(), "health", nil)
	var health struct {
		OK bool `json:"ok"`
	}
	if err != nil || json.Unmarshal(raw, &health) != nil || !health.OK {
		t.Fatalf("valid JSON compatibility reply was lost: %s (%v)", raw, err)
	}
	ad.SetProtocolRef(func(context.Context) (*envelope.ProtocolRef, error) {
		return &envelope.ProtocolRef{ID: "fixture", Revision: "active", Sequence: 7}, nil
	})
	created, err := ad.CreateRoom(t.Context(), CreateRoomInput{Name: "review"})
	if err != nil || created == nil || !created.Created || created.Room.Name != "review" {
		t.Fatalf("valid authority creation reply: %+v (%v)", created, err)
	}
	for _, code := range []string{"nats_unavailable", "bad_response", "forbidden"} {
		if out, err := ad.RPC(t.Context(), "health", nil); out != nil || !buserr.HasCode(err, code) {
			t.Fatalf("invalid or denied provider response lost error %q: %s (%v)", code, out, err)
		}
	}
	if calls.Load() != 5 {
		t.Fatalf("transport retried a terminal response unexpectedly: %d requests", calls.Load())
	}
}
