package identity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestFileDirectoryRejectsCorruptLatestGeneration(t *testing.T) {
	root := filepath.Join(t.TempDir(), "directory")
	dir := NewFileDirectory(root)
	ctx := t.Context()
	const key = "sessions.fixture"
	for _, value := range []string{"first", "second"} {
		if _, err := dir.Change(ctx, key, func(_ map[string]any) (map[string]any, any, error) {
			return map[string]any{"value": value}, nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	keyDir := filepath.Join(root, key)
	for name, data := range map[string]string{
		"readme": "not a generation", "9.json": "not a padded generation",
		"invalidrevisionx.json": "not a numeric generation",
	} {
		if err := os.WriteFile(filepath.Join(keyDir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := dir.Read(ctx, key); err != nil || got["value"] != "second" || dir.Type() != "filesystem" {
		t.Fatalf("unexpected latest generation: %v, %v", got, err)
	}
	abort := errors.New("fixture aborted")
	if _, err := dir.Change(ctx, key, func(old map[string]any) (map[string]any, any, error) {
		old["value"] = "uncommitted"
		return old, nil, abort
	}); !errors.Is(err, abort) {
		t.Fatalf("CAS callback was not allowed to abort: %v", err)
	}
	if got, err := dir.Read(ctx, key); err != nil || got["value"] != "second" {
		t.Fatalf("aborted callback mutated committed generation: %v, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "0000000000000003.json"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := dir.Read(ctx, key); err == nil || got != nil {
		t.Fatalf("single read silently fell back to stale identity: %v, %v", got, err)
	}
	if got, err := dir.List(ctx, "sessions."); err != nil || len(got) != 0 {
		t.Fatalf("corrupt identity remained visible in directory listing: %v, %v", got, err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPooledIdentityDirectoryReleasesFailedAndSuccessfulOpens(t *testing.T) {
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
	pool := natsutil.NewConnectionPool()
	t.Cleanup(pool.CloseAll)
	cfg := natsutil.ClientConfig{
		Servers: []string{server.ClientURL()}, Namespace: "fixture", Bucket: "IDENTITY_TEST",
	}
	if value, err := OpenNatsDirectoryWithPool(ctx, pool, cfg, nil); value != nil || !buserr.HasCode(err, "identity_unavailable") {
		t.Fatalf("unexpected unprovisioned directory: %v, %v", value, err)
	}
	if pool.ActiveConnections() != 0 {
		t.Fatal("failed bucket lookup leaked a connection")
	}
	cfg.Provision = true
	first, err := OpenNatsDirectoryWithPool(ctx, pool, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Provision = false
	second, err := OpenNatsDirectoryWithPool(ctx, pool, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pool.ActiveConnections() != 1 {
		t.Fatal("same trusted broker did not share a connection")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if pool.ActiveConnections() != 1 {
		t.Fatal("closing one consumer disrupted the other")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := second.Change(cancelled, "sessions.fixture", func(map[string]any) (map[string]any, any, error) {
		t.Error("cancelled write ran callback")
		return nil, nil, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled update: %v", err)
	}
	if err := second.Close(); err != nil || pool.ActiveConnections() != 0 {
		t.Fatalf("last consumer did not release the connection: %v", err)
	}
}
