package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/ryanhelms/agent-bus/internal/authority"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/state"
)

func startBusPoolTestNats(t *testing.T) (*natsserver.Server, string) {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		ns.Shutdown()
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(ns.Shutdown)
	return ns, ns.ClientURL()
}

type countingRecordSink struct {
	inner     state.RecordSinkSPI
	listCalls atomic.Int32
}

func (c *countingRecordSink) Write(ctx context.Context, env *envelope.Envelope) (map[string]any, error) {
	return c.inner.Write(ctx, env)
}
func (c *countingRecordSink) Get(ctx context.Context, id string) (map[string]any, error) {
	return c.inner.Get(ctx, id)
}
func (c *countingRecordSink) List(ctx context.Context, status ...string) ([]map[string]any, error) {
	c.listCalls.Add(1)
	return c.inner.List(ctx, status...)
}
func (c *countingRecordSink) Claim(ctx context.Context, limit ...int) ([]map[string]any, error) {
	return c.inner.Claim(ctx, limit...)
}
func (c *countingRecordSink) Next(ctx context.Context) (*state.NextRecordItem, error) {
	return c.inner.Next(ctx)
}
func (c *countingRecordSink) Done(ctx context.Context, id string, meta map[string]any) (map[string]any, error) {
	return c.inner.Done(ctx, id, meta)
}
func (c *countingRecordSink) Fail(ctx context.Context, id, reason string, lease ...string) (map[string]any, error) {
	return c.inner.Fail(ctx, id, reason, lease...)
}
func (c *countingRecordSink) Skip(ctx context.Context, id, reason string, lease ...string) (map[string]any, error) {
	return c.inner.Skip(ctx, id, reason, lease...)
}

type countingPauseState struct {
	state.Store
	isPausedCalls   atomic.Int32
	pausedListCalls atomic.Int32
}

func (c *countingPauseState) IsPaused(ctx context.Context, adapter string) (bool, error) {
	c.isPausedCalls.Add(1)
	return c.Store.IsPaused(ctx, adapter)
}

func (c *countingPauseState) PausedList(ctx context.Context) (map[string]string, error) {
	c.pausedListCalls.Add(1)
	return c.Store.PausedList(ctx)
}

func TestOpenSharesSinglePooledNatsConnectionAcrossSubsystems(t *testing.T) {
	ns, natsURL := startBusPoolTestNats(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	authCfg := natsutil.ClientConfig{Servers: []string{natsURL}, Namespace: "pooltest", Provision: true}
	authJS, err := natsutil.OpenJetStream(ctx, authCfg, nil)
	if err != nil {
		t.Fatalf("OpenJetStream(authority): %v", err)
	}
	defer authJS.Close()
	authDir, err := identity.OpenNatsDirectory(ctx, authCfg, nil)
	if err != nil {
		t.Fatalf("OpenNatsDirectory(authority): %v", err)
	}
	defer func() { _ = authDir.Close() }()

	readyCh := make(chan struct{}, 1)
	auth, err := authority.New(authJS, authority.Options{
		Client:    authCfg,
		Provision: true,
		Directory: authDir,
		OnReady:   func() { select { case readyCh <- struct{}{}: default: } },
	})
	if err != nil {
		t.Fatalf("authority.New: %v", err)
	}
	defer auth.Close()
	if err := auth.Setup(ctx, true); err != nil {
		t.Fatalf("authority.Setup: %v", err)
	}
	authCtx, authCancel := context.WithCancel(ctx)
	defer authCancel()
	go func() { _ = auth.Serve(authCtx) }()
	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}

	// Baseline client count held by the authority itself.
	baselineClients := ns.NumClients()

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(root, 0o700)

	natsBlock := map[string]any{
		"type":      "nats",
		"servers":   []string{natsURL},
		"namespace": "pooltest",
		"provision": true,
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"agent":     "agent-pool",
		"root":      root,
		"routes":    []string{"nats"},
		"directory": natsBlock,
		"mailbox":   natsBlock,
		"adapters":  map[string]any{"nats": natsBlock},
		"protocol": map[string]any{
			"registry": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"bucket":    "AGENT_BUS_PROTOCOL_POOLTEST",
				"provision": true,
			},
		},
	})
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":     cfgPath,
		"AGENT_BUS_ROOT":       root,
		"AGENT_BUS_AGENT":      "agent-pool",
		"AGENT_BUS_HOST":       "cli",
		"AGENT_BUS_SESSION_ID": "pool-session-1",
	}

	bc, err := Open(ctx, OpenOptions{CWD: repo, Env: env, NeedProtocol: true})
	if err != nil {
		t.Fatalf("bus.Open: %v", err)
	}

	// Trigger all 4 NATS subsystems: Directory, Mailbox/Records, NatsAdapter (ListRooms), Protocol (ActiveWireCodec).
	if _, err := BuildStatus(ctx, bc); err != nil {
		_ = bc.Close()
		t.Fatalf("BuildStatus: %v", err)
	}

	addedClients := ns.NumClients() - baselineClients
	if addedClients != 1 {
		_ = bc.Close()
		t.Fatalf("expected bus.Open + BuildStatus to open exactly 1 shared NATS connection, got %d new connections (total=%d, baseline=%d)", addedClients, ns.NumClients(), baselineClients)
	}

	if err := bc.Close(); err != nil {
		t.Fatalf("bc.Close: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for ns.NumClients() > baselineClients && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ns.NumClients() != baselineClients {
		t.Fatalf("expected NATS connections to return to baseline %d after bc.Close(), still have %d", baselineClients, ns.NumClients())
	}
}

