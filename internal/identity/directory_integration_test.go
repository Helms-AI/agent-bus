package identity

import (
	"errors"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestJetStreamIdentityDirectorySharesCommittedRows(t *testing.T) {
	ctx := t.Context()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("test broker failed to start")
	}

	cfg := natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "fixture"}
	if directory, err := OpenNatsDirectory(ctx, cfg, nil); directory != nil || !buserr.HasCode(err, "identity_unavailable") {
		t.Fatalf("unprovisioned bucket: %v, %v", directory, err)
	}

	cfg.Provision = true
	writer, err := OpenNatsDirectory(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if writer.Type() != "nats" {
		t.Fatalf("unexpected directory type %q", writer.Type())
	}
	cfg.Provision = false
	reader, err := OpenNatsDirectory(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })

	const key = "sessions.fixture"
	if existing, err := reader.Read(ctx, key); err != nil || existing != nil {
		t.Fatalf("missing session has a row: %v, %v", existing, err)
	}
	res, err := writer.Change(ctx, key, func(old map[string]any) (map[string]any, any, error) {
		if old != nil {
			return nil, nil, errors.New("unexpected existing identity")
		}
		return map[string]any{"address": "fixture"}, "created", nil
	})
	if err != nil || res != "created" {
		t.Fatalf("write: %v, %v", res, err)
	}
	if rows, err := reader.List(ctx, "sessions."); err != nil || len(rows) != 1 || rows[key]["address"] != "fixture" {
		t.Fatalf("list: %v, %v", rows, err)
	}
	if rows, err := reader.List(ctx, "other."); err != nil || len(rows) != 0 {
		t.Fatalf("unrelated rows: %v, %v", rows, err)
	}

	expected := buserr.New("conflict", "fixture revision mismatch")
	if _, err := writer.Change(ctx, key, func(map[string]any) (map[string]any, any, error) {
		return nil, nil, expected
	}); !buserr.HasCode(err, "conflict") {
		t.Fatalf("callback failure lost its error code: %v", err)
	}
	res, err = writer.Change(ctx, key, func(old map[string]any) (map[string]any, any, error) {
		return nil, old["address"], nil
	})
	if err != nil || res != "fixture" {
		t.Fatalf("read-only change: %v, %v", res, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if row, err := reader.Read(ctx, key); err != nil || row["address"] != "fixture" {
		t.Fatalf("another handle did not retain committed row: %v, %v", row, err)
	}
	if _, err := writer.Read(ctx, key); !buserr.HasCode(err, "identity_unavailable") {
		t.Fatalf("read on released connection: %v", err)
	}
	if _, err := writer.List(ctx, "sessions."); !buserr.HasCode(err, "identity_unavailable") {
		t.Fatalf("list on released connection: %v", err)
	}
}
