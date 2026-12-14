package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/nats-io/nats.go"
)

// Place a competing mutation deterministically between a snapshot read and
// the operation that consumes it. The actual read/write path stays on JetStream.
type recoveryReadContext struct {
	nats.JetStreamContext
	bucket                string
	beforeRead, afterRead func()
}

func (c recoveryReadContext) KeyValue(name string) (nats.KeyValue, error) {
	kv, err := c.JetStreamContext.KeyValue(name)
	if err != nil || name != c.bucket {
		return kv, err
	}
	return recoveryReadBucket{KeyValue: kv, beforeRead: c.beforeRead, afterRead: c.afterRead}, nil
}

type recoveryReadBucket struct {
	nats.KeyValue
	beforeRead, afterRead func()
}

func (b recoveryReadBucket) Get(key string) (nats.KeyValueEntry, error) {
	if b.beforeRead != nil {
		b.beforeRead()
	}
	entry, err := b.KeyValue.Get(key)
	if b.afterRead != nil {
		b.afterRead()
	}
	return entry, err
}

func TestSupervisorCoverageRecoveryLeaseContention(t *testing.T) {
	s := coverageSupervisor(t, "first")
	ctx := t.Context()
	w := &managedWorker{name: "worker"}
	s.workers[w.name] = w
	lease, err := s.js.KV(s.buckets.Leases, false)
	if err != nil {
		t.Fatal(err)
	}
	if !s.ensureLease(ctx, w) {
		t.Fatal("initial ownership failed")
	}
	if err := lease.Delete(w.name); err != nil {
		t.Fatal(err)
	}
	s.releaseLease(ctx, w)
	if w.leaseHeld || w.leaseRev != 0 {
		t.Fatal("an expired lease left stale local ownership")
	}
	if !s.ensureLease(ctx, w) {
		t.Fatal("failed to reacquire after expiration")
	}
	// The old process reconnected without knowing its revision. A competitor
	// commits a different owner between the read and the compare-and-set.
	fresh := &managedWorker{name: w.name}
	base := s.js.JS
	replacement, err := json.Marshal(ExtensionLease{Extension: w.name, SupervisorID: "second"})
	if err != nil {
		t.Fatal(err)
	}
	s.js.JS = recoveryReadContext{JetStreamContext: base, bucket: s.buckets.Leases, afterRead: func() {
		if _, err := lease.Update(w.name, replacement, w.leaseRev); err != nil {
			t.Fatal(err)
		}
	}}
	if s.ensureLease(ctx, fresh) || fresh.leaseHeld || fresh.leaseRev != 0 {
		t.Fatal("reconnecting node overwrote competitor")
	}
	s.js.JS = base
	if !s.isLeasedByOther(ctx, w.name) {
		t.Fatal("competing owner's revision was lost")
	}
	// The entry can also disappear before the retry read.
	s.js.JS = recoveryReadContext{JetStreamContext: base, bucket: s.buckets.Leases, beforeRead: func() {
		if err := lease.Delete(w.name); err != nil {
			t.Fatal(err)
		}
	}}
	if s.ensureLease(ctx, fresh) || fresh.leaseHeld {
		t.Fatal("ownership granted without confirmation")
	}
	s.js.JS = base
	if !s.ensureLease(ctx, fresh) {
		t.Fatal("subsequent attempt did not acquire the free lease")
	}
	s.releaseLease(ctx, fresh)
}

// Keep the extension's concrete report type at the test boundary. Production
// adapters can fail without returning a report, unlike the in-memory adapter.
type recoveryProbe[Report any] struct {
	Extension
	report Report
	err    error
}

func (p *recoveryProbe[Report]) Health(context.Context) (Report, error) { return p.report, p.err }
func newRecoveryProbe[Report any](ext Extension, report Report) *recoveryProbe[Report] {
	return &recoveryProbe[Report]{Extension: ext, report: report}
}

