package extensions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func startSupervisorTestNats(t *testing.T) (*natsserver.Server, *natsutil.JSClient) {
	t.Helper()
	nsrv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go nsrv.Start()
	if !nsrv.ReadyForConnections(10 * time.Second) {
		t.Fatal("test nats not ready")
	}
	t.Cleanup(func() { nsrv.Shutdown() })

	js, err := natsutil.OpenJetStream(context.Background(), natsutil.ClientConfig{
		Servers:   []string{nsrv.ClientURL()},
		Namespace: "suptest",
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { js.Close() })
	return nsrv, js
}

const supervisorHealthyWorker = `
import readline from "node:readline";
console.error("worker boot ok; leak_check=" + "ghp" + "_" + "1234567890abcdefghijklmnopqrstuvwxyz1234");
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { replicate: true, ingest: true, rooms: true, tap: true } } }) + "\n");
  } else if (req.method === "health") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true, worker: "sup-v1" } }) + "\n");
  } else if (req.method === "shutdown") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
    process.exit(0);
  } else {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
  }
});
`

const supervisorCrashingWorker = `
console.error("fatal crash trigger");
process.exit(2);
`

func TestExtensionSupervisorHotInstallUpgradeRollbackLogsAndControlBus(t *testing.T) {
	if _, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	nsrv, js := startSupervisorTestNats(t)
	stateDir := t.TempDir()

	sup, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:       "sup-alpha",
		JS:                 js,
		NatsConfig:         natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:           stateDir,
		Logf:               t.Logf,
		LeaseTTL:           4 * time.Second,
		LeaseRenewInterval: 1 * time.Second,
		ReconcileInterval: 500 * time.Millisecond,
		BackoffBase:       100 * time.Millisecond,
		BackoffMax:        300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExtensionSupervisor: %v", err)
	}
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("sup.Start: %v", err)
	}
	defer func() { _ = sup.Close(context.Background()) }()

	// 1. Hot-install v0.1.0 while supervisor is already running (zero server restart!).
	store, err := NewNatsPackageStoreWithClient(js, "suptest")
	if err != nil {
		t.Fatal(err)
	}
	pm := &PackageManager{Store: store, StateDir: t.TempDir()}

	srvV1 := startMockExtensionReleaseServer(t, "example/sup-ext", "v0.1.0", "0.1.0", "sup-bridge", []byte(supervisorHealthyWorker), false)
	defer srvV1.Close()
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/sup-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatalf("Install v0.1.0: %v", err)
	}

	waitUntil(t, 4*time.Second, func() bool {
		nodes, states, err := ListSupervisorSnapshots(ctx, js, "suptest")
		if err != nil || len(nodes) == 0 {
			return false
		}
		st, ok := states["sup-bridge"]
		return ok && st.FSMState == FSMReady && st.Version == "0.1.0" && st.PID > 0
	}, "hot-installed sup-bridge reaching FSMReady")

	// 2. Control Bus RPC: logs must return scrubbed stderr (zero raw GitHub token leak!).
	logsRes, err := ControlExtension(ctx, js, "suptest", "sup-bridge", "logs", map[string]any{"lines": 20})
	if err != nil || logsRes["ok"] != true {
		t.Fatalf("ControlExtension logs failed: res=%+v err=%v", logsRes, err)
	}
	rawLines, _ := logsRes["lines"].([]any)
	joined := ""
	for _, l := range rawLines {
		joined += l.(string) + "\n"
	}
	if !strings.Contains(joined, "worker boot ok") {
		t.Fatalf("expected stderr line captured in logs RPC, got %q", joined)
	}
	if strings.Contains(joined, "ghp"+"_1234567890") {
		t.Fatalf("expected secret token scrubbed in stderr ring buffer, got %q", joined)
	}

	// 3. Hot config update (UpdateConfig) + Blue/Green Upgrade v0.1.0 -> v0.2.0!
	if _, err := pm.UpdateConfig(ctx, "sup-bridge", UpdateConfigOptions{
		Mode:       ModeTap,
		Rooms:      []string{"ops-*"},
		SetRooms:   true,
		Markers:    []string{"DECISION"},
		SetMarkers: true,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["sup-bridge"]
		return st.FSMState == FSMReady && st.Mode == ModeTap && len(st.Rooms) == 1 && st.Rooms[0] == "ops-*"
	}, "hot config update reflected in ABEXT_STATE")

	// 4. Blue/Green upgrade to broken v0.2.0 must rollback and retain running worker in FSMDegraded!
	srvBad := startMockExtensionReleaseServer(t, "example/sup-ext", "v0.2.0", "0.2.0", "sup-bridge", []byte(supervisorCrashingWorker), false)
	defer srvBad.Close()
	if _, err := pm.Upgrade(ctx, "sup-bridge@v0.2.0", InstallPackageOptions{
		APIBaseURL: srvBad.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatalf("Upgrade to crashing v0.2.0: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["sup-bridge"]
		return st.FSMState == FSMDegraded && strings.Contains(st.LastError, "upgrade rollback") && st.PID > 0
	}, "blue/green rollback keeping healthy worker alive on broken upgrade")

	// 5. Hot uninstall stops worker and removes state cleanly.
	if _, err := pm.Uninstall(ctx, "sup-bridge", true); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		_, exists := states["sup-bridge"]
		return !exists
	}, "hot uninstall removing worker state")
}

