package protocol

import (
	"context"
	"slices"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestJetStreamReceiptStoreRejectsMalformedRowsAndDoesNotOwnBorrowedClient(t *testing.T) {
	url, stop := startProtocolTestNats(t)
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := natsutil.ClientConfig{Servers: []string{url}, Bucket: "RECEIPT_FIXTURE", Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	store := NewNatsProtocolStore(NatsProtocolStoreOptions{Client: js, Bucket: cfg.Bucket, Provision: true})
	if store.Location() == "nats://"+cfg.Bucket {
		t.Fatalf("borrowed client did not contribute broker identity: %s", store.Location())
	}
	key := "receipts." + receiptSessionHash("fixture-owner") + "." + SeqStr(1)
	if row, err := store.Read(ctx, key); err != nil || row != nil {
		t.Fatalf("missing receipt = %+v, %v", row, err)
	}
	kv, err := js.KV(cfg.Bucket, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(key, []byte(`["malformed"]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(ctx, key); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("corrupt KV row = %v", err)
	}
	if _, err := store.Receipt(ctx, key, map[string]any{"status": "loaded"}, nil); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("receipt replaced existing corrupt input: %v", err)
	}
	if err := kv.Delete(key); err != nil {
		t.Fatal(err)
	}
	if row, err := store.Read(ctx, key); err != nil || row != nil {
		t.Fatalf("deleted receipt remains visible: %+v, %v", row, err)
	}
	if _, err := store.Receipt(ctx, "receipts.bad", map[string]any{"status": "loaded"}, nil); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("receipt accepted malformed key: %v", err)
	}
	if _, err := store.Receipt(ctx, key, nil, nil); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("receipt accepted nil row: %v", err)
	}
	if _, err := kv.Put("receipts.bad", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Receipt(ctx, key, map[string]any{"status": "loaded"}, nil); err != nil {
		t.Fatal(err)
	}
	if names, err := store.ReceiptKeys(ctx); err != nil || !slices.Equal(names, []string{key}) {
		t.Fatalf("receipt list exposed malformed key: %v, %v", names, err)
	}
	if err := store.Close(); err != nil || js.Conn.IsClosed() {
		t.Fatalf("closing protocol store closed borrowed connection: %v", err)
	}
	absent := NewNatsProtocolStore(NatsProtocolStoreOptions{Client: js, Bucket: "UNPROVISIONED_FIXTURE"})
	if _, err := absent.Read(ctx, key); !buserr.HasCode(err, "network") {
		t.Fatalf("absent bucket error classification was lost: %v", err)
	}
	if _, err := absent.ReceiptKeys(ctx); !buserr.HasCode(err, "network") {
		t.Fatalf("absent bucket key list error classification was lost: %v", err)
	}
}
