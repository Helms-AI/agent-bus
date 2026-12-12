package extensions

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/authority"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/events"
	agentbusv2 "github.com/ryanhelms/agent-bus/internal/gen/agentbus/v2"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/protocol"
	"github.com/ryanhelms/agent-bus/internal/wire"
)

func startExtTestNats(t testing.TB) (string, func()) {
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
		t.Fatal("nats-server not ready")
	}
	return ns.ClientURL(), ns.Shutdown
}

func makeTestEnv(t *testing.T, id, from, to, subject, body string, via ...string) *envelope.Envelope {
	t.Helper()
	env, err := envelope.CreateEnvelope(envelope.CreateInput{
		ID:      id,
		From:    from,
		To:      to,
		Marker:  "STATUS",
		Subject: subject,
		Body:    body,
		Via:     via,
		TS:      "2026-06-01T12:00:00.000Z",
	})
	if err != nil {
		t.Fatalf("CreateEnvelope: %v", err)
	}
	return env
}

func TestExtensionStoresConformanceAndKV(t *testing.T) {
	url, stopBroker := startExtTestNats(t)
	defer stopBroker()
	ctx := context.Background()

	kvStore, err := NewKVExtensionStore(ctx, KVStoreOptions{
		ClientConfig: natsutil.ClientConfig{Servers: []string{url}, Bucket: "TEST_EXT_KV", Provision: true},
	})
	if err != nil {
		t.Fatalf("NewKVExtensionStore: %v", err)
	}
	defer func() { _ = kvStore.Close() }()

	stores := []struct {
		name string
		s    Store
	}{
		{"memory", NewMemoryExtensionStore()},
		{"file", NewFileExtensionStore(t.TempDir(), false)},
		{"kv", kvStore},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.s
			seq5 := uint64(5)
			cp, err := s.SetCheckpoint(ctx, "tap-a", &seq5, map[string]string{"room": "c1"})
			if err != nil || cp.Seq != 5 || cp.Cursors["room"] != "c1" {
				t.Fatalf("SetCheckpoint: %+v err=%v", cp, err)
			}
			gotCP, err := s.GetCheckpoint(ctx, "tap-a")
			if err != nil || gotCP.Seq != 5 {
				t.Fatalf("GetCheckpoint: %+v err=%v", gotCP, err)
			}
			if err := s.SetPaused(ctx, "tap-a", true); err != nil {
				t.Fatal(err)
			}
			if p, _ := s.IsPaused(ctx, "tap-a"); !p {
				t.Fatal("expected paused")
			}
			if err := s.SetPaused(ctx, "tap-a", false); err != nil {
				t.Fatal(err)
			}
			if p, _ := s.IsPaused(ctx, "tap-a"); p {
				t.Fatal("expected unpaused")
			}
			if err := s.MarkInboundSeen(ctx, "tap-a", "msg-1"); err != nil {
				t.Fatal(err)
			}
			if seen, _ := s.HasInboundSeen(ctx, "tap-a", "msg-1"); !seen {
				t.Fatal("expected HasInboundSeen=true")
			}
			rec, _ := NormalizeDeadLetter("tap-a", &BackboneEvent{Seq: &seq5, Kind: "post"}, buserr.New("webhook_delivery_failed", "bad"), 2, "", "")
			if _, err := s.AddDeadLetter(ctx, "tap-a", rec); err != nil {
				t.Fatal(err)
			}
			dlq, err := s.ListDeadLetters(ctx, "tap-a", 10)
			if err != nil || len(dlq) != 1 || dlq[0].ID != rec.ID {
				t.Fatalf("ListDeadLetters: %+v err=%v", dlq, err)
			}
			if ok, err := s.RemoveDeadLetter(ctx, "tap-a", rec.ID); err != nil || !ok {
				t.Fatalf("RemoveDeadLetter: ok=%v err=%v", ok, err)
			}
			if _, err := s.ClearDeadLetters(ctx, "tap-a"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWebhookSSRFSigningAndBatch(t *testing.T) {
	// SSRF checks
	if _, err := ValidateEndpointURL("http://example.com/hook", false, false); !buserr.HasCode(err, "invalid_url") {
		t.Fatalf("expected invalid_url for plain http without allow_http, got %v", err)
	}
	if _, err := ValidateEndpointURL("https://10.0.0.5/hook", false, false); !buserr.HasCode(err, "ssrf_blocked") {
		t.Fatalf("expected ssrf_blocked for private IP, got %v", err)
	}
	if _, err := ValidateEndpointURL("https"+"://u:p@example.com/hook", false, false); !buserr.HasCode(err, "invalid_url") {
		t.Fatalf("expected invalid_url for embedded creds, got %v", err)
	}

	var mu sync.Mutex
	var gotSigs []string
	var gotHeaders []string
	var gotBodies []map[string]any
	key := "webhook-hmac-signing-key-test"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		sig := r.Header.Get("X-Agent-Bus-Signature-256")
		ts := r.Header.Get("X-Agent-Bus-Timestamp")
		evHdr := r.Header.Get("X-Agent-Bus-Event")
		maxSkew := 300
		if !VerifyWebhookSignature(body, ts, sig, key, &maxSkew, time.Now()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		mu.Lock()
		gotSigs = append(gotSigs, sig)
		gotHeaders = append(gotHeaders, evHdr)
		gotBodies = append(gotBodies, parsed)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ext, err := NewWebhookExtension(WebhookOptions{
		Name:         "hook-a",
		Mode:         ModeReplicate,
		URL:          srv.URL + "/events",
		HealthURL:    srv.URL + "/health",
		SecretEnv:    "WH_KEY",
		Env:          map[string]string{"WH_KEY": key},
		AllowHTTP:    true,
		AllowPrivate: true,
		BatchSize:    2,
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebhookExtension: %v", err)
	}
	ctx := context.Background()
	h, err := ext.Health(ctx)
	if err != nil || h["ok"] != true {
		t.Fatalf("Health: %+v err=%v", h, err)
	}
	s1, s2 := uint64(1), uint64(2)
	res, err := ext.OnBatch(ctx, []BackboneEvent{
		{Seq: &s1, Kind: "post", Envelope: makeTestEnv(t, "e1", "a", "b", "s1", "hello")},
		{Seq: &s2, Kind: "post", Envelope: makeTestEnv(t, "e2", "a", "b", "s2", "world")},
	}, ExtensionContext{})
	if err != nil || res["delivered"] != 2 {
		t.Fatalf("OnBatch: %+v err=%v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotSigs) != 1 || gotHeaders[0] != "batch" || int(gotBodies[0]["count"].(float64)) != 2 {
		t.Fatalf("unexpected webhook deliveries: hdrs=%v bodies=%v", gotHeaders, gotBodies)
	}
}

func TestSubprocessHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SUBPROCESS_HELPER") != "1" {
		return
	}
	// Check secret leakage: secret var must NEVER appear unless allowlisted
	leakedSecret := os.Getenv("NON_ALLOWLISTED_SECRET")

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal([]byte(sc.Text()), &req) != nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocol_version": SubprocessProtocolVersion,
				"batch":            true,
				"poll_inbound":     false,
				"capabilities": map[string]any{
					"replicate": true, "ingest": false, "rooms": true, "tap": false, "ui_enhance": false,
				},
			}
		case "event", "eventBatch":
			result = map[string]any{"ok": true, "leaked": leakedSecret != ""}
		case "health":
			result = map[string]any{"ok": true, "worker": "ok", "leaked": leakedSecret != ""}
		case "shutdown":
			out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"bye": true}})
			_, _ = os.Stdout.Write(append(out, '\n'))
			os.Exit(0)
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		_, _ = os.Stdout.Write(append(out, '\n'))
	}
	os.Exit(0)
}

