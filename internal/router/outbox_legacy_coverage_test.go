package router

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

func TestStoredOutboxReadersAcceptLegacyEnvelopeShapesWithoutInventingReceipts(t *testing.T) {
	original := &envelope.Envelope{ID: "stored-message", From: "sender", To: "peer", Body: "Original"}
	wire := map[string]any{"id": original.ID, "from": original.From, "to": original.To, "body": original.Body}
	for _, shape := range []struct {
		name string
		row  map[string]any
		ok   bool
	}{
		{"absent", nil, false},
		{"typed", map[string]any{"envelope": original}, true},
		{"typed nested", map[string]any{"envelope": map[string]any{"envelope": original}}, true},
		{"flattened from disk", map[string]any{"envelope": wire}, true},
		{"wrapped from disk", map[string]any{"envelope": map[string]any{"envelope": wire}}, true},
		{"empty", map[string]any{"envelope": map[string]any{"envelope": map[string]any{}}}, false},
		{"corrupt nested", map[string]any{"envelope": map[string]any{"envelope": json.RawMessage("{")}}, false},
		{"corrupt envelope field", map[string]any{"envelope": map[string]any{"id": make(chan bool)}}, false},
	} {
		t.Run(shape.name, func(t *testing.T) {
			got := decodeStoredOutboxEnvelope(shape.row)
			if !shape.ok {
				if got != nil {
					t.Fatalf("malformed journal entry produced an envelope: %+v", got)
				}
			} else if got == nil || got.ID != original.ID || got.To != original.To || got.Body != original.Body {
				t.Fatalf("journal reader lost the persisted envelope: %+v", got)
			}
		})
	}
	receipt := func(data map[string]any) map[string]any {
		return map[string]any{"destinations": map[string]any{"local": data}}
	}
	for _, bad := range []map[string]any{nil, {}, receipt(nil), receipt(map[string]any{"ok": false})} {
		if got := decodeStoredOutboxReceipt("local", bad); got != nil {
			t.Fatalf("journal treated incomplete delivery as success: %+v", got)
		}
	}
	row := receipt(map[string]any{"ok": true, "id": "receipt", "ref": "fixture", "delivered": []any{"peer"}})
	got := decodeStoredOutboxReceipt("local", row)
	if got == nil || !got.Duplicate || got.ID != "receipt" || !slices.Equal(got.Delivered, []string{"peer"}) {
		t.Fatalf("stored delivery receipt not replayable: %+v", got)
	}
	if _, err := storedIntent(map[string]any{"input": json.RawMessage("{")}, original); err == nil {
		t.Fatal("corrupt journal input became a valid retry intent")
	}
	if _, err := storedIntent(map[string]any{"input": []string{"not", "an", "intent"}}, original); err == nil {
		t.Fatal("non-object journal input became a valid retry intent")
	}
}
