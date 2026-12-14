package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
)

type receiptFlushFixture struct {
	Store
	offline bool
	blocked string
	once    func()
}

func (s *receiptFlushFixture) Receipt(ctx context.Context, key string, value map[string]any, keep KeepFunc) (map[string]any, error) {
	if s.offline || s.blocked == key {
		return nil, errors.New("fixture receipt transport unavailable")
	}
	if run := s.once; run != nil {
		s.once = nil
		run()
	}
	return s.Store.Receipt(ctx, key, value, keep)
}

func TestProtocolReceiptFlushRetainsNewerAndUnsentRows(t *testing.T) {
	ctx := t.Context()
	id := &hmacReceiptID{addr: "receipt-owner", agent: "reader", key: bytes.Repeat([]byte{21}, 32)}
	store := &receiptFlushFixture{Store: NewMemoryProtocolStore(nil), offline: true}
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: store, Identity: id})
	opts := PublishOptions{Actor: "publisher"}
	first, err := r.Publish(ctx, BuiltinProtocol(), opts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Publish(ctx, BuiltinProtocol(), opts)
	if err != nil {
		t.Fatal(err)
	}
	type receiptRow struct {
		Data ReceiptData `json:"data"`
	}
	readBuffer := func() map[string]receiptRow {
		t.Helper()
		raw, err := os.ReadFile(r.offlineReceiptsPath())
		if err != nil {
			t.Fatal(err)
		}
		var rows map[string]receiptRow
		if err := json.Unmarshal(raw, &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	queue := func(revision, status string) {
		t.Helper()
		result, err := r.Receipt(ctx, id.Address(), id.AgentName(), revision, status)
		if err != nil || result["synced"] != false {
			t.Fatalf("offline receipt was not buffered: %+v, %v", result, err)
		}
	}
	queue(first.Revision, "loaded")
	queue(second.Revision, "loaded")
	firstKey := fmt.Sprintf("receipts.%s.%s", receiptSessionHash(id.Address()), SeqStr(first.Sequence))
	secondKey := fmt.Sprintf("receipts.%s.%s", receiptSessionHash(id.Address()), SeqStr(second.Sequence))
	if err := r.FlushReceipts(ctx); err != nil || len(readBuffer()) != 2 {
		t.Fatalf("offline flush lost pending rows: %v", err)
	}
	store.offline, store.blocked = false, secondKey
	store.once = func() {
		// The first row has been read for upload. Replace its offline value
		// before the upload's acknowledgement is processed.
		store.offline = true
		defer func() { store.offline = false }()
		queue(first.Revision, "delivered")
		queue(first.Revision, "loaded")
	}
	if err := r.FlushReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	rows := readBuffer()
	if len(rows) != 2 || rows[firstKey].Data.Status != "delivered" || rows[secondKey].Data.Status != "loaded" {
		t.Fatalf("partially flushed buffer discarded newer or unsent status: %+v", rows)
	}
	store.blocked = ""
	if err := r.FlushReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.offlineReceiptsPath()); !os.IsNotExist(err) {
		t.Fatalf("fully synced buffer remains: %v", err)
	}
	receipts, err := r.Receipts(ctx)
	if err != nil || len(receipts) != 2 || receipts[0].Data.Status != "delivered" || receipts[1].Data.Status != "loaded" {
		t.Fatalf("sync replaced a newer receipt: %+v, %v", receipts, err)
	}
}