func TestExtensionSupervisorQuarantineAndDistributedLeaseFailover(t *testing.T) {
	if _, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	nsrv, js := startSupervisorTestNats(t)
	store, err := NewNatsPackageStoreWithClient(js, "suptest")
	if err != nil {
		t.Fatal(err)
	}
	pm := &PackageManager{Store: store, StateDir: t.TempDir()}

	// 1. Seed a crashing extension with max_restarts_per_minute=2 so it quarantines quickly!
	srvCrash := startMockExtensionReleaseServer(t, "example/crash-ext", "v0.1.0", "0.1.0", "crash-bridge", []byte(supervisorCrashingWorker), false)
	defer srvCrash.Close()
	resCrash, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/crash-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvCrash.URL,
		AllowHTTP:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resCrash.Record.Manifest.Supervision = &ExtensionSupervisionSpec{
		RestartPolicy:        "permanent",
		MaxRestartsPerMinute: 2,
	}
	if _, err := store.UpdateRecord(ctx, resCrash.Record); err != nil {
		t.Fatal(err)
	}

	// Also install a healthy extension to verify competing-supervisor lease exclusion + failover!
	srvGood := startMockExtensionReleaseServer(t, "example/ha-ext", "v0.1.0", "0.1.0", "ha-bridge", []byte(supervisorHealthyWorker), false)
	defer srvGood.Close()
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/ha-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvGood.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatal(err)
	}

	jsA, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer jsA.Close()
	jsB, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer jsB.Close()

	supA, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:       "sup-node-a",
		JS:                 jsA,
		NatsConfig:         natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:           filepath.Join(t.TempDir(), "a"),
		LeaseTTL:           2 * time.Second,
		LeaseRenewInterval: 500 * time.Millisecond,
		ReconcileInterval:  300 * time.Millisecond,
		BackoffBase:        80 * time.Millisecond,
		BackoffMax:         150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := supA.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// Wait for crash-bridge to hit QUARANTINED and ha-bridge to be READY on sup-node-a!
	waitUntil(t, 10*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		c := states["crash-bridge"]
		h := states["ha-bridge"]
		return c.FSMState == FSMQuarantined && h.FSMState == FSMReady && h.SupervisorID == "sup-node-a"
	}, "crash-bridge quarantined & ha-bridge owned by sup-node-a")

	// Start competing Supervisor B -> must NOT steal ha-bridge while Supervisor A is alive!
	supB, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:       "sup-node-b",
		JS:                 jsB,
		NatsConfig:         natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:           filepath.Join(t.TempDir(), "b"),
		LeaseTTL:           2 * time.Second,
		LeaseRenewInterval: 500 * time.Millisecond,
		ReconcileInterval:  300 * time.Millisecond,
		BackoffBase:        80 * time.Millisecond,
		BackoffMax:         150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := supB.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = supB.Close(context.Background()) }()

	time.Sleep(600 * time.Millisecond)
	_, statesBefore, _ := ListSupervisorSnapshots(ctx, js, "suptest")
	if statesBefore["ha-bridge"].SupervisorID != "sup-node-a" {
		t.Fatalf("expected sup-node-a to keep lease while alive, got %+v", statesBefore["ha-bridge"])
	}

	// Shut down Supervisor A cleanly -> Supervisor B must acquire the lease and bring ha-bridge READY!
	_ = supA.Close(context.Background())
	waitUntil(t, 10*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		h := states["ha-bridge"]
		return h.FSMState == FSMReady && h.SupervisorID == "sup-node-b" && h.PID > 0
	}, "sup-node-b taking over ha-bridge lease after sup-node-a exit")

	// Verify Control Bus unquarantine RPC clears quarantine cleanly after fixing crash-bridge!
	srvFixed := startMockExtensionReleaseServer(t, "example/crash-ext", "v0.2.0", "0.2.0", "crash-bridge", []byte(supervisorHealthyWorker), false)
	defer srvFixed.Close()
	if _, err := pm.Upgrade(ctx, "crash-bridge@v0.2.0", InstallPackageOptions{
		APIBaseURL: srvFixed.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatal(err)
	}
	unqRes, err := ControlExtension(ctx, js, "suptest", "crash-bridge", "unquarantine", nil)
	if err != nil || unqRes["ok"] != true {
		t.Fatalf("unquarantine RPC failed: res=%+v err=%v", unqRes, err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		return states["crash-bridge"].FSMState == FSMReady
	}, "crash-bridge recovering to FSMReady after unquarantine")

	_ = os.DevNull
}

