package protocol

import (
	"context"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestJetStreamReceiptUpdateAdvancesGenerationOnlyForNewStatus(t *testing.T) {
	url, stop := startProtocolTestNats(t)
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := natsutil.ClientConfig{Servers: []string{url}, Bucket: "RECEIPT_GENERATION_FIXTURE", Provision: true}
	store := NewNatsProtocolStore(NatsProtocolStoreOptions{ClientConfig: cfg})
	defer store.Close()
	key := "receipts." + receiptSessionHash("fixture") + "." + SeqStr(1)
	post := func(status string) {
		t.Helper()
		if _, err := store.Receipt(ctx, key, map[string]any{"data": map[string]any{"status": status}}, keepReceiptStatus); err != nil {
			t.Fatal(err)
		}
	}
	row := func(want string) uint64 {
		t.Helper()
		current, err := store.row(ctx, key)
		data, ok := current.val["data"].(map[string]any)
		if err != nil || current.rev == 0 || !ok || data["status"] != want {
			t.Fatalf("receipt generation = %+v, %v; want %s", current, err, want)
		}
		return current.rev
	}
	post("loaded")
	loaded := row("loaded")
	post("delivered")
	delivered := row("delivered")
	if delivered <= loaded {
		t.Fatalf("new delivered status did not advance KV revision: %d → %d", loaded, delivered)
	}
	post("loaded")
	post("delivered")
	if unchanged := row("delivered"); unchanged != delivered {
		t.Fatalf("ignored status changed KV revision: %d → %d", delivered, unchanged)
	}
}
