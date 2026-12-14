package bus

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

func TestADEMetadataInvalidInputs(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	invalid := "not an identifier"
	zero, partial, over := 0.0, 1.25, float64(math.MaxInt64/int64(time.Second))+1
	for _, tc := range []struct {
		name, code string
		params     spi.MessagingSendParams
	}{
		{"correlation", "bad_id", spi.MessagingSendParams{CorrelationID: &invalid}},
		{"submission", "bad_submission", spi.MessagingSendParams{SubmissionID: invalid}},
		{"zero", "usage", spi.MessagingSendParams{TTLSeconds: &zero}},
		{"fraction", "usage", spi.MessagingSendParams{TTLSeconds: &partial}},
		{"overflow", "usage", spi.MessagingSendParams{TTLSeconds: &over}},
		{"expired", "usage", spi.MessagingSendParams{Deadline: now.Format(time.RFC3339Nano)}},
		{"unrepresentable", "usage", spi.MessagingSendParams{Deadline: "9999-12-31T23:59:59Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, ttl, err := metadataRefs(tc.params, now)
			if failure, ok := buserr.AsBusError(err); !ok || failure.Code != tc.code || refs != nil || ttl != nil {
				t.Fatalf("invalid metadata produced refs %v, ttl %v, err %v", refs, ttl, err)
			}
		})
	}
}

func TestADEMetadataEarliestDeadline(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	const ref = "note.md"
	ttl := 5.0
	for _, tc := range []struct {
		name      string
		offset    time.Duration
		seconds   float64
		effective time.Duration
	}{
		{"ttl wins", 8 * time.Second, 5, 5 * time.Second},
		{"equal", 5 * time.Second, 5, 5 * time.Second},
		{"precise deadline wins", 1500 * time.Millisecond, 2, 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadline := now.Add(tc.offset).Format(time.RFC3339Nano)
			refs, seconds, err := metadataRefs(spi.MessagingSendParams{Refs: []string{ref}, Deadline: deadline, TTLSeconds: &ttl}, now)
			if err != nil || seconds == nil || *seconds != tc.seconds || len(refs) != 2 || refs[0] != ref || ttl != 5 {
				t.Fatalf("bad effective TTL: %v, %v, %v", refs, seconds, err)
			}
			// Keep the requested TTL for submission identity, even if the earlier
			// deadline shortens the lifetime used by the transport.
			metadata, ok := parseMetadata(refs[1])
			if !ok || metadata.Get("ttl") != "5" || metadata.Get("deadline") != deadline {
				t.Fatalf("lost original timing: %v", refs)
			}
			raw := envelope.Envelope{Refs: refs, TS: now.Format(time.RFC3339Nano), TTL: seconds}
			msg := spiMessage(&raw)
			if msg.Deadline != now.Add(tc.effective).Format(time.RFC3339Nano) || msg.TTLSeconds == nil || *msg.TTLSeconds != tc.seconds || !slices.Equal(msg.Refs, []string{ref}) {
				t.Fatalf("unexpected message timing: %+v", msg)
			}
			raw.TS = "unknown"
			incomplete := spiMessage(&raw)
			if incomplete.Deadline != "" || incomplete.TTLSeconds == nil || *incomplete.TTLSeconds != tc.seconds {
				t.Fatalf("bad timestamp produced an absolute expiration: %+v", incomplete)
			}
		})
	}
}