func TestValidateExtensionManifestSupervisionPolicyNormalizationAndErrors(t *testing.T) {
	base := func(rp, netMode string) ExtensionManifest {
		return ExtensionManifest{
			SchemaVersion:   2,
			Name:            "norm-ext",
			Version:         "0.1.0",
			ProtocolVersion: SubprocessProtocolVersion,
			Repository:      "example/norm-ext",
			ReleaseTag:      "v0.1.0",
			Type:            "subprocess",
			DefaultMode:     ModeTap,
			Runtime: ExtensionRuntimeSpec{
				Kind:       "subprocess",
				Command:    "node",
				Entrypoint: "scripts/worker.mjs",
			},
			Supervision: &ExtensionSupervisionSpec{
				RestartPolicy: rp,
				Network:       netMode,
			},
			Artifact: ExtensionArtifactSpec{
				Filename:         "norm-ext-v0.1.0.tar.gz",
				SHA256:           strings.Repeat("a", 64),
				EntrypointSHA256: strings.Repeat("b", 64),
			},
		}
	}

	// "on-failure" normalizes cleanly to "transient".
	m := base("on-failure", "default")
	if err := ValidateExtensionManifest(&m); err != nil {
		t.Fatalf("expected restart_policy=on-failure to normalize cleanly, got %v", err)
	}
	if m.Supervision.RestartPolicy != "transient" {
		t.Fatalf("expected normalized restart_policy=transient, got %q", m.Supervision.RestartPolicy)
	}

	// Invalid restart_policy error must clearly list expected values.
	badRP := base("bogus", "default")
	err := ValidateExtensionManifest(&badRP)
	if err == nil || !strings.Contains(err.Error(), "permanent") || !strings.Contains(err.Error(), "transient") || !strings.Contains(err.Error(), "never") {
		t.Fatalf("expected invalid restart_policy error to list valid options, got %v", err)
	}

	// Invalid network error must clearly list expected values.
	badNet := base("permanent", "bridge-all")
	err = ValidateExtensionManifest(&badNet)
	if err == nil || !strings.Contains(err.Error(), "default") || !strings.Contains(err.Error(), "none") {
		t.Fatalf("expected invalid supervision.network error to list valid options, got %v", err)
	}
}

