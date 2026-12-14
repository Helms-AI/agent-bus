package state

import (
	"errors"
	"slices"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type outboxSubmissionFixture struct {
	Body string `json:"body"`
}

func TestOutboxRetryPreservesConfirmedRoutesAndImmutableIntent(t *testing.T) {
	fileStore := NewFileState(t.TempDir())
	kvStore := NewKVState(NewMemoryKVRows(), "writer", nil)
	for _, tc := range []struct {
		name string
		box  OutboxStore
	}{
		{"file", fileStore.Outbox("writer")},
		{"kv", kvStore.Outbox("writer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const key = "disposable-outbox"
			routes := []string{"confirmed", "retry", "remaining"}
			input := outboxSubmissionFixture{Body: "original body"}
			original := decodeMailFixture(t, `{"data":{"id":"original-envelope"}}`)
			replacement := decodeMailFixture(t, `{"data":{"id":"replacement-envelope"}}`)
			confirmed := decodeMailFixture(t, `{"data":{"ok":true,"receipt":"original-receipt"}}`)
			temporary := errors.New("disposable route unavailable")
			var attempted []string
			recovering := false
			// The existing outbox callback receives a decoded durable JSON row.
			// Validate the submission and nested envelope before recording any send.
			send := func(route string, row map[string]any) (map[string]any, error) {
				message, valid := row["envelope"].(map[string]any)
				if !valid || message["id"] != "original-envelope" || row["key"] != key {
					t.Fatalf("retry mutated the durable submission: %+v", row)
				}
				attempted = append(attempted, route)
				if route == "retry" && !recovering {
					return nil, temporary
				}
				if route == "confirmed" {
					return confirmed.Data, nil
				}
				return nil, nil
			}
			if _, err := tc.box.Submit(ctx, key, input, original.Data, routes, send); !errors.Is(err, temporary) {
				t.Fatalf("first failed route error = %v", err)
			}
			if !slices.Equal(attempted, []string{"confirmed", "retry"}) {
				t.Fatalf("failed attempt did not stop at its failed route: %v", attempted)
			}
			pending, err := tc.box.Get(ctx, key)
			if err != nil || pending["key"] != key {
				t.Fatalf("failed attempt lost the retry journal: %+v (%v)", pending, err)
			}
			if _, err := tc.box.Submit(ctx, key, outboxSubmissionFixture{Body: "different body"},
				replacement.Data, routes, send); !buserr.HasCode(err, "submission_conflict") {
				t.Fatalf("changed input reused an existing ID: %v", err)
			}

			recovering = true
			retried, err := tc.box.Submit(ctx, key, input, replacement.Data, routes, send)
			if err != nil || !slices.Equal(attempted, []string{"confirmed", "retry", "retry", "remaining"}) {
				t.Fatalf("retry attempted confirmed routes or skipped pending routes: %v (%v)", attempted, err)
			}
			destinations, valid := retried["destinations"].(map[string]any)
			if !valid || len(destinations) != len(routes) {
				t.Fatalf("receipt journal = %+v", retried)
			}
			for _, route := range routes {
				result, ok := destinations[route].(map[string]any)
				if !ok || result["ok"] != true || (route == "confirmed" && result["receipt"] != "original-receipt") {
					t.Errorf("confirmed result for %s = %+v", route, result)
				}
			}
			if rows, err := tc.box.List(ctx); err != nil || len(rows) != 1 || rows[0]["key"] != key {
				t.Fatalf("outbox list did not preserve one logical submission: %+v (%v)", rows, err)
			}
		})
	}
}
