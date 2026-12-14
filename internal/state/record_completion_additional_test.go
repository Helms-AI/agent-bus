package state

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestRecordCompletionRequiresCurrentLeaseAndCannotRewriteResult(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, backend := range []string{"file", "kv"} {
		t.Run(backend, func(t *testing.T) {
			now := start
			clock := func() time.Time { return now }
			var sink RecordSinkSPI
			if backend == "file" {
				sink = NewRecordSink(t.TempDir(), "", clock)
			} else {
				sink = NewKVRecordSink(NewMemoryKVRows(), "", clock)
			}
			ctx := t.Context()
			msg, err := envelope.CreateEnvelope(envelope.CreateInput{
				From: "writer", To: "worker", Marker: "HANDOFF", Subject: "Review", Body: "Please record the result.",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sink.Done(ctx, msg.ID, nil); !buserr.HasCode(err, "not_claimed") {
				t.Fatalf("missing record reported completion: %v", err)
			}
			if _, err := sink.Write(ctx, msg); err != nil {
				t.Fatal(err)
			}
			if _, err := sink.Done(ctx, msg.ID, nil); !buserr.HasCode(err, "not_claimed") {
				t.Fatalf("unclaimed work could be completed: %v", err)
			}
			claim, err := sink.Next(ctx)
			if err != nil || claim == nil || claim.Lease == "" {
				t.Fatalf("expected claimed work: %+v (%v)", claim, err)
			}
			stale := decodeMailFixture(t, `{"data":{"lease":"different-worker","receipt":"outside"}}`)
			if _, err := sink.Done(ctx, msg.ID, stale.Data); !buserr.HasCode(err, "stale_lease") {
				t.Fatalf("stale worker could complete another lease: %v", err)
			}
			// The persisted record API receives decoded JSON completion metadata.
			info := struct {
				Lease   string `json:"lease"`
				Receipt string `json:"receipt"`
			}{claim.Lease, "confirmed"}
			encoded, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			completion := decodeMailFixture(t, `{"data":`+string(encoded)+`}`)
			now = now.Add(time.Second)
			done, err := sink.Done(ctx, msg.ID, completion.Data)
			if err != nil || done["receipt"] != "confirmed" || done["done_at"] != "2026-01-02T03:04:06.000Z" ||
				done["state"] != "done" {
				t.Fatalf("worker receipt did not become terminal: %+v (%v)", done, err)
			}
			now = now.Add(time.Second)
			retry, err := sink.Done(ctx, msg.ID, stale.Data)
			if err != nil || retry["receipt"] != done["receipt"] || retry["done_at"] != done["done_at"] {
				t.Fatalf("retry rewrote terminal receipt: %+v (%v)", retry, err)
			}
			if claimed, err := sink.Next(ctx); err != nil || claimed != nil {
				t.Fatalf("completed receipt returned to queue: %+v (%v)", claimed, err)
			}
		})
	}
}