func TestExtensionSupervisorStartFailureCleanupAllowsRetryAndClose(t *testing.T) {
	ctx := context.Background()
	nsrv, js := startSupervisorTestNats(t)

	sup, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID: "sup-start-retry",
		JS:           js,
		NatsConfig:   natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:     t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewExtensionSupervisor: %v", err)
	}

	// Force Subscribe failure by closing the underlying NATS connection before Start.
	js.Conn.Close()
	if err := sup.Start(ctx); err == nil {
		t.Fatal("expected sup.Start to fail on closed NATS connection")
	}

	// Close() must return immediately (not hang 5s waiting on an unclosed doneCh).
	closeDone := make(chan struct{})
	go func() {
		_ = sup.Close(ctx)
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("sup.Close hung after failed Start")
	}

	// Reattach a fresh JSClient and verify retry of Start succeeds cleanly!
	js2, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{nsrv.ClientURL()},
		Namespace: "suptest",
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js2.Close()
	sup.js = js2
	pkgStore2, err := NewNatsPackageStoreWithClient(js2, "suptest")
	if err != nil {
		t.Fatal(err)
	}
	sup.pkgStore = pkgStore2

	if err := sup.Start(ctx); err != nil {
		t.Fatalf("retry sup.Start after failure failed: %v", err)
	}
	if err := sup.Close(ctx); err != nil {
		t.Fatalf("sup.Close after successful retry failed: %v", err)
	}
}

func TestExtensionSupervisorRestartUsesLongLivedContextAndNotFoundOnUninstalled(t *testing.T) {
	if _, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	nsrv, js := startSupervisorTestNats(t)
	stateDir := t.TempDir()

	sup, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:       "sup-restart-ctx",
		JS:                 js,
		NatsConfig:         natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:           stateDir,
		Logf:               t.Logf,
		LeaseTTL:           4 * time.Second,
		LeaseRenewInterval: 1 * time.Second,
		ReconcileInterval:  10 * time.Second, // long reconcile interval so crash recovery MUST come from watchWorkerExit + backoff timer!
		BackoffBase:        80 * time.Millisecond,
		BackoffMax:         160 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close(context.Background()) }()

	store, err := NewNatsPackageStoreWithClient(js, "suptest")
	if err != nil {
		t.Fatal(err)
	}
	pm := &PackageManager{Store: store, StateDir: stateDir}

	srvV1 := startMockExtensionReleaseServer(t, "example/ctx-ext", "v0.1.0", "0.1.0", "ctx-bridge", []byte(supervisorHealthyWorker), false)
	defer srvV1.Close()
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/ctx-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatal(err)
	}

	var pid1 int
	waitUntil(t, 4*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["ctx-bridge"]
		if st.FSMState == FSMReady && st.PID > 0 {
			pid1 = st.PID
			return true
		}
		return false
	}, "initial ctx-bridge ready")

	// Restart via Control Bus RPC.
	restartRes, err := ControlExtension(ctx, js, "suptest", "ctx-bridge", "restart", nil)
	if err != nil || restartRes["ok"] != true {
		t.Fatalf("ControlExtension restart failed: res=%+v err=%v", restartRes, err)
	}
	var pid2 int
	waitUntil(t, 4*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["ctx-bridge"]
		if st.FSMState == FSMReady && st.PID > 0 && st.PID != pid1 {
			pid2 = st.PID
			return true
		}
		return false
	}, "restarted ctx-bridge ready with new PID")

	// Kill the restarted worker process AFTER the restart RPC has returned (its ephemeral RPC ctx is canceled!).
	// Because watchWorkerExit + backoff timer MUST use s.runCtx (NOT the canceled RPC ctx),
	// supervisor must detect the crash and automatically recover with a third PID well before ReconcileInterval (10s)!
	proc, err := os.FindProcess(pid2)
	if err != nil {
		t.Fatalf("FindProcess(%d): %v", pid2, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill(%d): %v", pid2, err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["ctx-bridge"]
		return st.FSMState == FSMReady && st.PID > 0 && st.PID != pid2 && st.RestartsTotal >= 1
	}, "watchWorkerExit + backoff timer recovering killed post-restart worker via long-lived runCtx")

	// Purge from registry directly without waiting for reconcile, then send restart RPC:
	// MUST return ok=false / code=not_found instead of resurrecting stale w.record!
	regKV, err := js.KV(sup.buckets.Registry, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := regKV.Purge("ctx-bridge"); err != nil {
		t.Fatal(err)
	}
	// Trigger restart RPC immediately (even if watcher runs concurrently, either worker is gone or restart sees nil record).
	// To test deterministically against a present worker map entry, invoke against a separate supervisor with stopped watcher.
	sup2, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:      "sup-uninst-check",
		JS:                js,
		NatsConfig:        natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:          t.TempDir(),
		ReconcileInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sup.Close(context.Background())
	if err := sup2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup2.Close(context.Background()) }()

	// Seed a stale worker in sup2.workers whose registry key does NOT exist!
	sup2.mu.Lock()
	sup2.workers["ghost-ext"] = &managedWorker{
		name:     "ghost-ext",
		fsmState: FSMStopped,
		record: &InstalledExtensionRecord{
			Name:    "ghost-ext",
			Version: "0.1.0",
			Enabled: true,
		},
	}
	sup2.mu.Unlock()

	for _, op := range []string{"restart", "unquarantine"} {
		// Re-seed if previous op cleaned it up.
		sup2.mu.Lock()
		sup2.workers["ghost-ext"] = &managedWorker{
			name:     "ghost-ext",
			fsmState: FSMQuarantined,
			record: &InstalledExtensionRecord{
				Name:    "ghost-ext",
				Version: "0.1.0",
				Enabled: true,
			},
		}
		sup2.mu.Unlock()

		res, err := ControlExtension(ctx, js, "suptest", "ghost-ext", op, nil)
		if err != nil {
			t.Fatalf("ControlExtension(%s) on uninstalled ghost-ext failed: %v", op, err)
		}
		if res["ok"] != false || res["code"] != "not_found" {
			t.Fatalf("expected ok=false code=not_found for %s on uninstalled extension, got %+v", op, res)
		}
	}
	// A worker that the background reconcile removed first must get the same answer, not silence until the timeout.
	for _, op := range []string{"restart", "unquarantine"} {
		askCtx, askCancel := context.WithTimeout(ctx, 3*time.Second)
		res, err := ControlExtension(askCtx, js, "suptest", "gone-ext", op, nil)
		askCancel()
		if err != nil || res["ok"] != false || res["code"] != "not_found" {
			t.Fatalf("%s on an extension without a worker or a record: res=%+v err=%v", op, res, err)
		}
	}
}

