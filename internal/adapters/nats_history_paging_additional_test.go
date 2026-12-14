package adapters

import (
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

type historyRequestFixture struct {
	Op    string `json:"op"`
	Input struct {
		Limit   int    `json:"limit"`
		Since   string `json:"since"`
		Address string `json:"address"`
		Room    string `json:"room"`
		Thread  string `json:"thread"`
		Box     string `json:"box"`
	} `json:"input"`
}

type historyRowFixture struct {
	Cursor   string             `json:"cursor"`
	Envelope *envelope.Envelope `json:"envelope"`
}

type historyPageFixture struct {
	Messages []historyRowFixture `json:"messages"`
	More     bool                `json:"more"`
}

type historyRPCFixture[T historyPageFixture | string] struct {
	Version int `json:"v"`
	Result  T   `json:"result"`
}

func TestNatsHistoryPaginatesWithoutDroppingScopeOrExceedingLimit(t *testing.T) {
	url, stop := startAdapterTestNATS(t)
	t.Cleanup(stop)
	room := "review"
	cfg := natsutil.ClientConfig{Servers: []string{url}, Namespace: "paging-review"}
	paths, err := natsutil.Subjects(cfg.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	post, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "sender", To: room, Room: &room, Marker: "PROGRESS", Subject: "Review status",
	})
	if err != nil {
		t.Fatal(err)
	}
	post.Refs, post.Via = nil, nil
	var calls atomic.Int32
	sub, err := peer.Subscribe(paths.RPC+natsutil.AgentToken("reader"), func(m *nats.Msg) {
		var req historyRequestFixture
		if err := json.Unmarshal(m.Data, &req); err != nil {
			t.Errorf("decode history request: %v", err)
			return
		}
		call := calls.Add(1)
		input := req.Input
		if req.Op != "history" || input.Address != "reader" || input.Room != room ||
			input.Thread != "fixture-thread" || input.Box != "outbox" {
			t.Errorf("lost history scope on call %d: %+v", call, req)
		}
		var reply []byte
		var err error
		switch call {
		case 1, 2:
			wantCursor := natsutil.CursorFor(uint64(6 + call))
			wantLimit := int(3 - call)
			if input.Since != wantCursor || input.Limit != wantLimit {
				t.Errorf("page %d cursor/limit = %q/%d, want %q/%d", call, input.Since, input.Limit, wantCursor, wantLimit)
			}
			row := historyRowFixture{Cursor: natsutil.CursorFor(uint64(7 + call)), Envelope: post}
			reply, err = json.Marshal(historyRPCFixture[historyPageFixture]{Version: 1,
				Result: historyPageFixture{Messages: []historyRowFixture{row}, More: true}})
		case 3:
			if input.Limit != 200 || input.Since != "" {
				t.Errorf("unbounded history page not capped: %+v", input)
			}
			reply, err = json.Marshal(historyRPCFixture[historyPageFixture]{Version: 1,
				Result: historyPageFixture{Messages: []historyRowFixture{}, More: true}})
		case 4:
			reply, err = json.Marshal(historyRPCFixture[string]{Version: 1, Result: "not a history object"})
		default:
			t.Errorf("unexpected extra history call %d", call)
			return
		}
		if err != nil {
			t.Errorf("marshal fixture page: %v", err)
			return
		}
		if err := m.Respond(reply); err != nil {
			t.Errorf("reply to history: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}

	ad, err := NewNatsAdapter(NatsOptions{Agent: "reader", Config: cfg, WireCodec: wireCodecJSONV1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ad.Close() })
	filter := HistoryFilter{Address: "reader", Box: "outbox", Thread: "fixture-thread",
		Room: &room, Since: natsutil.CursorFor(7), Limit: 2}
	rows, err := ad.History(t.Context(), filter)
	if err != nil || len(rows) != 2 || calls.Load() != 2 {
		t.Fatalf("bounded history = %+v (%v), had %d requests", rows, err, calls.Load())
	}
	for index, row := range rows {
		if row.Cursor != natsutil.CursorFor(uint64(8+index)) || row.Envelope == nil ||
			row.Envelope.ID != post.ID || row.Envelope.Refs == nil || row.Envelope.Via == nil {
			t.Fatalf("history row did not preserve cursor/envelope contract: %+v", row)
		}
	}
	filter.Limit, filter.Since = 0, ""
	if rows, err := ad.History(t.Context(), filter); err != nil || len(rows) != 0 || calls.Load() != 3 {
		t.Fatalf("empty page with More did not terminate: %+v (%v), had %d requests", rows, err, calls.Load())
	}
	if _, err := ad.History(t.Context(), filter); !buserr.HasCode(err, "bad_response") {
		t.Fatalf("malformed history page error = %v", err)
	}
}
