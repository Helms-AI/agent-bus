package protocol

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestFilesystemProtocolReceiptsUseAppendOnlyPrivateGenerations(t *testing.T) {
	ctx := t.Context()
	directory := t.TempDir()
	for _, shared := range []bool{false, true} {
		root := filepath.Join(directory, "private")
		wantMode := os.FileMode(0o600)
		if shared {
			root = filepath.Join(directory, "shared")
			wantMode = 0o640
		}
		store := NewFileProtocolStore(root, shared, "fixture")
		if store.Type() != "filesystem" || store.Namespace() != "fixture" || store.Location() != root {
			t.Fatalf("unexpected filesystem descriptor: %s %s %s", store.Type(), store.Namespace(), store.Location())
		}
		key := "receipts." + receiptSessionHash("fixture-owner") + "." + SeqStr(1)
		if row, err := store.Read(ctx, key); err != nil || row != nil {
			t.Fatalf("absent receipt = %+v, %v", row, err)
		}
		if rows, err := store.ReceiptKeys(ctx); err != nil || len(rows) != 0 {
			t.Fatalf("absent receipt index = %+v, %v", rows, err)
		}
		if _, err := store.Create(ctx, key, map[string]any{}); !buserr.HasCode(err, "protocol_invalid") {
			t.Fatalf("immutable Create accepted receipt key: %v", err)
		}
		if _, err := store.Receipt(ctx, "invalid", map[string]any{}, nil); !buserr.HasCode(err, "protocol_invalid") {
			t.Fatalf("Receipt accepted malformed key: %v", err)
		}
		if _, err := store.Receipt(ctx, "versions."+SeqStr(1), map[string]any{}, nil); !buserr.HasCode(err, "protocol_invalid") {
			t.Fatalf("Receipt accepted activation key: %v", err)
		}
		if _, err := store.Receipt(ctx, key, nil, nil); !buserr.HasCode(err, "protocol_invalid") {
			t.Fatalf("Receipt accepted an empty record: %v", err)
		}
		_, generationDir := store.keyToPath(key)
		if err := os.MkdirAll(generationDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(generationDir, "unrelated"), []byte("ignore"), 0o600); err != nil {
			t.Fatal(err)
		}
		if row, err := store.Read(ctx, key); err != nil || row != nil {
			t.Fatalf("unrelated file was treated as a receipt: %+v, %v", row, err)
		}
		row := func(status string) map[string]any {
			return map[string]any{"data": map[string]any{"status": status}}
		}
		if _, err := store.Receipt(ctx, key, row("loaded"), keepReceiptStatus); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Receipt(ctx, key, row("delivered"), keepReceiptStatus); err != nil {
			t.Fatal(err)
		}
		got, err := store.Receipt(ctx, key, row("loaded"), keepReceiptStatus)
		data, ok := got["data"].(map[string]any)
		if err != nil || !ok || data["status"] != "delivered" {
			t.Fatalf("loaded status replaced delivered: %+v, %v", got, err)
		}
		first := filepath.Join(generationDir, SeqStr(1))
		if info, err := os.Stat(first); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != wantMode) {
			t.Fatalf("receipt file mode mismatch: %+v, %v, expected %#o", info, err, wantMode)
		}
		if _, err := os.Stat(filepath.Join(generationDir, SeqStr(3))); !os.IsNotExist(err) {
			t.Fatalf("monotonic no-op wrote a generation: %v", err)
		}
		if keys, err := store.ReceiptKeys(ctx); err != nil || !slices.Equal(keys, []string{key}) {
			t.Fatalf("receipt index = %v, %v", keys, err)
		}
		if err := os.WriteFile(filepath.Join(generationDir, SeqStr(3)), []byte("broken record"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Read(ctx, key); !buserr.HasCode(err, "protocol_invalid") {
			t.Fatalf("read used an older receipt instead of reporting corrupted generation: %v", err)
		}
	}
}

func TestProtocolStoreReportsLayoutErrorsWithoutOverwritingFiles(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	versions := filepath.Join(dir, "versions")
	if err := os.WriteFile(versions, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewFileProtocolStore(dir, false)
	if created, err := store.Create(ctx, "versions."+SeqStr(1), map[string]any{"seq": 1}); created || err == nil {
		t.Fatalf("Create succeeded with blocked layout: %v, %v", created, err)
	}
	raw, err := os.ReadFile(versions)
	if err != nil || string(raw) != "existing" {
		t.Fatalf("Create clobbered layout obstacle: %q, %v", raw, err)
	}
	block := filepath.Join(dir, "receipts")
	if err := os.WriteFile(block, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := "receipts." + receiptSessionHash("fixture-owner") + "." + SeqStr(1)
	if _, err := store.Receipt(ctx, key, map[string]any{"valid": true}, nil); err == nil {
		t.Fatal("Receipt accepted an inaccessible generation directory")
	}
	if _, err := store.ReceiptKeys(ctx); err == nil {
		t.Fatal("ReceiptKeys did not surface a malformed filesystem layout")
	}
}