func TestExtensionSupervisorBlueGreenRollbackFidelityAndProbeHealth(t *testing.T) {
	if _, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	nsrv, js := startSupervisorTestNats(t)
	stateDir := t.TempDir()

	sup, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:       "sup-rollback",
		JS:                 js,
		NatsConfig:         natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:           stateDir,
		Logf:               t.Logf,
		LeaseTTL:           4 * time.Second,
		LeaseRenewInterval: 1 * time.Second,
		ReconcileInterval:  400 * time.Millisecond,
		HealthInterval:     150 * time.Millisecond,
		BackoffBase:        80 * time.Millisecond,
		BackoffMax:         160 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close(context.Background()) }()

	store, err := NewNatsPackageStoreWithClient(js, "suptest")
	if err != nil {
		t.Fatal(err)
	}
	// Share the SAME stateDir with PackageManager to verify upgrade does not delete v1 dir under live worker!
	pm := &PackageManager{Store: store, StateDir: stateDir}

	srvV1 := startMockExtensionReleaseServer(t, "example/rb-ext", "v0.1.0", "0.1.0", "rb-bridge", []byte(supervisorHealthyWorker), false)
	defer srvV1.Close()
	resV1, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/rb-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var pidV1 int
	waitUntil(t, 4*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["rb-bridge"]
		if st.FSMState == FSMReady && st.Version == "0.1.0" && st.PID > 0 {
			pidV1 = st.PID
			return true
		}
		return false
	}, "v0.1.0 rb-bridge ready")

	// Upgrade to broken v0.2.0: must roll back and retain v0.1.0!
	srvBad := startMockExtensionReleaseServer(t, "example/rb-ext", "v0.2.0", "0.2.0", "rb-bridge", []byte(supervisorCrashingWorker), false)
	defer srvBad.Close()
	if _, err := pm.Upgrade(ctx, "rb-bridge@v0.2.0", InstallPackageOptions{
		APIBaseURL: srvBad.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 6*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["rb-bridge"]
		return st.FSMState == FSMDegraded && strings.Contains(st.LastError, "upgrade rollback") && st.PID == pidV1
	}, "blue/green rollback retaining v0.1.0 worker")

	// Verify w.record stayed on v0.1.0 (NOT overwritten to broken 0.2.0!) and v1 dir still exists.
	_, statesAfterRB, _ := ListSupervisorSnapshots(ctx, js, "suptest")
	if statesAfterRB["rb-bridge"].Version != "0.1.0" {
		t.Fatalf("expected rolled-back worker Version to remain 0.1.0, got %q", statesAfterRB["rb-bridge"].Version)
	}
	if _, err := os.Stat(resV1.InstallDir); err != nil {
		t.Fatalf("expected v0.1.0 install dir preserved during rollback, got %v", err)
	}

	// Run multiple health probes against healthy v0.1.0: MUST NOT clear FSMDegraded or wipe LastError!
	time.Sleep(250 * time.Millisecond)
	sup.probeHealth(ctx)
	_, statesAfterProbe, _ := ListSupervisorSnapshots(ctx, js, "suptest")
	stProbe := statesAfterProbe["rb-bridge"]
	if stProbe.FSMState != FSMDegraded || !strings.Contains(stProbe.LastError, "upgrade rollback") {
		t.Fatalf("probeHealth silently cleared blue/green rollback degraded state! got state=%s err=%q", stProbe.FSMState, stProbe.LastError)
	}
	if stProbe.Version != "0.1.0" || stProbe.PID != pidV1 {
		t.Fatalf("expected v0.1.0 pid=%d still running after probeHealth, got ver=%q pid=%d", pidV1, stProbe.Version, stProbe.PID)
	}

	// Upgrade to fixed healthy v0.3.0: must swap cleanly to FSMReady, clear LastError, and prune old v0.1.0 dir!
	srvV3 := startMockExtensionReleaseServer(t, "example/rb-ext", "v0.3.0", "0.3.0", "rb-bridge", []byte(supervisorHealthyWorker+"\n// v3\n"), false)
	defer srvV3.Close()
	if _, err := pm.Upgrade(ctx, "rb-bridge@v0.3.0", InstallPackageOptions{
		APIBaseURL: srvV3.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 6*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["rb-bridge"]
		return st.FSMState == FSMReady && st.Version == "0.3.0" && st.LastError == "" && st.PID > 0 && st.PID != pidV1
	}, "v0.3.0 upgrade clearing rollback degraded state")
	if _, err := os.Stat(resV1.InstallDir); !os.IsNotExist(err) {
		t.Fatalf("expected superseded v0.1.0 install dir cleaned up after v0.3.0 cutover, stat err=%v", err)
	}
}