func TestBuildStatusSingleRecordsScanAndNoDuplicateIsPaused(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(repo, 0o755)
	writeLocalBusConfig(t, cfgPath, root, "agent-scan")

	env := map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":     cfgPath,
		"AGENT_BUS_ROOT":       root,
		"AGENT_BUS_AGENT":      "agent-scan",
		"AGENT_BUS_HOST":       "cli",
		"AGENT_BUS_SESSION_ID": "scan-session",
	}

	bc, err := Open(ctx, OpenOptions{CWD: repo, Env: env})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = bc.Close() }()

	e1, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "agent-other", To: "agent-scan", Marker: "HANDOFF", Subject: "queue item one", Body: "pending queue item one",
	})
	if err != nil {
		t.Fatalf("CreateEnvelope e1: %v", err)
	}
	e2, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "agent-other", To: "agent-scan", Marker: "HANDOFF", Subject: "queue item two", Body: "claimed queue item two",
	})
	if err != nil {
		t.Fatalf("CreateEnvelope e2: %v", err)
	}
	if _, err := bc.Sink.Write(ctx, e1); err != nil {
		t.Fatal(err)
	}
	if _, err := bc.Sink.Write(ctx, e2); err != nil {
		t.Fatal(err)
	}
	if _, err := bc.Sink.Claim(ctx, 1); err != nil {
		t.Fatal(err)
	}

	cSink := &countingRecordSink{inner: bc.Sink}
	cState := &countingPauseState{Store: bc.State}
	bc.Sink = cSink
	bc.State = cState

	st, err := BuildStatus(ctx, bc)
	if err != nil {
		t.Fatalf("BuildStatus: %v", err)
	}

	if got := cSink.listCalls.Load(); got != 1 {
		t.Fatalf("expected BuildStatus to call Sink.List exactly once, got %d", got)
	}
	if got := cState.pausedListCalls.Load(); got != 1 {
		t.Fatalf("expected BuildStatus to call State.PausedList exactly once, got %d", got)
	}
	if got := cState.isPausedCalls.Load(); got != 0 {
		t.Fatalf("expected BuildStatus to avoid duplicate State.IsPaused calls when PausedList succeeds, got %d", got)
	}

	recMap, _ := st["records"].(map[string]any)
	if recMap["pending"] != 1 || recMap["claimed"] != 1 || recMap["done"] != 0 || recMap["failed"] != 0 {
		t.Fatalf("unexpected records counts: %#v", recMap)
	}
	transport, err := BuildStatus(ctx, bc, StatusOptions{TransportOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if cSink.listCalls.Load() != 1 || cState.pausedListCalls.Load() != 2 || transport["agent"] != st["agent"] {
		t.Fatal("transport status must check pause state and identity without listing records")
	}
	for _, key := range []string{"extensions", "records", "rooms", "service", "active_wire_codec"} {
		if _, present := transport[key]; present {
			t.Fatalf("transport status performed the optional %s probe", key)
		}
	}
}
