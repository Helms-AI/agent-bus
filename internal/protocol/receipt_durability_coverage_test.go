package protocol

import (
	"errors"
	"math"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type failingReceiptSigner struct {
	failure error
}

func (s failingReceiptSigner) Address() string   { return "receipt-owner" }
func (s failingReceiptSigner) AgentName() string { return "reader" }
func (s failingReceiptSigner) SignProtocolReceipt(map[string]any) (any, error) {
	return nil, s.failure
}
func (failingReceiptSigner) VerifyProtocolReceipt(map[string]any, any) bool { return false }

func TestProtocolReceiptSignerFailureLeavesNoStoreOrOfflineRecord(t *testing.T) {
	storage := NewMemoryProtocolStore(nil)
	failure := errors.New("fixture signer unavailable")
	reg := openProtocolFaultRegistry(t, RegistryOptions{Store: storage, Identity: failingReceiptSigner{failure: failure}})
	ctx := t.Context()
	genesis, err := reg.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := reg.Receipt(ctx, reg.identity.Address(), reg.identity.AgentName(), genesis.Revision, "loaded")
	if result != nil || !buserr.HasCode(err, "protocol_receipt") || !errors.Is(err, failure) {
		t.Fatalf("signer failure was not surfaced: %+v, %v", result, err)
	}
	if keys, err := storage.ReceiptKeys(ctx); err != nil || len(keys) != 0 {
		t.Fatalf("unsigned receipt was stored: %v, %v", keys, err)
	}
	if err := reg.FlushReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, err := storage.ReceiptKeys(ctx); err != nil || len(keys) != 0 {
		t.Fatalf("unsigned receipt was buffered for retry: %v, %v", keys, err)
	}
}

func TestProtocolRecordSerializationRejectsNonJSONWithoutPublishing(t *testing.T) {
	for _, store := range []Store{NewMemoryProtocolStore(nil), NewFileProtocolStore(t.TempDir(), false)} {
		t.Run(store.Type(), func(t *testing.T) {
			ctx := t.Context()
			key := "versions." + SeqStr(1)
			if created, err := store.Create(ctx, key, map[string]any{"unrepresentable": math.Inf(1)}); created || !buserr.HasCode(err, "protocol_invalid") {
				t.Fatalf("nonportable value = %v, %v", created, err)
			}
			if value, err := store.Read(ctx, key); err != nil || value != nil {
				t.Fatalf("failed value left an immutable artifact: %+v, %v", value, err)
			}
			if created, err := store.Create(ctx, key, map[string]any{"portable": map[int]string{5: "fixture"}}); err != nil || !created {
				t.Fatalf("valid JSON representation rejected: %v, %v", created, err)
			}
			result, err := store.Read(ctx, key)
			converted, ok := result["portable"].(map[string]any)
			if err != nil || !ok || converted["5"] != "fixture" {
				t.Fatalf("JSON-backed fallback lost data: %+v, %v", result, err)
			}
		})
	}
}