func TestExtensionSupervisorDrainNoLeaseResurrectionAndStateRedaction(t *testing.T) {
	if _, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	nsrv, js := startSupervisorTestNats(t)
	stateDir := t.TempDir()

	sup, err := NewExtensionSupervisor(ctx, SupervisorOptions{
		SupervisorID:       "sup-drain-redact",
		JS:                 js,
		NatsConfig:         natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "suptest", Provision: true},
		StateDir:           stateDir,
		Logf:               t.Logf,
		LeaseTTL:           4 * time.Second,
		LeaseRenewInterval: 250 * time.Millisecond,
		ReconcileInterval:  10 * time.Second,
		BackoffBase:        80 * time.Millisecond,
		BackoffMax:         160 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close(context.Background()) }()

	store, err := NewNatsPackageStoreWithClient(js, "suptest")
	if err != nil {
		t.Fatal(err)
	}
	pm := &PackageManager{Store: store, StateDir: stateDir}

	leakyHealthWorker := `
import readline from "node:readline";
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { replicate: true, ingest: true, rooms: true, tap: true } } }) + "\n");
  } else if (req.method === "health") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true, credentials: "raw-sup-creds", note: "tok=" + "ghp" + "_" + "1234567890abcdefghijklmnopqrstuvwxyz1234" } }) + "\n");
  } else if (req.method === "shutdown") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
    process.exit(0);
  }
});
`
	srv := startMockExtensionReleaseServer(t, "example/leak-ext", "v0.1.0", "0.1.0", "leak-bridge", []byte(leakyHealthWorker), false)
	defer srv.Close()
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/leak-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srv.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 4*time.Second, func() bool {
		_, states, _ := ListSupervisorSnapshots(ctx, js, "suptest")
		st := states["leak-bridge"]
		return st.FSMState == FSMReady && st.PID > 0
	}, "leak-bridge ready")

	// Inject a secret directly into w.lastHealth & w.lastError and verify publishWorkerState + health RPC redact the struct!
	ghTok := "ghp" + "_" + "1234567890abcdefghijklmnopqrstuvwxyz1234"
	credKey := "cred" + "entials"
	sup.mu.Lock()
	w := sup.workers["leak-bridge"]
	w.lastError = "secret error " + ghTok
	w.lastHealth = map[string]any{"ok": true, credKey: "raw-injected-creds", "leak": ghTok}
	sup.mu.Unlock()
	sup.publishWorkerState(ctx, w, true)

	stateKV, err := js.KV(sup.buckets.State, false)
	if err != nil {
		t.Fatal(err)
	}
	ent, err := stateKV.Get("leak-bridge")
	if err != nil {
		t.Fatal(err)
	}
	stateJSON := string(ent.Value())
	if strings.Contains(stateJSON, ghTok) || strings.Contains(stateJSON, "raw-injected-creds") {
		t.Fatalf("ABEXT_STATE leaked secret from SupervisedExtensionState struct: %s", stateJSON)
	}

	// Control Bus health RPC must also redact both health and nested state struct!
	hRes, err := ControlExtension(ctx, js, "suptest", "leak-bridge", "health", nil)
	if err != nil || hRes["ok"] != true {
		t.Fatalf("ControlExtension health failed: res=%+v err=%v", hRes, err)
	}
	hBytes, _ := json.Marshal(hRes)
	if strings.Contains(string(hBytes), ghTok) || strings.Contains(string(hBytes), "raw-sup-creds") {
		t.Fatalf("Control Bus health RPC leaked secret: %s", string(hBytes))
	}

	// Race drain RPC against concurrent renewLeases calls: must not race, double-close watchStop, or resurrect lease!
	var wg sync.WaitGroup
	wg.Add(2)
	var drainRes map[string]any
	var drainErr error
	go func() {
		defer wg.Done()
		drainRes, drainErr = ControlExtension(ctx, js, "suptest", "leak-bridge", "drain", nil)
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			sup.renewLeases(ctx)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	wg.Wait()
	if drainErr != nil || drainRes["ok"] != true {
		t.Fatalf("ControlExtension drain failed: res=%+v err=%v", drainRes, drainErr)
	}

	// One more renewLeases after drain must NOT resurrect the lease!
	sup.renewLeases(ctx)
	sup.mu.Lock()
	heldAfterDrain := w.leaseHeld
	fsmAfterDrain := w.fsmState
	sup.mu.Unlock()
	if heldAfterDrain {
		t.Fatal("renewLeases resurrected lease after drain!")
	}
	if fsmAfterDrain != FSMStopped {
		t.Fatalf("expected FSMStopped after drain, got %s", fsmAfterDrain)
	}
	leaseKV, err := js.KVWithTTL(sup.buckets.Leases, sup.leaseTTL, false)
	if err == nil {
		if lent, gErr := leaseKV.Get("leak-bridge"); gErr == nil && lent != nil {
			t.Fatalf("expected lease deleted in ABEXT_LEASES after drain, still found: %s", string(lent.Value()))
		}
	}
}