func TestSubprocessPinEnvIsolationAndLifecycle(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binBytes, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binBytes)
	actualHex := hex.EncodeToString(sum[:])

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Wrong SHA256 pin fails closed
	badSub, err := NewSubprocessExtension(SubprocessOptions{
		Name:    "sub-bad",
		Mode:    ModeReplicate,
		Command: exe,
		Args:    []string{"-test.run=^TestSubprocessHelperProcess$"},
		SHA256:  strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := badSub.Start(ctx, ExtensionContext{}); !buserr.HasCode(err, "digest_mismatch") {
		t.Fatalf("expected digest_mismatch on wrong pin, got %v", err)
	}

	// Correct pin starts, strips un-allowlisted secret env vars, handles batch & health, shuts down cleanly
	sub, err := NewSubprocessExtension(SubprocessOptions{
		Name:    "sub-ok",
		Mode:    ModeReplicate,
		Command: exe,
		Args:    []string{"-test.run=^TestSubprocessHelperProcess$"},
		SHA256:  actualHex,
		EnvVars: []string{"GO_WANT_SUBPROCESS_HELPER"},
		Env: map[string]string{
			"PATH":                    os.Getenv("PATH"),
			"GO_WANT_SUBPROCESS_HELPER": "1",
			"NON_ALLOWLISTED_SECRET":  "must-not-be-inherited",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(ctx, ExtensionContext{Backbone: "nats"}); err != nil {
		t.Fatalf("Subprocess.Start: %v", err)
	}
	defer func() { _ = sub.Stop(context.Background()) }()

	h, err := sub.Health(ctx)
	if err != nil || h["ok"] != true || h["leaked"] != false {
		t.Fatalf("unexpected health or env leak: %+v err=%v", h, err)
	}
	seq1 := uint64(1)
	res, err := sub.OnEvent(ctx, BackboneEvent{Seq: &seq1, Kind: "post", Envelope: makeTestEnv(t, "e1", "a", "b", "subj", "hi")}, ExtensionContext{})
	if err != nil || res["ok"] != true || res["leaked"] != false {
		t.Fatalf("unexpected OnEvent result: %+v err=%v", res, err)
	}
}

func TestExtensionHostOneShotHealthProbesSubprocessExtension(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binBytes, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binBytes)
	actualHex := hex.EncodeToString(sum[:])

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subOK, err := NewSubprocessExtension(SubprocessOptions{
		Name:    "sub-oneshot",
		Mode:    ModeReplicate,
		Command: exe,
		Args:    []string{"-test.run=^TestSubprocessHelperProcess$"},
		SHA256:  actualHex,
		EnvVars: []string{"GO_WANT_SUBPROCESS_HELPER"},
		Env: map[string]string{
			"PATH":                      os.Getenv("PATH"),
			"GO_WANT_SUBPROCESS_HELPER": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hostOK := NewExtensionHost(HostOptions{
		Store: NewMemoryExtensionStore(),
	})
	if err := hostOK.Register(subOK); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hostOK.Close(context.Background()) }()

	// Calling Health() directly without Start() (matching `agent-bus extension health` and MCP `extension_health`)
	// must ephemerally verify SHA-256 + initialize + probe health + shut down cleanly.
	rep, err := hostOK.Health(ctx)
	if err != nil {
		t.Fatalf("hostOK.Health: %v", err)
	}
	if rep["ok"] != true {
		t.Fatalf("expected hostOK.Health ok=true, got %+v", rep)
	}

	// Bad SHA-256 pin must fail closed with digest_mismatch.
	subBad, err := NewSubprocessExtension(SubprocessOptions{
		Name:    "sub-bad-oneshot",
		Mode:    ModeReplicate,
		Command: exe,
		Args:    []string{"-test.run=^TestSubprocessHelperProcess$"},
		SHA256:  strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	hostBad := NewExtensionHost(HostOptions{
		Store: NewMemoryExtensionStore(),
	})
	if err := hostBad.Register(subBad); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hostBad.Close(context.Background()) }()

	repBad, err := hostBad.Health(ctx)
	if err != nil {
		t.Fatalf("hostBad.Health: %v", err)
	}
	if repBad["ok"] != false {
		t.Fatalf("expected hostBad.Health ok=false, got %+v", repBad)
	}
	extsBad, _ := repBad["extensions"].(map[string]any)
	itemBad, _ := extsBad["sub-bad-oneshot"].(map[string]any)
	if itemBad["code"] != "digest_mismatch" {
		t.Fatalf("expected digest_mismatch for bad pin, got %+v", itemBad)
	}
}

func TestExtensionHostNatsTailCircuitDLQAndBridge(t *testing.T) {
	url, stopBroker := startExtTestNats(t)
	defer stopBroker()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Boot Authority + NatsAdapter + publish canonical message onto ABUS_<ns>
	ns := "exttestns"
	dir := identity.NewFileDirectory(t.TempDir())
	protoRoot := t.TempDir()
	_, _ = protocol.InitKeys(protoRoot, nil)
	reg, _ := protocol.OpenRegistry(protocol.RegistryOptions{Root: protoRoot, Publishers: []string{"owner"}})
	defer func() { _ = reg.Close() }()
	protoRT := protocol.OpenRuntime(reg)

	sessA, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root:      t.TempDir(),
		CWD:       t.TempDir(),
		Host:      "claude",
		Principal: "agent-a",
		Session:   "s-a",
		Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root:      t.TempDir(),
		CWD:       t.TempDir(),
		Host:      "codex",
		Principal: "agent-b",
		Session:   "s-b",
		Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	regMap := map[string]any{
		"agents": map[string]any{
			"agent-a": map[string]any{"may_send": "*", "identity_devices": []string{sessA.Device}},
			"agent-b": map[string]any{"may_send": "*", "identity_devices": []string{sessB.Device}},
		},
	}

	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{url}, Namespace: ns, Provision: true}, nil)
	if err != nil {
		t.Fatalf("OpenJetStream: %v", err)
	}
	defer authJS.Close()

	readyCh := make(chan struct{})
	auth, err := authority.New(authJS, authority.Options{
		Client:          natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision:       true,
		Directory:       dir,
		Registry:        regMap,
		ProtocolRuntime: protoRT,
		OnReady:         func() { close(readyCh) },
	})
	if err != nil {
		t.Fatalf("authority.New: %v", err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	go func() { _ = auth.Serve(serveCtx) }()
	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("authority not ready")
	}
	defer func() { _ = auth.Drain(2 * time.Second) }()

	adA, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     sessA.Principal,
		Principal: sessA.Principal,
		Identity:  sessA,
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adA.Close() }()

	signedEnv, err := sessA.SignEnvelope(makeTestEnv(t, "ev-1", sessA.Principal, sessB.Principal, "hello", "from nats"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adA.Send(ctx, signedEnv, adapters.SendOptions{Recipients: []string{sessB.Principal}}); err != nil {
		t.Fatalf("adA.Send: %v", err)
	}

	// Host with Wiretap + failing FakeExtension (trips circuit + DLQ) + Bridge FakeExtension + Runtime events
	tapPath := filepath.Join(t.TempDir(), "wiretap.ndjson")
	tapExt, err := NewWiretapExtension(WiretapOptions{Name: "tap", Mode: ModeTap, Path: tapPath})
	if err != nil {
		t.Fatal(err)
	}

	failMode := true
	flakyExt, err := NewFakeExtension(FakeOptions{
		Name: "flaky",
		Mode: ModeReplicate,
		FailOn: func(BackboneEvent) error {
			if failMode {
				return buserr.New("network", "downstream down")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	bridgeExt, err := NewFakeExtension(FakeOptions{Name: "bridge", Mode: ModeBridge})
	if err != nil {
		t.Fatal(err)
	}

	evBus := events.NewBus()
	host := NewExtensionHost(HostOptions{
		EventSource:          NewNatsEventSource(NatsEventSourceOptions{Name: "nats", Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: ns}, Identity: sessA}),
		Store:                NewMemoryExtensionStore(),
		Protocol:             protoRT,
		Identity:             sessA,
		Events:               evBus,
		AttachRuntimeOnStart: true,
		PollInterval:         40 * time.Millisecond,
		MaxRetries:           1,
		RetryBaseDelay:       1 * time.Millisecond,
		CircuitThreshold:     2,
		CircuitCooldown:      10 * time.Millisecond,
	})
	if err := host.Register(tapExt); err != nil {
		t.Fatal(err)
	}
	if err := host.Register(flakyExt); err != nil {
		t.Fatal(err)
	}
	if err := host.Register(bridgeExt); err != nil {
		t.Fatal(err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("host.Start: %v", err)
	}
	defer func() { _ = host.Close(context.Background()) }()

	// Wait for SyncOnce retries to exhaust & DLQ flakyExt
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = host.SyncOnce(ctx)
		dlq, _ := host.store.ListDeadLetters(ctx, "flaky", 10)
		recs, _ := tapExt.ReadSink()
		if len(dlq) == 1 && len(recs) >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	recs, err := tapExt.ReadSink()
	if err != nil || len(recs) == 0 {
		t.Fatalf("expected wiretap record, got recs=%d err=%v", len(recs), err)
	}
	dlq, _ := host.store.ListDeadLetters(ctx, "flaky", 10)
	if len(dlq) != 1 {
		t.Fatalf("expected 1 dead letter for flaky, got %d", len(dlq))
	}

	// Recover endpoint and replay DLQ
	failMode = false
	rep, err := host.ReplayDeadLetters(ctx, "flaky", "", 0)
	if err != nil || rep["replayed"] != 1 {
		t.Fatalf("ReplayDeadLetters: %+v err=%v", rep, err)
	}
	if len(flakyExt.Events) != 1 {
		t.Fatalf("expected flakyExt to receive replayed event, got %d", len(flakyExt.Events))
	}

	// SyncOnce publishes inbound messages and drains the resulting NATS posts.
	inEnv := makeTestEnv(t, "inbound-bridge-1", sessA.Principal, sessB.Principal, "from bridge", "inbound body")
	bridgeExt.PushInbound(InboundItem{Envelope: inEnv, SenderKind: "person"})
	if err := host.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	bridgeExt.mu.Lock()
	acked := slices.Clone(bridgeExt.AckedInbound)
	var received []string
	for _, ev := range bridgeExt.Events {
		if ev.Kind == "post" && ev.Envelope != nil {
			received = append(received, ev.Envelope.ID)
		}
	}
	bridgeExt.mu.Unlock()
	host.mu.Lock()
	skipped := host.entries[bridgeExt.Name()].SkipLoop
	host.mu.Unlock()
	if !slices.Equal(acked, []string{inEnv.ID}) || !slices.Equal(received, []string{signedEnv.ID}) || skipped != 1 {
		t.Fatalf("bridge acknowledged %v, received %v, skipped %d loops", acked, received, skipped)
	}

	// Host lifecycle events can also reach the tap. Match each expected event
	// by ID so unrelated records cannot satisfy the delivery assertions.
	note, err := evBus.Emit(events.CreateInput{Type: "custom.note", Source: "test", Data: map[string]any{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	recsAfter, err := tapExt.ReadSink()
	if err != nil {
		t.Fatal(err)
	}
	var bridged, notes int
	for _, rec := range recsAfter {
		switch rec["kind"] {
		case "post":
			raw, err := json.Marshal(rec["envelope"])
			if err != nil {
				t.Fatal(err)
			}
			var post envelope.Envelope
			if err := json.Unmarshal(raw, &post); err != nil {
				t.Fatal(err)
			}
			if post.ID == inEnv.ID {
				if !HasVia(&post, bridgeExt.Name()) || post.Body != inEnv.Body {
					t.Fatalf("incorrect bridged post %s, via %v", post.ID, post.Via)
				}
				bridged++
			}
		case "runtime":
			if rec["id"] == note.ID {
				if rec["event_type"] != note.Type || rec["tier"] != events.TierRuntime || rec["source"] != note.Source || !reflect.DeepEqual(rec["data"], note.Data) {
					t.Fatalf("incorrect runtime note: %+v", rec)
				}
				notes++
			}
		}
	}
	if bridged != 1 || notes != 1 {
		t.Fatalf("expected one bridged post and one runtime note, got %d and %d", bridged, notes)
	}
	st, err := host.Status(ctx)
	if err != nil || st["running"] != true {
		t.Fatalf("unexpected status: %+v err=%v", st, err)
	}
}

func TestDecodeNatsBackboneMsgDualCodec(t *testing.T) {
	pbCodec := wire.NewProtobufV2Codec()
	msgTime := time.Date(2026, 6, 1, 12, 30, 0, 0, time.UTC)

	subj := "release-room"
	updPurpose := "updated purpose"
	envObj := makeTestEnv(t, "post-ev-1", "agent-a", "agent-b", "dual codec subject", "dual codec body")
	envObj.Protocol = &envelope.ProtocolRef{
		ID:       "agent-bus",
		Sequence: 3,
		Revision: "rev-abc",
		Digest:   "dig-123",
	}
	envObj.ProtocolFields = map[string]any{"priority": int64(2), "ready": true}

	pbCases := []struct {
		name  string
		seq   uint64
		pb    *agentbusv2.BackboneEvent
		jsonV map[string]any
		check func(t *testing.T, ev BackboneEvent)
	}{
		{
			name: "post",
			seq:  11,
			pb: &agentbusv2.BackboneEvent{
				V:      2,
				Seq:    11,
				Ts:     envObj.TS,
				Source: "nats",
				Body: &agentbusv2.BackboneEvent_Post{
					Post: &agentbusv2.PostEvent{
						Envelope: wire.EnvelopeToProto(envObj),
						Targets:  []string{"agent-b", "agent-c"},
					},
				},
			},
			jsonV: map[string]any{
				"v":        1,
				"kind":     "post",
				"envelope": envObj,
				"targets":  []string{"agent-b", "agent-c"},
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "post" || ev.Seq == nil || *ev.Seq != 11 || ev.Cursor != natsutil.CursorFor(11) {
					t.Fatalf("post metadata mismatch: %+v", ev)
				}
				if ev.Envelope == nil || ev.Envelope.ID != "post-ev-1" || ev.Envelope.Body != "dual codec body" {
					t.Fatalf("post envelope mismatch: %+v", ev.Envelope)
				}
				if ev.Envelope.Protocol == nil || ev.Envelope.Protocol.Revision != "rev-abc" {
					t.Fatalf("post envelope protocol ref mismatch: %+v", ev.Envelope.Protocol)
				}
				if len(ev.Targets) != 2 || ev.Targets[0] != "agent-b" || ev.Targets[1] != "agent-c" {
					t.Fatalf("post targets mismatch: %v", ev.Targets)
				}
			},
		},
		{
			name: "create",
			seq:  12,
			pb: &agentbusv2.BackboneEvent{
				V:   2,
				Seq: 12,
				Body: &agentbusv2.BackboneEvent_CreateRoom{
					CreateRoom: &agentbusv2.CreateRoomEvent{
						Room: &agentbusv2.Room{
							Name:      "ops-room",
							Owner:     "agent-a",
							Purpose:   "incident coordination",
							Subject:   &subj,
							Private:   true,
							State:     agentbusv2.RoomState_ROOM_STATE_OPEN,
							Refs:      []string{"https://example.test/doc/1"},
							CreatedAt: "2026-06-01T12:00:00.000Z",
						},
					},
				},
			},
			jsonV: map[string]any{
				"v":    1,
				"kind": "create",
				"room": map[string]any{
					"name":       "ops-room",
					"owner":      "agent-a",
					"purpose":    "incident coordination",
					"subject":    subj,
					"private":    true,
					"state":      "open",
					"refs":       []string{"https://example.test/doc/1"},
					"created_at": "2026-06-01T12:00:00.000Z",
				},
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "create" || ev.Room == nil || ev.Room["name"] != "ops-room" || ev.Room["owner"] != "agent-a" {
					t.Fatalf("create room mismatch: %+v", ev)
				}
				if ev.TS != "2026-06-01T12:00:00.000Z" {
					t.Fatalf("create TS = %q, want 2026-06-01T12:00:00.000Z", ev.TS)
				}
				refs, ok := ev.Room["refs"].([]any)
				if !ok || len(refs) != 1 || refs[0] != "https://example.test/doc/1" {
					t.Fatalf("create room refs mismatch: %#v", ev.Room["refs"])
				}
			},
		},
		{
			name: "update",
			seq:  13,
			pb: &agentbusv2.BackboneEvent{
				V:   2,
				Seq: 13,
				Body: &agentbusv2.BackboneEvent_UpdateRoom{
					UpdateRoom: &agentbusv2.UpdateRoomEvent{
						Name: "ops-room",
						Changes: &agentbusv2.RoomUpdateChanges{
							Purpose:      &updPurpose,
							ClearSubject: true,
							ReplaceRefs:  true,
							Refs:         []string{"https://example.test/doc/2"},
						},
					},
				},
			},
			jsonV: map[string]any{
				"v":    1,
				"kind": "update",
				"name": "ops-room",
				"changes": map[string]any{
					"purpose": updPurpose,
					"subject": nil,
					"refs":    []string{"https://example.test/doc/2"},
				},
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "update" || ev.Name != "ops-room" {
					t.Fatalf("update mismatch: %+v", ev)
				}
				ch, ok := ev.Changes.(map[string]any)
				if !ok || ch["purpose"] != updPurpose {
					t.Fatalf("update changes mismatch: %#v", ev.Changes)
				}
				if v, hasSub := ch["subject"]; !hasSub || v != nil {
					t.Fatalf("expected subject=nil on ClearSubject, got %#v", ch)
				}
				refs, ok := ch["refs"].([]any)
				if !ok || len(refs) != 1 || refs[0] != "https://example.test/doc/2" {
					t.Fatalf("update refs mismatch: %#v", ch["refs"])
				}
			},
		},
		{
			name: "members",
			seq:  14,
			pb: &agentbusv2.BackboneEvent{
				V:   2,
				Seq: 14,
				Body: &agentbusv2.BackboneEvent_Members{
					Members: &agentbusv2.MembersEvent{
						Name: "ops-room",
						Changes: []*agentbusv2.MemberChange{
							{Address: "agent-b", Status: "invited"},
							{Address: "agent-c", Status: "member"},
						},
					},
				},
			},
			jsonV: map[string]any{
				"v":       1,
				"kind":    "members",
				"name":    "ops-room",
				"changes": [][]string{{"agent-b", "invited"}, {"agent-c", "member"}},
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "members" || ev.Name != "ops-room" {
					t.Fatalf("members mismatch: %+v", ev)
				}
				rows, ok := ev.Changes.([]any)
				if !ok || len(rows) != 2 {
					t.Fatalf("members changes mismatch: %#v", ev.Changes)
				}
				p0, ok0 := rows[0].([]any)
				p1, ok1 := rows[1].([]any)
				if !ok0 || !ok1 || p0[0] != "agent-b" || p0[1] != "invited" || p1[0] != "agent-c" || p1[1] != "member" {
					t.Fatalf("members change pairs mismatch: %#v", rows)
				}
			},
		},
		{
			name: "archive",
			seq:  15,
			pb: &agentbusv2.BackboneEvent{
				V:   2,
				Seq: 15,
				Body: &agentbusv2.BackboneEvent_ArchiveRoom{
					ArchiveRoom: &agentbusv2.ArchiveRoomEvent{
						Name: "ops-room",
						At:   "2026-06-01T14:00:00.000Z",
					},
				},
			},
			jsonV: map[string]any{
				"v":    1,
				"kind": "archive",
				"name": "ops-room",
				"at":   "2026-06-01T14:00:00.000Z",
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "archive" || ev.Name != "ops-room" || ev.At != "2026-06-01T14:00:00.000Z" || ev.TS != "2026-06-01T14:00:00.000Z" {
					t.Fatalf("archive mismatch: %+v", ev)
				}
			},
		},
		{
			name: "protocol",
			seq:  16,
			pb: &agentbusv2.BackboneEvent{
				V:   2,
				Seq: 16,
				Body: &agentbusv2.BackboneEvent_ProtocolBarrier{
					ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{
						Previous: "rev-0",
						Ref: &agentbusv2.ProtocolRef{
							Id:       "agent-bus",
							Sequence: 4,
							Revision: "rev-1",
							Digest:   "dig-4",
						},
					},
				},
			},
			jsonV: map[string]any{
				"v":        1,
				"kind":     "protocol",
				"previous": "rev-0",
				"ref": map[string]any{
					"id":       "agent-bus",
					"sequence": 4,
					"revision": "rev-1",
					"digest":   "dig-4",
				},
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "protocol" || ev.Previous != "rev-0" {
					t.Fatalf("protocol mismatch: %+v", ev)
				}
				refMap, ok := ev.Ref.(map[string]any)
				if !ok || refMap["id"] != "agent-bus" || refMap["revision"] != "rev-1" || refMap["digest"] != "dig-4" {
					t.Fatalf("protocol ref mismatch: %#v", ev.Ref)
				}
			},
		},
		{
			name: "binding",
			seq:  17,
			pb: &agentbusv2.BackboneEvent{
				V:   2,
				Seq: 17,
				Body: &agentbusv2.BackboneEvent_Binding{
					Binding: &agentbusv2.BindingEvent{
						Endpoint:  "agent-a@host",
						Principal: "agent-a",
					},
				},
			},
			jsonV: map[string]any{
				"v":         1,
				"kind":      "binding",
				"endpoint":  "agent-a@host",
				"principal": "agent-a",
			},
			check: func(t *testing.T, ev BackboneEvent) {
				if ev.Kind != "binding" || ev.Endpoint != "agent-a@host" || ev.Principal != "agent-a" {
					t.Fatalf("binding mismatch: %+v", ev)
				}
			},
		},
	}

	for _, tc := range pbCases {
		t.Run("protobuf_"+tc.name, func(t *testing.T) {
			raw, err := pbCodec.MarshalBackboneEvent(tc.pb)
			if err != nil {
				t.Fatalf("MarshalBackboneEvent: %v", err)
			}
			if !wire.IsProtobufV2(raw) {
				t.Fatalf("expected AB2 magic header, got %x", raw[:min(4, len(raw))])
			}
			ev, err := decodeNatsBackboneMsg(tc.seq, raw, msgTime, "nats")
			if err != nil {
				t.Fatalf("decodeNatsBackboneMsg(protobuf %s): %v", tc.name, err)
			}
			if ev.Source != "nats" {
				t.Fatalf("expected source=nats, got %q", ev.Source)
			}
			tc.check(t, ev)
		})

		t.Run("json_"+tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.jsonV)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			ev, err := decodeNatsBackboneMsg(tc.seq, raw, msgTime, "nats")
			if err != nil {
				t.Fatalf("decodeNatsBackboneMsg(json %s): %v", tc.name, err)
			}
			if ev.Source != "nats" {
				t.Fatalf("expected source=nats, got %q", ev.Source)
			}
			tc.check(t, ev)
		})
	}

	// Corrupt protobuf payload with valid magic prefix fails cleanly.
	corrupt := append([]byte{}, wire.MagicV2[:]...)
	corrupt = append(corrupt, 0xff, 0xff, 0xff, 0xff)
	if _, err := decodeNatsBackboneMsg(99, corrupt, msgTime, "nats"); err == nil {
		t.Fatal("expected error decoding corrupt protobuf-v2 backbone payload")
	}
}

func TestWiretapExtensionProtobufFormatScrubbingAndRecovery(t *testing.T) {
	ctx := context.Background()

	// Format validation
	if _, err := NewWiretapExtension(WiretapOptions{Name: "bad-fmt", Format: "xml"}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for invalid wiretap format, got %v", err)
	}

	sinkPath := filepath.Join(t.TempDir(), "wiretap.ab2")
	wt, err := NewWiretapExtension(WiretapOptions{
		Name:   "tap-proto",
		Mode:   ModeTap,
		Path:   sinkPath,
		Format: WiretapFormatProtobuf,
	})
	if err != nil {
		t.Fatalf("NewWiretapExtension(protobuf): %v", err)
	}
	if wt.Format() != WiretapFormatProtobuf {
		t.Fatalf("Format() = %q, want protobuf", wt.Format())
	}
	if err := wt.SetFormat("invalid"); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config from SetFormat(invalid), got %v", err)
	}
	if err := wt.Start(ctx, ExtensionContext{Backbone: "nats"}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Construct secret-shaped token dynamically (hygiene-safe) to assert scrubbing BEFORE protobuf encoding!
	fakeSecret := "ghp" + "_" + strings.Repeat("Q", 36)
	envWithSecret := makeTestEnv(t, "secret-msg-1", "agent-a", "agent-b", "leak "+fakeSecret, "body with "+fakeSecret)
	envWithSecret.ProtocolFields = map[string]any{"note": "pf " + fakeSecret}

	seq1 := uint64(1)
	seq2 := uint64(2)
	seq3 := uint64(3)
	actor := "agent-a"

	eventsToTap := []BackboneEvent{
		{
			Seq:      &seq1,
			Cursor:   natsutil.CursorFor(seq1),
			Kind:     "post",
			TS:       envWithSecret.TS,
			Source:   "nats",
			Envelope: envWithSecret,
			Targets:  []string{"agent-b"},
		},
		{
			Seq:    &seq2,
			Cursor: natsutil.CursorFor(seq2),
			Kind:   "create",
			TS:     "2026-06-01T12:01:00.000Z",
			Source: "nats",
			Room: map[string]any{
				"name":       "sec-room",
				"owner":      "agent-a",
				"purpose":    "purpose " + fakeSecret,
				"private":    true,
				"state":      "open",
				"created_at": "2026-06-01T12:01:00.000Z",
				"refs":       []string{"https://example.test/r/1"},
			},
		},
		{
			Seq:    &seq3,
			Cursor: natsutil.CursorFor(seq3),
			Kind:   "binding",
			TS:     "2026-06-01T12:02:00.000Z",
			Source: "nats",
			Endpoint:  "agent-a@host",
			Principal: "agent-a",
		},
		{
			// Seq-less runtime event tests evt:<id> dedupe recovery across restarts
			ID:        "rt-evt-99",
			Kind:      "runtime",
			EventType: "extension.started",
			Tier:      "runtime",
			TS:        "2026-06-01T12:03:00.000Z",
			Source:    "extension-host",
			Actor:     &actor,
			Data:      map[string]any{"detail": "seen " + fakeSecret},
		},
	}

	for _, ev := range eventsToTap {
		res, err := wt.OnEvent(ctx, ev, ExtensionContext{Backbone: "nats"})
		if err != nil || res["tapped"] != true {
			t.Fatalf("OnEvent(%s): res=%+v err=%v", ev.Kind, res, err)
		}
	}

	// Verify exact binary framing on disk: [4-byte big-endian uint32 len][AB2\x00 + BackboneEvent MarshalVT]
	rawDisk, err := os.ReadFile(sinkPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", sinkPath, err)
	}
	if bytes.Contains(rawDisk, []byte(fakeSecret)) {
		t.Fatalf("raw secret leaked into binary protobuf wiretap sink!")
	}
	frameCount := 0
	off := 0
	for off < len(rawDisk) {
		if len(rawDisk)-off < 4 {
			t.Fatalf("truncated length header at offset %d", off)
		}
		fLen := int(binary.BigEndian.Uint32(rawDisk[off : off+4]))
		off += 4
		if fLen < 4 || len(rawDisk)-off < fLen {
			t.Fatalf("invalid frame length %d at offset %d (remaining %d)", fLen, off, len(rawDisk)-off)
		}
		frame := rawDisk[off : off+fLen]
		if !wire.IsProtobufV2(frame) {
			t.Fatalf("frame %d missing AB2\\x00 magic prefix: %x", frameCount, frame[:4])
		}
		off += fLen
		frameCount++
	}
	if frameCount != len(eventsToTap) {
		t.Fatalf("expected %d framed protobuf records on disk, got %d", len(eventsToTap), frameCount)
	}

	// Verify ReadSink round-trips all frames cleanly with secrets redacted.
	recs, err := wt.ReadSink()
	if err != nil {
		t.Fatalf("ReadSink(protobuf): %v", err)
	}
	if len(recs) != len(eventsToTap) {
		t.Fatalf("ReadSink returned %d records, want %d", len(recs), len(eventsToTap))
	}
	if recs[0]["kind"] != "post" {
		t.Fatalf("recs[0].kind = %v, want post", recs[0]["kind"])
	}
	envMap, ok := recs[0]["envelope"].(map[string]any)
	if !ok {
		t.Fatalf("expected recs[0].envelope to be map[string]any, got %T", recs[0]["envelope"])
	}
	bodyStr, _ := envMap["body"].(string)
	if strings.Contains(bodyStr, fakeSecret) || !strings.Contains(bodyStr, "[redacted") {
		t.Fatalf("expected scrubbed envelope body in ReadSink, got %q", bodyStr)
	}
	roomMap, _ := recs[1]["room"].(map[string]any)
	if purp, _ := roomMap["purpose"].(string); strings.Contains(purp, fakeSecret) || !strings.Contains(purp, "[redacted") {
		t.Fatalf("expected scrubbed room purpose in ReadSink, got %q", purp)
	}
	if recs[2]["kind"] != "binding" || recs[2]["endpoint"] != "agent-a@host" {
		t.Fatalf("unexpected binding record: %+v", recs[2])
	}
	if recs[3]["kind"] != "runtime" || recs[3]["id"] != "rt-evt-99" {
		t.Fatalf("unexpected runtime record: %+v", recs[3])
	}

	// Restart recovery: new WiretapExtension pointing at same protobuf sink recovers seen keys and dedupes!
	wtRestarted, err := NewWiretapExtension(WiretapOptions{
		Name:   "tap-proto",
		Mode:   ModeTap,
		Path:   sinkPath,
		Format: WiretapFormatProtobuf,
	})
	if err != nil {
		t.Fatalf("NewWiretapExtension(restarted): %v", err)
	}
	if err := wtRestarted.Start(ctx, ExtensionContext{Backbone: "nats"}); err != nil {
		t.Fatalf("restarted Start: %v", err)
	}
	sizeBefore := len(rawDisk)
	for _, ev := range eventsToTap {
		res, err := wtRestarted.OnEvent(ctx, ev, ExtensionContext{Backbone: "nats"})
		if err != nil || res["skipped"] != true || res["duplicate"] != true {
			t.Fatalf("expected duplicate skip after restart for %s, got res=%+v err=%v", ev.Kind, res, err)
		}
	}
	afterDupBytes, err := os.ReadFile(sinkPath)
	if err != nil || len(afterDupBytes) != sizeBefore {
		t.Fatalf("duplicate events after restart mutated sink size: before=%d after=%d err=%v", sizeBefore, len(afterDupBytes), err)
	}

	// New seq event appends cleanly after restart.
	seq4 := uint64(4)
	resNew, err := wtRestarted.OnEvent(ctx, BackboneEvent{
		Seq:       &seq4,
		Cursor:    natsutil.CursorFor(seq4),
		Kind:      "binding",
		TS:        "2026-06-01T12:04:00.000Z",
		Source:    "nats",
		Endpoint:  "agent-b@host",
		Principal: "agent-b",
	}, ExtensionContext{Backbone: "nats"})
	if err != nil || resNew["tapped"] != true {
		t.Fatalf("expected new event after restart to tap cleanly, got res=%+v err=%v", resNew, err)
	}
	recsAfter, err := wtRestarted.ReadSink()
	if err != nil || len(recsAfter) != len(eventsToTap)+1 {
		t.Fatalf("expected %d records after restart append, got %d (err=%v)", len(eventsToTap)+1, len(recsAfter), err)
	}

	// Health exposes format=protobuf.
	h, err := wtRestarted.Health(ctx)
	if err != nil || h["format"] != WiretapFormatProtobuf {
		t.Fatalf("expected Health format=protobuf, got %+v err=%v", h, err)
	}
}
