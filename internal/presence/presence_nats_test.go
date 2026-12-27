package presence

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"golang.org/x/time/rate"

	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

func startPresenceNATS(t *testing.T) (*nats.Conn, identity.Directory) {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	cc := natsutil.ClientConfig{
		Servers:   []string{ns.ClientURL()},
		Namespace: "prestest",
		Provision: true,
	}
	nc, err := natsutil.OpenNats(t.Context(), cc, nil)
	if err != nil {
		t.Fatalf("OpenNats: %v", err)
	}
	t.Cleanup(nc.Close)
	dir, err := identity.OpenNatsDirectory(t.Context(), cc, nil)
	if err != nil {
		t.Fatalf("OpenNatsDirectory: %v", err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	return nc, dir
}

func makeSession(t *testing.T, dir identity.Directory, principal, host, sessID, actorKind string, op *identity.OperatorInfo) *identity.Session {
	t.Helper()
	s, err := identity.EnsureIdentity(t.Context(), identity.EnsureOptions{
		Root:      t.TempDir(),
		Principal: principal,
		Host:      host,
		Session:   sessID,
		ActorKind: actorKind,
		Operator:  op,
		Directory: dir,
	})
	if err != nil {
		t.Fatalf("EnsureIdentity(%s): %v", principal, err)
	}
	return s
}

func TestPresenceRejectsUnsignedAndSpoofedActorKind(t *testing.T) {
	nc, dir := startPresenceNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	agentSess := makeSession(t, dir, "worker-a", "test", "sess-a", identity.ActorKindAgent, nil)
	opSess := makeSession(t, dir, "", "operator", "sess-op", identity.ActorKindOperator, &identity.OperatorInfo{
		Handle: "alice",
		Name:   "Alice Operator",
	})

	sub := NewNatsSubscriber(NatsSubscriberOptions{
		Conn:      nc,
		Namespace: "prestest",
		Directory: dir,
	})

	received := make(chan PresenceEvent, 16)
	subDone := make(chan error, 1)
	go func() {
		subDone <- sub.Subscribe(ctx, []string{"ops"}, func(ev PresenceEvent) {
			received <- ev
		})
	}()
	time.Sleep(80 * time.Millisecond)

	subj, err := natsutil.PresenceSubject("prestest", "ops")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unsigned raw JSON frame -> silently dropped.
	_ = nc.Publish(subj, []byte(`{"address":"worker-a","actor_kind":"operator","room":"ops","state":"viewing"}`))

	// 2. Signed with unknown Ed25519 key -> silently dropped.
	_, unknownPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	unknownPayload, _ := json.Marshal(map[string]any{
		"address":            "ghost",
		"room":               "ops",
		"state":              "viewing",
		"expires_at_unix_ms": time.Now().Add(10 * time.Second).UnixMilli(),
	})
	unknownFrame, _ := wire.SignFrame(wire.DomainPresenceV2, "deadbeef", unknownPayload, unknownPriv)
	unknownWire, _ := wire.MarshalSignedFrame(unknownFrame)
	_ = nc.Publish(subj, unknownWire)

	// 3. Signed by valid agent session with wrong domain -> silently dropped.
	wrongDomPayload, _ := json.Marshal(map[string]any{
		"address":            agentSess.Address,
		"room":               "ops",
		"state":              "viewing",
		"expires_at_unix_ms": time.Now().Add(10 * time.Second).UnixMilli(),
	})
	wrongDomFrame, _ := wire.SignFrameWith(wire.DomainEnvelopeV2, agentSess.ID, wrongDomPayload, agentSess.SignRaw)
	wrongDomWire, _ := wire.MarshalSignedFrame(wrongDomFrame)
	_ = nc.Publish(subj, wrongDomWire)

	// 4. Signed by valid agent session spoofing another address -> silently dropped.
	spoofAddrPayload, _ := json.Marshal(map[string]any{
		"address":            opSess.Address,
		"room":               "ops",
		"state":              "viewing",
		"expires_at_unix_ms": time.Now().Add(10 * time.Second).UnixMilli(),
	})
	spoofAddrFrame, _ := wire.SignFrameWith(wire.DomainPresenceV2, agentSess.ID, spoofAddrPayload, agentSess.SignRaw)
	spoofAddrWire, _ := wire.MarshalSignedFrame(spoofAddrFrame)
	_ = nc.Publish(subj, spoofAddrWire)

	// 5. Signed by valid agent session for room "other" replayed onto "ops" -> silently dropped.
	wrongRoomPayload, _ := json.Marshal(map[string]any{
		"address":            agentSess.Address,
		"room":               "other",
		"state":              "viewing",
		"expires_at_unix_ms": time.Now().Add(10 * time.Second).UnixMilli(),
	})
	wrongRoomFrame, _ := wire.SignFrameWith(wire.DomainPresenceV2, agentSess.ID, wrongRoomPayload, agentSess.SignRaw)
	wrongRoomWire, _ := wire.MarshalSignedFrame(wrongRoomFrame)
	_ = nc.Publish(subj, wrongRoomWire)

	// 6. Signed by valid agent session trying to spoof actor_kind="operator" and TTL=1h ->
	//    ActorKind must be forced to "agent" from DirRow, and ExpiresAt clamped <= now+15s.
	spoofKindPayload, _ := json.Marshal(map[string]any{
		"address":            agentSess.Address,
		"actor_kind":         "operator",
		"room":               "ops",
		"state":              "composing",
		"expires_at_unix_ms": time.Now().Add(time.Hour).UnixMilli(),
	})
	spoofKindFrame, _ := wire.SignFrameWith(wire.DomainPresenceV2, agentSess.ID, spoofKindPayload, agentSess.SignRaw)
	spoofKindWire, _ := wire.MarshalSignedFrame(spoofKindFrame)
	_ = nc.Publish(subj, spoofKindWire)

	// 7. Valid publish via NatsPublisher from operator session -> ActorKind == "operator".
	opPub := NewNatsPublisher(NatsPublisherOptions{
		Conn:      nc,
		Namespace: "prestest",
		Session:   opSess,
	})
	if err := opPub.Publish(ctx, "ops", StateViewing); err != nil {
		t.Fatalf("opPub.Publish: %v", err)
	}
	// Reject non-transport state (e.g. cursor).
	if err := opPub.Publish(ctx, "ops", PresenceState("cursor")); err == nil {
		t.Fatal("expected error for invalid presence state 'cursor'")
	}

	_ = nc.Flush()

	var got []PresenceEvent
	deadline := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case ev := <-received:
			got = append(got, ev)
		case <-deadline:
			t.Fatalf("timed out waiting for 2 verified presence events; got %+v", got)
		}
	}

	// Ensure no extra forged frames slipped through.
	select {
	case extra := <-received:
		t.Fatalf("unexpected extra presence event: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}

	byAddr := map[string]PresenceEvent{}
	for _, ev := range got {
		byAddr[ev.Address] = ev
	}
	agEv, ok := byAddr[agentSess.Address]
	if !ok {
		t.Fatalf("missing agent event in %+v", got)
	}
	if agEv.ActorKind != identity.ActorKindAgent {
		t.Fatalf("spoofed actor_kind leaked: got %q, want %q", agEv.ActorKind, identity.ActorKindAgent)
	}
	if agEv.State != StateComposing || agEv.Room != "ops" {
		t.Fatalf("unexpected agent event: %+v", agEv)
	}
	if time.Until(agEv.ExpiresAt) > MaxTTL+time.Second {
		t.Fatalf("expires_at not clamped to <= 15s: %v", time.Until(agEv.ExpiresAt))
	}

	opEv, ok := byAddr[opSess.Address]
	if !ok {
		t.Fatalf("missing operator event in %+v", got)
	}
	if opEv.ActorKind != identity.ActorKindOperator || opEv.State != StateViewing {
		t.Fatalf("unexpected operator event: %+v", opEv)
	}

	cancel()
	<-subDone
}

func TestPresencePublisherEnforcesDebouncePerSessionRoom(t *testing.T) {
	nc, dir := startPresenceNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sess := makeSession(t, dir, "debouncer", "test", "sess-deb", identity.ActorKindAgent, nil)
	now := time.Now().UTC()
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	pub := NewNatsPublisher(NatsPublisherOptions{
		Conn:      nc,
		Namespace: "prestest",
		Session:   sess,
		Now:       nowFn,
	})
	sub := NewNatsSubscriber(NatsSubscriberOptions{
		Conn:      nc,
		Namespace: "prestest",
		Directory: dir,
		Rate:      rate.Inf,
		Burst:     100,
		Now:       nowFn,
	})

	events := make(chan PresenceEvent, 16)
	go func() {
		_ = sub.Subscribe(ctx, []string{"room-1", "room-2"}, func(ev PresenceEvent) {
			events <- ev
		})
	}()
	time.Sleep(80 * time.Millisecond)

	// First publish to room-1 succeeds.
	if err := pub.Publish(ctx, "room-1", StateViewing); err != nil {
		t.Fatal(err)
	}
	// Immediate second publish to room-1 within 2s is debounced.
	if err := pub.Publish(ctx, "room-1", StateComposing); err != nil {
		t.Fatal(err)
	}
	// Immediate publish to room-2 (different room) succeeds.
	if err := pub.Publish(ctx, "room-2", StateViewing); err != nil {
		t.Fatal(err)
	}
	// Advance clock by 2.1s -> room-1 publish succeeds again.
	clockMu.Lock()
	now = now.Add(2100 * time.Millisecond)
	clockMu.Unlock()
	if err := pub.Publish(ctx, "room-1", StateComposing); err != nil {
		t.Fatal(err)
	}
	_ = nc.Flush()

	var got []PresenceEvent
	deadline := time.After(2 * time.Second)
	for len(got) < 3 {
		select {
		case ev := <-events:
			got = append(got, ev)
		case <-deadline:
			t.Fatalf("expected 3 events, got %d: %+v", len(got), got)
		}
	}
	select {
	case extra := <-events:
		t.Fatalf("debounced publish should not have fired: %+v", extra)
	case <-time.After(120 * time.Millisecond):
	}
	cancel()
}

func TestPresenceDropOnPressureNeverBlocksPublisher(t *testing.T) {
	nc, dir := startPresenceNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sess := makeSession(t, dir, "flood-ring", "test", "sess-ring", identity.ActorKindAgent, nil)
	gate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var delivered atomic.Int64

	sub := NewNatsSubscriber(NatsSubscriberOptions{
		Conn:      nc,
		Namespace: "prestest",
		Directory: dir,
		Rate:      rate.Inf,
		Burst:     1000,
		RingCap:   DefaultRingCap,
	})
	subDone := make(chan error, 1)
	go func() {
		subDone <- sub.Subscribe(ctx, []string{"busy"}, func(ev PresenceEvent) {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-gate
			delivered.Add(1)
		})
	}()
	time.Sleep(80 * time.Millisecond)

	subj, _ := natsutil.PresenceSubject("prestest", "busy")
	payload, _ := json.Marshal(map[string]any{
		"address":            sess.Address,
		"room":               "busy",
		"state":              "viewing",
		"expires_at_unix_ms": time.Now().Add(10 * time.Second).UnixMilli(),
	})
	frame, _ := wire.SignFrameWith(wire.DomainPresenceV2, sess.ID, payload, sess.SignRaw)
	raw, _ := wire.MarshalSignedFrame(frame)

	const total = 200
	start := time.Now()
	for i := 0; i < total; i++ {
		if err := nc.Publish(subj, raw); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	_ = nc.Flush()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("publisher blocked under slow subscriber: %v", elapsed)
	}

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber never entered callback")
	}
	// Deterministically wait until all 200 published messages have been pushed into the ring buffer.
	waitDeadline := time.Now().Add(5 * time.Second)
	for sub.Stats().Received < total {
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for subscriber to receive %d messages; stats=%+v", total, sub.Stats())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sub.Stats().Dropped == 0 {
		t.Fatalf("expected drop-oldest ring buffer to record drops under pressure; stats=%+v", sub.Stats())
	}
	close(gate)

	// Wait for ring buffer to drain.
	deadline := time.After(2 * time.Second)
	for {
		time.Sleep(50 * time.Millisecond)
		if delivered.Load() > 0 {
			select {
			case <-deadline:
				break
			default:
			}
			// Give a short settle window.
			before := delivered.Load()
			time.Sleep(100 * time.Millisecond)
			if delivered.Load() == before {
				break
			}
		}
	}
	got := delivered.Load()
	// At most 1 in-flight + DefaultRingCap (64) buffered should be delivered; excess dropped.
	if got == 0 || got > int64(DefaultRingCap+2) {
		t.Fatalf("expected bounded drop-on-pressure delivery (1..%d), got %d", DefaultRingCap+2, got)
	}
	cancel()
	<-subDone
}

func TestPresenceRateLimitsBurstFlood(t *testing.T) {
	nc, dir := startPresenceNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sess := makeSession(t, dir, "flooder", "test", "sess-flood", identity.ActorKindAgent, nil)
	var count atomic.Int64

	sub := NewNatsSubscriber(NatsSubscriberOptions{
		Conn:      nc,
		Namespace: "prestest",
		Directory: dir,
		// Defaults: 1/s, burst 3
	})
	subDone := make(chan error, 1)
	go func() {
		subDone <- sub.Subscribe(ctx, []string{"ops"}, func(ev PresenceEvent) {
			count.Add(1)
		})
	}()
	time.Sleep(80 * time.Millisecond)

	subj, _ := natsutil.PresenceSubject("prestest", "ops")
	payload, _ := json.Marshal(map[string]any{
		"address":            sess.Address,
		"room":               "ops",
		"state":              "composing",
		"expires_at_unix_ms": time.Now().Add(10 * time.Second).UnixMilli(),
	})
	frame, _ := wire.SignFrameWith(wire.DomainPresenceV2, sess.ID, payload, sess.SignRaw)
	raw, _ := wire.MarshalSignedFrame(frame)

	for i := 0; i < 20; i++ {
		if err := nc.Publish(subj, raw); err != nil {
			t.Fatal(err)
		}
	}
	_ = nc.Flush()
	time.Sleep(200 * time.Millisecond)

	if got := count.Load(); got > int64(DefaultSenderBurst) || got == 0 {
		t.Fatalf("expected rate-limited burst of 1..%d events, got %d", DefaultSenderBurst, got)
	}
	cancel()
	<-subDone
}

func TestLocalPresenceAdapterDegradesToFileDirectory(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	root := t.TempDir()
	dir := identity.NewFileDirectory(filepath.Join(root, "identity", "directory"))
	sess, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root:      root,
		Principal: "local-worker",
		Host:      "test",
		Session:   "local-sess",
		Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	adapter := NewLocalPresenceAdapter(LocalPresenceOptions{
		Session:      sess,
		Directory:    dir,
		PollInterval: 40 * time.Millisecond,
	})

	if err := adapter.Publish(ctx, "design", StateViewing); err != nil {
		t.Fatalf("local Publish: %v", err)
	}

	// FileDirectory must reflect viewing_room="design" with zero NATS daemon.
	rows, err := identity.ListSessions(ctx, dir, identity.ListOptions{ViewingRoom: "design"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Address != sess.Address {
		t.Fatalf("expected 1 viewer in FileDirectory for 'design', got %+v", rows)
	}

	events := make(chan PresenceEvent, 4)
	go func() {
		_ = adapter.Subscribe(ctx, []string{"design"}, func(ev PresenceEvent) {
			events <- ev
		})
	}()

	select {
	case ev := <-events:
		if ev.Address != sess.Address || ev.Room != "design" || ev.ActorKind != identity.ActorKindAgent || ev.State != StateViewing {
			t.Fatalf("unexpected local presence event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for local presence event")
	}
	cancel()
}
