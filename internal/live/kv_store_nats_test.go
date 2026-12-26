package live

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestKVPassStoreWatchRevokesAcrossTwoGateways(t *testing.T) {
	block, _ := startNATS(t)
	cc := natsutil.ClientConfigFromMap(block)
	ctx := t.Context()

	js, err := natsutil.OpenJetStream(ctx, cc, nil)
	if err != nil {
		t.Fatalf("OpenJetStream: %v", err)
	}
	t.Cleanup(js.Close)

	storeA, err := OpenKVPassStore(ctx, js, cc.Namespace, true, nil)
	if err != nil {
		t.Fatalf("OpenKVPassStore A: %v", err)
	}
	storeB, err := OpenKVPassStore(ctx, js, cc.Namespace, true, nil)
	if err != nil {
		t.Fatalf("OpenKVPassStore B: %v", err)
	}
	journalsB, err := OpenKVJournalOpener(ctx, js, cc.Namespace, true)
	if err != nil {
		t.Fatalf("OpenKVJournalOpener B: %v", err)
	}

	home := t.TempDir()
	root := filepath.Join(home, "state")
	cfg := map[string]any{
		"root":      root,
		"routes":    []string{"nats"},
		"directory": block,
		"mailbox":   block,
		"adapters":  map[string]any{"nats": block},
	}
	raw, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(home, "config.json")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	open := bus.OpenOptions{
		CWD:  home,
		Home: home,
		Env: map[string]string{
			"HOME":             home,
			"AGENT_BUS_CONFIG": cfgPath,
			"AGENT_BUS_ROOT":   root,
		},
	}

	gwB := NewGateway(Options{
		Root:       root,
		Open:       open,
		Passes:     storeB,
		Journals:   journalsB,
		CheckEvery: 30 * time.Second, // prove Watch(), not ticker
		Log:        func(line string) { t.Log(line) },
	})
	srvB := httptest.NewServer(gwB)
	t.Cleanup(srvB.Close)

	fixB := &fixture{gateway: gwB, server: srvB, open: open}
	fixB.room(t, "ops", false)

	// Gateway A issues pass into ABLIVE_PASSES_<ns>.
	pass, secret, err := storeA.Create(ctx, PassRequest{
		Agent:    "codex",
		Rooms:    []string{"ops"},
		Lifetime: time.Hour,
	})
	if err != nil {
		t.Fatalf("storeA.Create: %v", err)
	}

	// Agent connects to Gateway B using the pass from Gateway A.
	a := fixB.connect(t, secret, 0)

	// Gateway A revokes pass; Gateway B must disconnect in <500ms.
	start := time.Now()
	if err := storeA.Revoke(ctx, pass.ID); err != nil {
		t.Fatalf("storeA.Revoke: %v", err)
	}

	select {
	case code := <-a.closed:
		elapsed := time.Since(start)
		if code != closeUnauthorized {
			t.Fatalf("closed with %d, want %d", code, closeUnauthorized)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("cross-gateway KV revocation took %v, want < 500ms", elapsed)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Gateway B did not close revoked pass within 1s")
	}
}

func TestKVJournalRecordBatchCASAndPersistence(t *testing.T) {
	block, _ := startNATS(t)
	cc := natsutil.ClientConfigFromMap(block)
	ctx := context.Background()

	js, err := natsutil.OpenJetStream(ctx, cc, nil)
	if err != nil {
		t.Fatalf("OpenJetStream: %v", err)
	}
	t.Cleanup(js.Close)

	opener, err := OpenKVJournalOpener(ctx, js, cc.Namespace, true)
	if err != nil {
		t.Fatalf("OpenKVJournalOpener: %v", err)
	}

	j1, err := opener.OpenJournal(ctx, "0011223344556677")
	if err != nil {
		t.Fatalf("OpenJournal 1: %v", err)
	}
	pos1, err := j1.RecordBatch(ctx, []string{"m1", "m2", "m1", "m3"})
	if err != nil {
		t.Fatalf("RecordBatch 1: %v", err)
	}
	if pos1["m1"] != 1 || pos1["m2"] != 2 || pos1["m3"] != 3 || j1.Latest() != 3 {
		t.Fatalf("unexpected positions: %+v latest=%d", pos1, j1.Latest())
	}
	_ = j1.Close()

	// Reopen from KV and verify persistence + next positions.
	j2, err := opener.OpenJournal(ctx, "0011223344556677")
	if err != nil {
		t.Fatalf("OpenJournal 2: %v", err)
	}
	defer j2.Close()
	if !j2.Delivered("m2") || j2.Delivered("m9") || j2.Latest() != 3 {
		t.Fatalf("reopened KVJournal state mismatch: latest=%d", j2.Latest())
	}
	pos2, err := j2.RecordBatch(ctx, []string{"m2", "m4"})
	if err != nil {
		t.Fatalf("RecordBatch 2: %v", err)
	}
	if pos2["m2"] != 2 || pos2["m4"] != 4 || j2.Latest() != 4 {
		t.Fatalf("unexpected positions after reopen: %+v latest=%d", pos2, j2.Latest())
	}
}