func TestSupervisorCoverageRecoveryProbeFailure(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	ext, err := NewFakeExtension(FakeOptions{Name: "bridge"})
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := ext.Health(ctx)
	if err != nil || healthy["ok"] != true {
		t.Fatal("invalid health fixture")
	}
	probe := newRecoveryProbe(ext, healthy)
	w := &managedWorker{name: ext.Name(), host: NewExtensionHost(HostOptions{}), ext: probe, fsmState: FSMReady}
	s.workers[w.name] = w
	s.probeHealth(ctx)
	if w.lastHealth["ok"] != true {
		t.Fatal("initial health missing")
	}
	probe.err = errors.New("probe unavailable")
	probe.report = nil
	w.lastHealthAt = time.Time{}
	s.probeHealth(ctx)
	if w.fsmState != FSMDegraded || w.lastError != "probe unavailable" || w.lastHealth["ok"] != true {
		t.Fatal("probe failure must retain the last complete report")
	}
	sub, err := s.js.Conn.SubscribeSync(nats.NewInbox())
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	s.handleControlMessage(&nats.Msg{Subject: "suptest.ext.ctrl.bridge.health", Sub: sub, Reply: sub.Subject})
	msg, err := sub.NextMsg(3 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var reply coverageControlReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil || reply.OK || reply.Error != "probe unavailable" {
		t.Fatalf("health RPC=%+v error=%v", reply, err)
	}
	probe.err = nil
	w.lastHealthAt = time.Time{}
	w.upgradeFailed = true
	s.probeHealth(ctx)
	if w.fsmState != FSMDegraded || w.lastError != "probe unavailable" {
		t.Fatal("empty result cleared rollback degradation")
	}
	negative, err := ext.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	negative["ok"] = false
	probe.report = negative
	w.lastHealthAt = time.Time{}
	s.probeHealth(ctx)
	if w.lastHealth["ok"] != false || w.lastError != "probe unavailable" {
		t.Fatal("detail-less response overwrote prior explanation")
	}
	// A non-process extension can still retain a healthy old version on rollback.
	next := &InstalledExtensionRecord{Name: w.name, Version: "0.2.0"}
	s.handleStartFailure(ctx, ctx, w, next, "bad", true, errors.New("build failed"))
	if w.ext != probe || w.failedUpgradeDigest != "bad" || w.fsmState != FSMDegraded {
		t.Fatal("rollback dropped previous extension")
	}
	w.lastHealthAt = time.Time{}
	probe.report = healthy
	s.probeHealth(ctx)
	if !w.upgradeFailed || w.fsmState != FSMDegraded || w.lastHealth["ok"] != true {
		t.Fatal("healthy previous instance masked failed upgrade")
	}
	s.js.Close()
	if st := s.buildWorkerState(ctx, w, true); st.Name != w.name || st.FSMState != FSMDegraded || st.LastSeq != 0 || st.Paused {
		t.Fatalf("offline state=%+v", st)
	}
}

// Simulate a lifetime or registry transition during the old worker's drain.
// The new host has already passed its handshake at this point.
type recoveryDrain struct {
	Store
	onClose func()
}

func (d recoveryDrain) Close() error { d.onClose(); return d.Store.Close() }

func TestSupervisorCoverageRecoveryInterruptedSwap(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	srv := startMockExtensionReleaseServer(t, "example/recovery", "v0.1.0", "0.1.0", "bridge", []byte(supervisorHealthyWorker), false)
	defer srv.Close()
	pm := PackageManager{Store: s.pkgStore, StateDir: s.stateDir}
	result, err := pm.Install(ctx, InstallPackageOptions{Spec: "example/recovery@v0.1.0", Enabled: true, APIBaseURL: srv.URL, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := result.Record
	for _, test := range []struct {
		cause string
		prior *InstalledExtensionRecord
	}{
		{"lost-lease", nil},
		{"uninstalled", &InstalledExtensionRecord{Name: rec.Name}},
		{"closed", &InstalledExtensionRecord{Name: rec.Name, Version: "0.0.9"}},
	} {
		t.Run(test.cause, func(t *testing.T) {
			life, cancel := context.WithCancel(ctx)
			defer cancel()
			w := &managedWorker{name: rec.Name, record: test.prior, configDigest: "old"}
			s.workers[w.name] = w
			if !s.ensureLease(ctx, w) {
				t.Fatal("lease unavailable")
			}
			defer s.releaseLease(ctx, w)
			drained := false
			oldHost := NewExtensionHost(HostOptions{Store: recoveryDrain{Store: NewMemoryExtensionStore(), onClose: func() {
				drained = true
				switch test.cause {
				case "lost-lease":
					s.releaseLease(ctx, w)
				case "uninstalled":
					delete(s.workers, w.name)
				case "closed":
					cancel()
				}
			}}})
			w.host = oldHost
			next, err := NewFakeExtension(FakeOptions{Name: rec.Name})
			if err != nil {
				t.Fatal(err)
			}
			s.startOrSwapWorker(ctx, life, w, coverageDriver{extension: next}, rec, recordConfigDigest(rec), true)
			if !drained || w.ext == next || w.host != oldHost || w.configDigest != "old" {
				t.Fatalf("interrupted swap committed: %v %v", w.fsmState, w.lastError)
			}
		})
	}
}

func TestSupervisorCoverageRecoveryReplacedWorker(t *testing.T) {
	ctx := t.Context()
	s := coverageSupervisor(t, "local")
	srv := startMockExtensionReleaseServer(t, "example/replacement", "v0.1.0", "0.1.0", "bridge", []byte(supervisorHealthyWorker), false)
	defer srv.Close()
	pm := PackageManager{Store: s.pkgStore, StateDir: s.stateDir}
	result, err := pm.Install(ctx, InstallPackageOptions{Spec: "example/replacement@v0.1.0", Enabled: false, APIBaseURL: srv.URL, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	name := result.Record.Name
	base := s.js.JS
	sub, err := s.js.Conn.SubscribeSync(nats.NewInbox())
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	type controlStatus struct {
		OK   bool   `json:"ok"`
		Code string `json:"code"`
	}
	request := func(op string) controlStatus {
		t.Helper()
		subject, err := natsutil.ExtensionControlSubject("suptest", name, op)
		if err != nil {
			t.Fatal(err)
		}
		s.handleControlMessage(&nats.Msg{Subject: subject, Sub: sub, Reply: sub.Subject})
		msg, err := sub.NextMsg(3 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var reply controlStatus
		if err := json.Unmarshal(msg.Data, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	for _, op := range []string{"restart", "unquarantine", "drain"} {
		bucket := s.buckets.Registry
		if op == "drain" {
			bucket = s.buckets.Leases
		}
		old := &managedWorker{name: name, fsmState: FSMBackoff, lastError: "old"}
		current := &managedWorker{name: name, fsmState: FSMReady}
		s.workers[name] = old
		s.js.JS = recoveryReadContext{JetStreamContext: base, bucket: bucket, afterRead: func() {
			s.mu.Lock()
			s.workers[name] = current
			s.mu.Unlock()
		}}
		reply := request(op)
		s.js.JS = base
		if reply.OK || reply.Code != "not_found" || s.workers[name] != current || current.fsmState != FSMReady || old.lastError != "old" {
			t.Fatalf("%s applied to a different generation: %+v", op, reply)
		}
	}
	for _, initial := range []FSMState{FSMBackoff, FSMStopped} {
		w := &managedWorker{name: name, fsmState: initial, lastError: "old", consecutiveFailures: 2}
		s.workers[name] = w
		if reply := request("unquarantine"); !reply.OK || w.fsmState != FSMStopped || w.lastError != "" || w.consecutiveFailures != 0 {
			t.Fatalf("disabled worker resumed from %v: %+v", initial, reply)
		}
	}
}
