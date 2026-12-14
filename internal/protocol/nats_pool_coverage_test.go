package protocol

import (
	"bytes"
	"context"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestProtocolNATSStoreSharesPoolAndRejectsOversizedBrokerRecords(t *testing.T) {
	url, stop := startProtocolTestNats(t)
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := natsutil.NewConnectionPool()
	defer pool.CloseAll()
	cfg := natsutil.ClientConfig{Servers: []string{url}, Bucket: "POOLED_FIXTURE", Provision: true}
	lease, release, err := pool.Acquire(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	store := NewNatsProtocolStore(NatsProtocolStoreOptions{ClientConfig: cfg, Pool: pool})
	key := "versions." + SeqStr(1)
	if ok, err := store.Create(ctx, key, map[string]any{"fixture": true}); err != nil || !ok || pool.ActiveConnections() != 1 {
		t.Fatalf("pool did not share connection: %v, %v, active %d", ok, err, pool.ActiveConnections())
	}
	kv, err := lease.KV(cfg.Bucket, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(key, bytes.Repeat([]byte{' '}, ProtocolRecordLimit+1)); err != nil {
		t.Fatal(err)
	}
	if row, err := store.Read(ctx, key); row != nil || !buserr.HasCode(err, "protocol_too_large") {
		t.Fatalf("oversized broker record = %+v, %v", row, err)
	}
	if err := store.Close(); err != nil || pool.ActiveConnections() != 1 || lease.Conn.IsClosed() {
		t.Fatalf("store closed an outstanding pooled lease: %v", err)
	}
}
