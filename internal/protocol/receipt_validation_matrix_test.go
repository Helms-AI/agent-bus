package protocol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
)

type receiptIndexFixture struct {
	Store
	extraKeys []string
	brokenKey string
}

func (s receiptIndexFixture) ReceiptKeys(ctx context.Context) ([]string, error) {
	keys, err := s.Store.ReceiptKeys(ctx)
	if err != nil {
		return nil, err
	}
	return append(keys, s.extraKeys...), nil
}

func (s receiptIndexFixture) Read(ctx context.Context, key string) (map[string]any, error) {
	if key == s.brokenKey {
		return nil, errors.New("fixture receipt disappeared")
	}
	return s.Store.Read(ctx, key)
}

func TestReceiptProjectionOmitsMalformedRowsWithoutHidingValidPeerReceipts(t *testing.T) {
	ctx := t.Context()
	id := &hmacReceiptID{addr: "owner", agent: "reader", key: bytes.Repeat([]byte{23}, 32)}
	storage := NewMemoryProtocolStore(nil)
	keyFor := func(session string) string {
		return fmt.Sprintf("receipts.%s.%s", receiptSessionHash(session), SeqStr(1))
	}
	r := openProtocolFaultRegistry(t, RegistryOptions{Identity: id, Store: receiptIndexFixture{
		Store: storage, extraKeys: []string{keyFor("absent"), keyFor("unreadable"), "receipts.invalid"}, brokenKey: keyFor("unreadable"),
	}})
	head, err := r.Publish(ctx, BuiltinProtocol(), PublishOptions{Actor: "publisher"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Receipt(ctx, id.Address(), id.AgentName(), head.Revision, "delivered"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"null-owner", "session", nil}, {"empty-owner", "session", ""},
		{"invalid-agent", "agent", false}, {"empty-agent", "agent", ""},
		{"invalid-revision", "revision", 5}, {"empty-revision", "revision", ""},
		{"invalid-status", "status", false}, {"unknown-status", "status", "unknown"},
		{"invalid-sequence", "sequence", "1"}, {"bogus-proof", "proof", "incorrect"},
		{"null-payload", "data", nil}, {"invalid-payload", "data", "not a receipt"},
	} {
		session := "fixture-" + tc.name
		data := map[string]any{
			"session": session, "agent": "reader", "revision": head.Revision, "sequence": 1,
			"status": "loaded", "at": "2026-01-01T00:00:00.000Z",
		}
		if tc.field != "data" && tc.field != "proof" {
			data[tc.field] = tc.value
		}
		proof, err := id.SignProtocolReceipt(data)
		if err != nil {
			t.Fatal(err)
		}
		row := map[string]any{"data": data, "proof": proof}
		if tc.field == "data" || tc.field == "proof" {
			row[tc.field] = tc.value
		}
		if _, err := storage.Receipt(ctx, keyFor(session), row, nil); err != nil {
			t.Fatalf("fixture row %s: %v", tc.name, err)
		}
	}
	receipts, err := r.Receipts(ctx)
	if err != nil || len(receipts) != 1 || receipts[0].Data.Session != id.Address() ||
		receipts[0].Data.Status != "delivered" || receipts[0].Data.Revision != head.Revision {
		t.Fatalf("malformed directory data changed authenticated receipt listing: %+v, %v", receipts, err)
	}
}
