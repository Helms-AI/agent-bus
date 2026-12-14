package state

import (
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestClaimAfterExpiryReissuesLeaseAndFencesOldWorker(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name string
		open func(*testing.T, func() time.Time) RecordSinkSPI
	}{
		{"file", func(t *testing.T, clock func() time.Time) RecordSinkSPI {
			return NewRecordSink(t.TempDir(), "", clock)
		}},
		{"kv", func(_ *testing.T, clock func() time.Time) RecordSinkSPI {
			return NewKVRecordSink(NewMemoryKVRows(), "", clock)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			queue := tc.open(t, func() time.Time { return now })
			ctx := t.Context()
			message, err := envelope.CreateEnvelope(envelope.CreateInput{
				From: "writer", To: "reader", Marker: "HANDOFF", Subject: "Follow up", Body: "Review the result",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := queue.Write(ctx, message); err != nil {
				t.Fatal(err)
			}
			original, err := queue.Next(ctx)
			if err != nil || original == nil || original.Lease == "" || original.ID != message.ID ||
				original.Attempts != 1 || original.Marker != message.Marker || !strings.Contains(original.Body, message.Body) {
				t.Fatalf("first claim = %+v (%v)", original, err)
			}
			now = now.Add(RecordLeaseTTL - time.Second)
			if blocked, err := queue.Next(ctx); err != nil || blocked != nil {
				t.Fatalf("active lease was claimed twice: %+v (%v)", blocked, err)
			}
			now = now.Add(time.Second)
			retry, err := queue.Next(ctx)
			if err != nil || retry == nil || retry.ID != original.ID || retry.Lease == "" || retry.Lease == original.Lease ||
				retry.Attempts != 2 || retry.LeaseUntil == original.LeaseUntil {
				t.Fatalf("expired work was not leased to a new attempt: %+v (%v)", retry, err)
			}
			if _, err := queue.Fail(ctx, message.ID, "stale worker", original.Lease); !buserr.HasCode(err, "stale_lease") {
				t.Fatalf("previous worker could release the new claim: %v", err)
			}
			result, err := queue.Skip(ctx, message.ID, "handled", retry.Lease)
			if err != nil || result["state"] != "done" || result["skipped_reason"] != "handled" {
				t.Fatalf("new worker could not complete claim: %+v (%v)", result, err)
			}
			if none, err := queue.Next(ctx); err != nil || none != nil {
				t.Fatalf("completed work reentered queue: %+v (%v)", none, err)
			}
		})
	}
}
