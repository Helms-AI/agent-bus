package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/nats-io/nats.go"
)

func coverageSupervisor(t *testing.T, id string) *ExtensionSupervisor {
	t.Helper()
	server, js := startSupervisorTestNats(t)
	opts := SupervisorOptions{
		SupervisorID: id, JS: js, StateDir: t.TempDir(),
		NatsConfig: natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "suptest", Provision: true},
	}
	if id == "" {
		opts.LeaseTTL = 600 * time.Millisecond
	}
	sup, err := NewExtensionSupervisor(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sup.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return sup
}

func TestSupervisorCoverageConfiguration(t *testing.T) {
	ctx := t.Context()
	if _, err := NewExtensionSupervisor(ctx, SupervisorOptions{}); err == nil {
		t.Fatal("missing client accepted")
	}
	if _, err := NewExtensionSupervisor(ctx, SupervisorOptions{JS: &natsutil.JSClient{}, NatsConfig: natsutil.ClientConfig{Namespace: "bad name"}}); err == nil {
		t.Fatal("invalid namespace accepted")
	}
	if clean := sanitizeSupervisorSegment(" __Test.One 2_3-z!_ "); clean != "test-one-2_3-z" {
		t.Fatalf("normalized id=%q", clean)
	}
	if clean := sanitizeSupervisorSegment(strings.Repeat("x", 28)); clean != strings.Repeat("x", 24) {
		t.Fatalf("truncated id=%q", clean)
	}
	s := coverageSupervisor(t, "")
	if s.ID() == "" || s.leaseRenew != 250*time.Millisecond {
		t.Fatalf("generated id or renewal missing: %q %v", s.ID(), s.leaseRenew)
	}
	caps := s.Capabilities()
	if len(caps) == 0 || !caps[0].Available {
		t.Fatal("expected native capability")
	}
	caps[0].Available = false
	if !s.Capabilities()[0].Available {
		t.Fatal("caller mutated supervisor capabilities")
	}
	if s.lifeContext(ctx) != ctx || s.lifeContext(nil) == nil {
		t.Fatal("missing context fallback")
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	first := s.lifeContext(ctx)
	if err := s.Start(ctx); err != nil || first != s.lifeContext(ctx) {
		t.Fatalf("duplicate start reset supervisor: %v", err)
	}
	if err := s.Close(ctx); err != nil || first.Err() == nil {
		t.Fatalf("lifetime remained active: %v", err)
	}
	s.natsCfg.Namespace = "bad name"
	if err := s.Start(ctx); err == nil || s.running {
		t.Fatal("invalid control namespace started")
	}
	s.natsCfg.Namespace = "suptest"
	s.buckets.Registry = "invalid bucket"
	if err := s.Start(ctx); err == nil || s.running {
		t.Fatal("invalid registry started")
	}
}

func TestSupervisorCoverageLeases(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	w := &managedWorker{name: "worker", fsmState: FSMReady}
	s.workers[w.name] = w
	if !s.ensureLease(ctx, w) {
		t.Fatal("initial lease failed")
	}
	acquired, rev := w.leaseAcquiredAt, w.leaseRev
	kv, err := s.js.KVWithTTL(s.buckets.Leases, s.leaseTTL, false)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a successful renewal whose reply was lost. The old revision must
	// recover via compare-and-set without resetting the acquisition timestamp.
	original, err := kv.Get(w.name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = kv.Update(w.name, original.Value(), rev); err != nil {
		t.Fatal(err)
	}
	if !s.ensureLease(ctx, w) || w.leaseRev <= rev || w.leaseAcquiredAt != acquired || s.isLeasedByOther(ctx, w.name) {
		t.Fatal("could not recover renewal")
	}
	peer, err := json.Marshal(ExtensionLease{SupervisorID: "remote", Extension: w.name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = kv.Update(w.name, peer, w.leaseRev); err != nil {
		t.Fatal(err)
	}
	if !s.isLeasedByOther(ctx, w.name) {
		t.Fatal("replacement owner missing")
	}
	s.renewLeases(ctx)
	if w.leaseHeld || w.leaseRev != 0 || w.fsmState != FSMStopped {
		t.Fatalf("stale lease remained active: %+v", w)
	}
	// A standby must neither publish unsupported state over the remote owner
	// nor accept its control messages, even if it has a stale local host.
	stateKV, err := s.js.KV(s.buckets.State, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stateKV.Put(w.name, []byte("owner-state")); err != nil {
		t.Fatal(err)
	}
	rec := &InstalledExtensionRecord{Name: w.name, Enabled: true}
	rec.Manifest.Runtime.Kind = "wasm"
	s.reconcileOne(ctx, rec)
	if ent, err := stateKV.Get(w.name); err != nil || string(ent.Value()) != "owner-state" {
		t.Fatalf("standby changed remotely owned state: %v", err)
	}
	s.handleControlMessage(&nats.Msg{Subject: "suptest.ext.ctrl.worker.drain", Reply: "unused"})
	if w.fsmState != FSMUnsupported {
		t.Fatal("standby processed a remote drain")
	}
	w.host = NewExtensionHost(HostOptions{})
	rec.Manifest.Runtime = ExtensionRuntimeSpec{Command: "node"}
	s.reconcileOne(ctx, rec)
	if w.host != nil || w.leaseHeld {
		t.Fatal("standby retained old host")
	}
	stale := &managedWorker{name: w.name, leaseHeld: true}
	s.releaseLease(ctx, stale)
	if !s.isLeasedByOther(ctx, w.name) {
		t.Fatal("stale release deleted replacement owner")
	}
	if err = kv.Delete(w.name); err != nil {
		t.Fatal(err)
	}
	if !s.ensureLease(ctx, w) {
		t.Fatal("local lease did not recover after remote drain")
	}
	s.releaseLease(ctx, w)
	if _, err = kv.Get(w.name); !errors.Is(err, nats.ErrKeyNotFound) {
		t.Fatalf("local lease survived drain: %v", err)
	}

	for _, value := range []string{"{", "{}"} {
		if _, err = kv.Put(w.name, []byte(value)); err != nil {
			t.Fatal(err)
		}
		if s.isLeasedByOther(ctx, w.name) || s.ensureLease(ctx, w) {
			t.Fatal("invalid row treated as a valid lease")
		}
		stale.leaseHeld = true
		s.releaseLease(ctx, stale)
		if _, err := kv.Get(w.name); err != nil {
			t.Fatalf("unowned record was removed: %v", err)
		}
	}
}

func TestSupervisorCoverageRegistry(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	rec := &InstalledExtensionRecord{Name: "worker", Enabled: true, Manifest: ExtensionManifest{DefaultMode: ModeTap}}
	before := recordConfigDigest(rec)
	rec.Manifest.Projection = ProjectionMetrics
	if recordConfigDigest(nil) != "" || before == recordConfigDigest(rec) {
		t.Fatal("projection did not invalidate config digest")
	}
	rec.Manifest.Runtime.Kind = "unknown"
	s.reconcileOne(ctx, rec)
	s.reconcileOne(ctx, rec)
	w := s.workers[rec.Name]
	if w.fsmState != FSMUnsupported || w.leaseHeld {
		t.Fatal("unknown driver should not claim a lease")
	}
	rec.Manifest.Runtime.Kind = "wasm"
	s.reconcileOne(ctx, rec)
	if w.driverKind != "wasm" || w.leaseHeld {
		t.Fatal("unsupported runtime claimed work")
	}
	s.workers["ready"] = &managedWorker{fsmState: FSMReady}
	s.workers["degraded"] = &managedWorker{fsmState: FSMDegraded}
	s.workers["waiting"] = &managedWorker{fsmState: FSMBackoff}
	s.workers["failed"] = &managedWorker{fsmState: FSMQuarantined, lastError: "unavailable"}
	s.workers["off"] = &managedWorker{fsmState: FSMStopped}
	loaded, failed := s.Snapshot()
	if !slices.Equal(loaded, []string{"degraded", "ready"}) || len(failed) != 2 || failed["failed"] != "unavailable" || failed["worker"] == "" {
		t.Fatalf("snapshot=%v %v", loaded, failed)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	s.reconcileAll(canceled)
	s.reconcileOneLocked(canceled, ctx, w, rec)
	s.reconcileOneLocked(ctx, ctx, w, nil)
	s.reconcileOneLocked(ctx, ctx, nil, rec)
	replaced := &managedWorker{name: rec.Name}
	s.reconcileOneLocked(ctx, ctx, replaced, rec)
	if replaced.fsmState != "" || len(s.workers) != 6 {
		t.Fatal("canceled or stale reconciliation changed state")
	}
	rec.Enabled = false
	s.reconcileOne(ctx, rec)
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMStopped || w.lastError != "" {
		t.Fatal("disabled worker still failing")
	}
	if !s.ensureLease(ctx, w) {
		t.Fatal("could not prepare worker lease")
	}
	s.reconcileOne(ctx, rec)
	if w.leaseHeld {
		t.Fatal("disabled worker retained lease")
	}
	s.reconcileAll(ctx)
	if len(s.workers) != 0 {
		t.Fatal("removed entries survived reconciliation")
	}
}

func TestSupervisorCoverageRecovery(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	rec := &InstalledExtensionRecord{Name: "worker", Enabled: true, Manifest: ExtensionManifest{DefaultMode: ModeTap}}
	rec.Manifest.Runtime.Command = "node"
	w := &managedWorker{name: rec.Name, record: rec, fsmState: FSMDegraded, upgradeFailed: true, lastError: "rollback", configDigest: recordConfigDigest(rec), host: NewExtensionHost(HostOptions{})}
	s.workers[w.name] = w
	if !s.ensureLease(ctx, w) {
		t.Fatal("missing lease")
	}
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMReady || w.upgradeFailed || w.lastError != "" {
		t.Fatalf("failed rollback recovery: %+v", w)
	}
	if err := s.extStore.SetPaused(ctx, w.name, true); err != nil {
		t.Fatal(err)
	}
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMPaused {
		t.Fatalf("unexpected pause state %q", w.fsmState)
	}
	w.upgradeFailed = true
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMPaused || w.upgradeFailed {
		t.Fatal("rollback unpaused a worker")
	}
	if err := s.extStore.SetPaused(ctx, w.name, false); err != nil {
		t.Fatal(err)
	}
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMReady {
		t.Fatal("resume did not restore healthy worker")
	}
	rec.Enabled = false
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMStopped || w.host != nil || w.leaseHeld {
		t.Fatal("disable did not drain live host")
	}
	rec.Enabled = true
	w.fsmState = FSMBackoff
	w.nextRetryAt = time.Now().Add(time.Hour)
	w.configDigest = recordConfigDigest(rec)
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMBackoff || w.leaseHeld {
		t.Fatal("worker retried before delay expired")
	}
	rec.Manifest.Supervision = &ExtensionSupervisionSpec{RestartPolicy: "never"}
	s.reconcileOne(ctx, rec)
	if w.fsmState != FSMStopped || w.lastError == "" || w.restartsTotal != 1 {
		t.Fatalf("missing package did not produce stopped state: %+v", w)
	}
}

func TestSupervisorCoverageWorkerExit(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	rec := &InstalledExtensionRecord{Name: "worker", Manifest: ExtensionManifest{Supervision: &ExtensionSupervisionSpec{RestartPolicy: "never"}}}
	sp := &SubprocessExtension{}
	w := &managedWorker{name: rec.Name, record: rec, ext: sp, crashTimes: []time.Time{time.Now().Add(-2 * time.Minute)}}
	exited := make(chan struct{})
	close(exited)
	s.watchWorkerExit(ctx, w, sp, exited, nil)
	s.workers[w.name] = w
	s.watchWorkerExit(ctx, w, &SubprocessExtension{}, exited, nil)
	if w.restartsTotal != 0 {
		t.Fatal("stale worker exit counted as a crash")
	}
	s.watchWorkerExit(ctx, w, sp, exited, nil)
	if w.fsmState != FSMStopped || len(w.crashTimes) != 1 || w.ext != nil || w.lastError != "extension process exited unexpectedly" {
		t.Fatalf("worker exit=%+v", w)
	}
	stopped := make(chan struct{})
	w.watchStop = stopped
	w.ext = sp
	w.host = NewExtensionHost(HostOptions{})
	s.handleStartFailure(ctx, ctx, w, rec, "next", true, errors.New("not running"))
	select {
	case <-stopped:
	default:
		t.Fatal("stale exit watcher retained")
	}
	if w.host != nil || w.upgradeFailed || w.configDigest != "next" {
		t.Fatal("rollback retained dead worker")
	}
	s.setWorkerTransition(ctx, w, rec, "subprocess", FSMBackoff, "waiting", false)
	if w.lastError != "waiting" {
		t.Fatal("transition did not update diagnostic")
	}
	rec.Manifest.Supervision = &ExtensionSupervisionSpec{MaxRestartsPerMinute: 10}
	s.backoffBase = time.Minute
	s.backoffMax = 3 * time.Minute
	w.consecutiveFailures = 1
	for _, delay := range []time.Duration{2 * time.Minute, 3 * time.Minute, 3 * time.Minute} {
		s.recordCrashAndSchedule(ctx, w, rec, "unhealthy")
		if got := w.nextRetryAt.Sub(w.crashTimes[len(w.crashTimes)-1]); got != delay {
			t.Fatalf("backoff=%v want %v", got, delay)
		}
	}
}

func TestSupervisorCoverageHealth(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	var failure error = errors.New("warming up")
	ext, err := NewFakeExtension(FakeOptions{FailHealth: func() error { return failure }})
	if err != nil {
		t.Fatal(err)
	}
	w := &managedWorker{name: ext.Name(), host: NewExtensionHost(HostOptions{}), ext: ext, fsmState: FSMReady}
	s.workers[w.name] = w
	s.workers["paused"] = &managedWorker{name: "paused", host: w.host, ext: ext, fsmState: FSMPaused}
	s.workers["pending"] = &managedWorker{name: "pending", host: w.host}
	s.healthEvery = 0
	s.probeHealth(ctx)
	if w.fsmState != FSMDegraded || w.lastError != "warming up" || w.lastHealth["ok"] != false {
		t.Fatalf("first probe=%+v", w)
	}
	if !s.workers["paused"].lastHealthAt.IsZero() {
		t.Fatal("paused worker probed")
	}
	failure = errors.New("retrying")
	s.probeHealth(ctx)
	if w.lastError != "warming up" {
		t.Fatal("probe ignored health interval")
	}
	w.lastHealthAt = time.Time{}
	s.probeHealth(ctx)
	if w.lastError != "retrying" || w.fsmState != FSMDegraded {
		t.Fatal("degraded worker not rechecked")
	}
	failure = nil
	w.lastHealthAt = time.Time{}
	s.probeHealth(ctx)
	if w.fsmState != FSMReady || w.lastError != "" || w.lastHealth["ok"] != true {
		t.Fatalf("recovery=%+v", w)
	}
	// Replace the instance while an old probe is outstanding.
	old, err := NewFakeExtension(FakeOptions{FailHealth: func() error {
		s.mu.Lock()
		w.ext = ext
		s.mu.Unlock()
		return errors.New("retired")
	}})
	if err != nil {
		t.Fatal(err)
	}
	w.ext = old
	w.lastHealthAt = time.Time{}
	s.probeHealth(ctx)
	if w.fsmState != FSMReady || w.lastError != "" || !w.lastHealthAt.IsZero() {
		t.Fatal("stale health overwrote live worker")
	}
}

type coverageControlReply struct {
	OK     bool     `json:"ok"`
	Action string   `json:"action"`
	Lines  []string `json:"lines"`
	Detail string   `json:"detail"`
	Error  string   `json:"error"`
	Purged int      `json:"purged"`
	Result struct {
		Replayed int `json:"replayed"`
	} `json:"result"`
}

func TestSupervisorCoverageControl(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	w := &managedWorker{name: "bridge", fsmState: FSMStopped, lastError: "offline"}
	s.workers[w.name] = w
	inbox := nats.NewInbox()
	sub, err := s.js.Conn.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	// Execute each handler synchronously, delivering its real response over the
	// isolated NATS inbox. No background reconciliation changes these fixtures.
	request := func(name, op, body string) coverageControlReply {
		t.Helper()
		subject, err := natsutil.ExtensionControlSubject("suptest", name, op)
		if err != nil {
			t.Fatal(err)
		}
		s.handleControlMessage(&nats.Msg{Sub: sub, Reply: inbox, Subject: subject, Data: []byte(body)})
		msg, err := sub.NextMsg(3 * time.Second)
		if err != nil {
			t.Fatalf("request %s: %v", op, err)
		}
		var reply coverageControlReply
		if err := json.Unmarshal(msg.Data, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	s.handleControlMessage(nil)
	s.handleControlMessage(&nats.Msg{})
	s.handleControlMessage(&nats.Msg{Reply: inbox, Sub: sub, Subject: "short"})
	s.handleControlMessage(&nats.Msg{Reply: inbox, Sub: sub, Subject: "suptest.ext.ctrl.missing.logs"})
	if r := request(w.name, "health", ""); r.OK || r.Detail != "offline" {
		t.Fatalf("offline health=%+v", r)
	}
	if r := request(w.name, "logs", ""); !r.OK || r.Lines == nil || len(r.Lines) != 0 {
		t.Fatalf("empty logs=%+v", r)
	}
	w.lastStderr = append([]string{"old"}, strings.Fields(strings.Repeat("line ", 49)+"last")...)
	if r := request(w.name, "logs", `{"lines":1}`); !slices.Equal(r.Lines, []string{"last"}) {
		t.Fatalf("log tail=%+v", r)
	}
	if r := request(w.name, "logs", `{"lines":0}`); len(r.Lines) != 51 {
		t.Fatalf("default tail=%+v", r)
	}
	st := s.buildWorkerState(ctx, w, true)
	if len(st.RecentStderr) != 50 || st.RecentStderr[0] == "old" {
		t.Fatal("snapshot did not bound stderr")
	}
	if r := request(w.name, "unknown", ""); r.OK || !strings.Contains(r.Error, "unknown control") {
		t.Fatalf("unknown operation=%+v", r)
	}
	if r := request(w.name, "dlq_replay", ""); r.OK || !strings.Contains(r.Error, "not running") {
		t.Fatalf("offline replay=%+v", r)
	}
	fake, err := NewFakeExtension(FakeOptions{Name: w.name})
	if err != nil {
		t.Fatal(err)
	}
	w.ext = fake
	w.host = NewExtensionHost(HostOptions{Store: s.extStore})
	if err := w.host.Register(fake); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if _, err := s.extStore.AddDeadLetter(ctx, w.name, DeadLetterRecord{ID: id, Event: &BackboneEvent{ID: id, Kind: "runtime"}}); err != nil {
			t.Fatal(err)
		}
	}
	if r := request(w.name, "dlq_replay", `{"id":"absent"}`); r.OK || r.Error == "" {
		t.Fatalf("missing replay=%+v", r)
	}
	if r := request(w.name, "dlq_replay", `{"limit":1}`); !r.OK || r.Result.Replayed != 1 || len(fake.Events) != 1 {
		t.Fatalf("bounded replay=%+v", r)
	}
	if rows, err := s.extStore.ListDeadLetters(ctx, w.name, 0); err != nil || len(rows) != 1 || rows[0].ID == fake.Events[0].ID {
		t.Fatalf("remaining after replay=%v err=%v", rows, err)
	}
	if r := request(w.name, "dlq_purge", ""); !r.OK || r.Action != "dlq_purge" {
		t.Fatalf("purge=%+v", r)
	}
	if rows, err := s.extStore.ListDeadLetters(ctx, w.name, 0); err != nil || len(rows) != 0 {
		t.Fatalf("remaining after purge=%v err=%v", rows, err)
	}
	if r := request("missing", "dlq_purge", ""); !r.OK || r.Purged != 0 {
		t.Fatalf("orphan purge=%+v", r)
	}
	if r := request("bad_name", "dlq_purge", ""); r.OK || r.Error == "" {
		t.Fatalf("invalid purge=%+v", r)
	}
	if r := request(w.name, "health", ""); !r.OK || w.lastHealthAt.IsZero() {
		t.Fatalf("live health=%+v", r)
	}
	registry, err := s.js.KV(s.buckets.Registry, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Put(w.name, []byte("{")); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"restart", "unquarantine"} {
		if r := request(w.name, op, ""); r.OK || r.Error == "" || r.Action != op {
			t.Fatalf("corrupt registry operation=%+v", r)
		}
	}
}

func TestSupervisorCoverageTransportFailure(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	js := s.js
	for _, client := range []*natsutil.JSClient{nil, {}, js} {
		if _, err := ControlExtension(ctx, client, "suptest", "bridge", "health", nil); err == nil {
			t.Fatal("expected unavailable control bus")
		}
	}
	if _, err := ControlExtension(ctx, js, "suptest", "bad name", "health", nil); err == nil {
		t.Fatal("invalid control name accepted")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ControlExtension(canceled, js, "suptest", "bridge", "health", nil); err == nil {
		t.Fatal("canceled request succeeded")
	}
	sub, err := js.Conn.Subscribe("suptest.ext.ctrl.bridge.health", func(msg *nats.Msg) { _ = msg.Respond([]byte("{")) })
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	if _, err := ControlExtension(ctx, js, "suptest", "bridge", "health", nil); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("bad response error=%v", err)
	}
	for _, client := range []*natsutil.JSClient{nil, js} {
		nodes, workers, err := ListSupervisorSnapshots(ctx, client, "empty")
		if err != nil || len(nodes) != 0 || len(workers) != 0 {
			t.Fatalf("empty snapshot=%v %v %v", nodes, workers, err)
		}
	}
	if _, _, err := ListSupervisorSnapshots(canceled, js, "suptest"); err == nil {
		t.Fatal("canceled snapshot succeeded")
	}
	if _, _, err := ListSupervisorSnapshots(ctx, js, "bad name"); err == nil {
		t.Fatal("invalid namespace accepted")
	}
	kv, err := js.KV(s.buckets.State, false)
	if err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string]string{"_supervisor.invalid": "{", "_supervisor.empty": "{}", "invalid": "{", "empty": "{}"} {
		if _, err := kv.Put(key, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	s.publishNodeInfo(ctx)
	s.publishWorkerState(ctx, &managedWorker{name: "ready", fsmState: FSMReady}, false)
	nodes, workers, err := ListSupervisorSnapshots(ctx, js, "suptest")
	if err != nil || len(nodes) != 1 || nodes[0].SupervisorID != "local" || len(workers) != 1 || workers["ready"].FSMState != FSMReady {
		t.Fatalf("mixed snapshot=%v %v %v", nodes, workers, err)
	}
	js.Close()
	if _, _, err := ListSupervisorSnapshots(ctx, js, "suptest"); err == nil {
		t.Fatal("offline client read snapshot")
	}
	if _, err := NewExtensionSupervisor(ctx, SupervisorOptions{JS: js}); err == nil {
		t.Fatal("offline supervisor initialized")
	}
	w := &managedWorker{name: "ready", leaseHeld: true}
	s.workers[w.name] = w
	s.reconcileAll(ctx)
	if s.workers[w.name] != w {
		t.Fatal("offline registry erased local state")
	}
	s.publishNodeInfo(ctx)
	s.publishWorkerState(ctx, w, true)
	if s.isLeasedByOther(ctx, w.name) || s.ensureLease(ctx, w) {
		t.Fatal("offline owner confirmed")
	}
	s.stopAndReleaseWorker(ctx, w.name, true)
	if w.leaseHeld || len(s.workers) != 0 {
		t.Fatal("offline worker not retired")
	}
}

// Inject faults at the actual JetStream provisioning boundary without replacing
// the real connection or relying on a broker timeout.
type coverageBucketFault struct {
	nats.JetStreamContext
	bucket string
}

func (f coverageBucketFault) KeyValue(name string) (nats.KeyValue, error) {
	if name == f.bucket {
		return nil, nats.ErrBucketNotFound
	}
	return f.JetStreamContext.KeyValue(name)
}
func (f coverageBucketFault) CreateKeyValue(cfg *nats.KeyValueConfig) (nats.KeyValue, error) {
	if cfg.Bucket == f.bucket {
		return nil, errors.New("cannot provision " + f.bucket)
	}
	return f.JetStreamContext.CreateKeyValue(cfg)
}
func (f coverageBucketFault) ObjectStore(name string) (nats.ObjectStore, error) {
	if name == f.bucket {
		return nil, errors.New("missing store")
	}
	return f.JetStreamContext.ObjectStore(name)
}
func (f coverageBucketFault) CreateObjectStore(cfg *nats.ObjectStoreConfig) (nats.ObjectStore, error) {
	if cfg.Bucket == f.bucket {
		return nil, errors.New("cannot provision " + f.bucket)
	}
	return f.JetStreamContext.CreateObjectStore(cfg)
}

func TestSupervisorCoverageProvisionFailures(t *testing.T) {
	_, js := startSupervisorTestNats(t)
	names, err := natsutil.ExtensionPackageBuckets("suptest")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{names.Registry, names.Blobs, names.State, names.Leases, names.Checkpoint, names.DLQ} {
		client := *js
		client.JS = coverageBucketFault{JetStreamContext: js.JS, bucket: name}
		s, err := NewExtensionSupervisor(t.Context(), SupervisorOptions{JS: &client, NatsConfig: natsutil.ClientConfig{Namespace: "suptest"}})
		if err == nil || s != nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("provision %s: supervisor returned=%v error=%v", name, s != nil, err)
		}
	}
}

type coverageDriver struct {
	SubprocessDriver
	extension Extension
	err       error
}

func (d coverageDriver) Build(context.Context, PackageStore, *InstalledExtensionRecord, string, map[string]string) (Extension, error) {
	return d.extension, d.err
}

func TestSupervisorCoverageHandshake(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	srv := startMockExtensionReleaseServer(t, "example/check", "v0.1.0", "0.1.0", "bridge", []byte(supervisorHealthyWorker), false)
	defer srv.Close()
	pm := PackageManager{Store: s.pkgStore, StateDir: s.stateDir}
	result, err := pm.Install(ctx, InstallPackageOptions{Spec: "example/check@v0.1.0", Enabled: true, APIBaseURL: srv.URL, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := result.Record
	rec.Manifest.Supervision = &ExtensionSupervisionSpec{RestartPolicy: "never"}
	digest := recordConfigDigest(rec)
	w := &managedWorker{name: rec.Name}
	s.workers[w.name] = w
	disabled := false
	inactive, err := NewFakeExtension(FakeOptions{Name: w.name, Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []struct {
		driver coverageDriver
		reason string
	}{
		{coverageDriver{err: errors.New("build failed")}, "build failed"},
		{coverageDriver{}, "cannot be nil"},
		{coverageDriver{extension: inactive}, "initialize handshake"},
	} {
		s.startOrSwapWorker(ctx, ctx, w, failure.driver, rec, digest, false)
		if w.fsmState != FSMStopped || w.host != nil || !strings.Contains(w.lastError, failure.reason) {
			t.Fatalf("expected failure %q, got state=%v error=%q", failure.reason, w.fsmState, w.lastError)
		}
	}
	live, err := NewFakeExtension(FakeOptions{Name: w.name})
	if err != nil {
		t.Fatal(err)
	}
	drv := coverageDriver{extension: live}
	s.startOrSwapWorker(ctx, ctx, w, drv, rec, digest, false)
	if w.host != nil || w.ext != nil {
		t.Fatal("worker became live without lease")
	}
	if !s.ensureLease(ctx, w) {
		t.Fatal("unable to claim lease")
	}
	if err := s.extStore.SetPaused(ctx, w.name, true); err != nil {
		t.Fatal(err)
	}
	s.startOrSwapWorker(ctx, ctx, w, drv, rec, digest, false)
	defer s.stopAndReleaseWorker(ctx, w.name, true)
	if w.host == nil || w.ext != live || w.fsmState != FSMPaused {
		t.Fatalf("paused startup state=%q error=%q", w.fsmState, w.lastError)
	}
}

type coverageWatchContext struct {
	nats.JetStreamContext
	onWatch func()
}

func (c coverageWatchContext) KeyValue(name string) (nats.KeyValue, error) {
	kv, err := c.JetStreamContext.KeyValue(name)
	if err != nil {
		return nil, err
	}
	return coverageWatchBucket{KeyValue: kv, onWatch: c.onWatch}, nil
}

type coverageWatchBucket struct {
	nats.KeyValue
	onWatch func()
}

func (b coverageWatchBucket) WatchAll(options ...nats.WatchOpt) (nats.KeyWatcher, error) {
	if b.onWatch == nil {
		return nil, errors.New("watch unavailable")
	}
	watcher, err := b.KeyValue.WatchAll(options...)
	if err == nil {
		b.onWatch()
	}
	return watcher, err
}

func TestSupervisorCoverageInterruptedStart(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	base := s.js.JS
	s.js.JS = coverageWatchContext{JetStreamContext: base}
	if err := s.Start(ctx); err == nil || s.running || s.doneCh != nil {
		t.Fatalf("failed watch retained running state: %v", err)
	}
	s.js.JS = coverageWatchContext{JetStreamContext: base, onWatch: func() {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Close(canceled); err != nil {
			t.Fatal(err)
		}
	}}
	if err := s.Start(ctx); err == nil || !strings.Contains(err.Error(), "closed during startup") || s.running {
		t.Fatalf("interrupted startup: %v", err)
	}
	s.js.JS = base
	if err := s.Start(ctx); err != nil {
		t.Fatalf("clean retry failed: %v", err)
	}
}
