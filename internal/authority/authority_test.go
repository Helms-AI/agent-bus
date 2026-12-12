package authority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	agentbusv2 "github.com/ryanhelms/agent-bus/internal/gen/agentbus/v2"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/protocol"
	"github.com/ryanhelms/agent-bus/internal/wire"
)

func startTestJetStreamServer(t *testing.T) (string, func()) {
	t.Helper()
	opts := &natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	}
	ns, err := natsserver.NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	return ns.ClientURL(), ns.Shutdown
}

func TestAuthorityEndToEndCurveRoomsAndJournalReplay(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := identity.NewFileDirectory(t.TempDir())
	protoRoot := t.TempDir()
	_, _ = protocol.InitKeys(protoRoot, nil)
	protoReg, err := protocol.OpenRegistry(protocol.RegistryOptions{Root: protoRoot, Publishers: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	defer protoReg.Close()
	protoRT := protocol.OpenRuntime(protoReg)

	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: "testbus",
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	// Set up authenticated session identities for alpha & beta BEFORE starting authority
	alphaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "claude", Principal: "alpha", Session: "s-alpha", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	betaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "codex", Principal: "beta", Session: "s-beta", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	regMap := map[string]any{
		"agents": map[string]any{
			"alpha": map[string]any{"may_send": "*", "identity_devices": []string{alphaID.Device}},
			"beta":  map[string]any{"may_send": "*", "identity_devices": []string{betaID.Device}},
		},
	}

	readyCh := make(chan struct{})
	auth, err := New(authJS, Options{
		Client:          natsutil.ClientConfig{Servers: []string{url}, Namespace: "testbus"},
		Provision:       true,
		Admins:          []string{"admin"},
		Directory:       dir,
		Registry:        regMap,
		ProtocolRuntime: protoRT,
		OnReady:         func() { close(readyCh) },
	})
	if err != nil {
		t.Fatal(err)
	}

	serveCtx, cancelServe := context.WithCancel(ctx)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- auth.Serve(serveCtx)
	}()
	select {
	case <-readyCh:
	case err := <-serveErr:
		t.Fatalf("authority Serve failed early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}

	alphaAd, _ := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent: alphaID.Address, Principal: "alpha", Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: "testbus"}, Identity: alphaID,
	})
	betaAd, _ := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent: betaID.Address, Principal: "beta", Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: "testbus"}, Identity: betaID,
	})
	defer func() { _ = alphaAd.Close(); _ = betaAd.Close() }()

	// Create room, invite beta, join, post sealed message, check live history
	if _, err := alphaAd.CreateRoom(ctx, adapters.CreateRoomInput{
		Name: "work-proj-1", Purpose: "Catalyst", Private: true, Refs: []string{"https://example.test/1"},
	}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := alphaAd.Invite(ctx, "work-proj-1", []string{betaID.Address}); err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if _, err := betaAd.Join(ctx, "work-proj-1"); err != nil {
		t.Fatalf("Join: %v", err)
	}

	rm := "work-proj-1"
	rawEnv, _ := envelope.CreateEnvelope(envelope.CreateInput{
		From: alphaID.Address, To: rm, Room: &rm, Marker: "HANDOFF", Subject: "PROJ-1", Body: "hello over encrypted NATS RPC",
	})
	signedEnv, err := alphaID.SignEnvelope(rawEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alphaAd.Send(ctx, signedEnv, adapters.SendOptions{Recipients: []string{betaID.Address}}); err != nil {
		t.Fatalf("NATS Send: %v", err)
	}

	hist, err := betaAd.History(ctx, adapters.HistoryFilter{Address: betaID.Address})
	if err != nil || len(hist) != 1 || hist[0].Envelope.ID != signedEnv.ID {
		t.Fatalf("unexpected NATS History: %+v err=%v", hist, err)
	}

	// Secret blocked over NATS
	gh := "ghp" + "_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
	badEnv, _ := envelope.CreateEnvelope(envelope.CreateInput{From: alphaID.Address, To: betaID.Address, Marker: "PROGRESS", Subject: "PROJ-1", Body: "leak " + gh})
	if _, err := alphaAd.Send(ctx, badEnv, adapters.SendOptions{Recipients: []string{betaID.Address}}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("expected secret_detected on NATS authority, got %v", err)
	}

	// Protocol barrier RPC succeeds
	barrierRes, err := alphaAd.ProtocolBarrier(ctx, nil, nil, nil)
	if err != nil || barrierRes["ok"] != true {
		t.Fatalf("ProtocolBarrier failed: %+v err=%v", barrierRes, err)
	}

	// Shutdown first authority & start cold authority -> state must replay from ABUS_testbus
	cancelServe()
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve exit: %v", err)
	}

	authJS2, _ := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{url}, Namespace: "testbus"}, nil)
	defer authJS2.Close()
	ready2 := make(chan struct{})
	serveCtx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	auth2, _ := New(authJS2, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: "testbus"},
		Provision: false,
		Directory: dir,
		OnReady:   func() { close(ready2) },
	})
	go func() { _ = auth2.Serve(serveCtx2) }()
	<-ready2

	hist2, err := betaAd.History(ctx, adapters.HistoryFilter{Address: betaID.Address})
	if err != nil || len(hist2) != 1 || hist2[0].Envelope.ID != signedEnv.ID {
		t.Fatalf("replayed History mismatch after restart: %+v err=%v", hist2, err)
	}
	rooms, err := betaAd.ListRooms(ctx, "open")
	if err != nil || len(rooms) != 1 || rooms[0].Name != "work-proj-1" {
		t.Fatalf("replayed ListRooms mismatch after restart: %+v err=%v", rooms, err)
	}
}

func startAuthorityHelper(t *testing.T, ctx context.Context, js *natsutil.JSClient, opts Options) (*Authority, func()) {
	t.Helper()
	ready := make(chan struct{})
	origOnReady := opts.OnReady
	opts.OnReady = func() {
		if origOnReady != nil {
			origOnReady()
		}
		close(ready)
	}
	auth, err := New(js, opts)
	if err != nil {
		t.Fatalf("authority.New: %v", err)
	}
	serveCtx, cancel := context.WithCancel(ctx)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- auth.Serve(serveCtx)
	}()
	select {
	case <-ready:
	case err := <-serveErr:
		t.Fatalf("authority Serve exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}
	stop := func() {
		cancel()
		if err := <-serveErr; err != nil {
			t.Fatalf("authority Serve exit: %v", err)
		}
	}
	return auth, stop
}

func fetchRawStreamPayload(t *testing.T, ctx context.Context, js *natsutil.JSClient, stream string, seq uint64) []byte {
	t.Helper()
	req, _ := json.Marshal(map[string]uint64{"seq": seq})
	msg, err := js.Conn.RequestWithContext(ctx, "$JS.API.STREAM.MSG.GET."+stream, req)
	if err != nil {
		t.Fatalf("STREAM.MSG.GET %s seq %d: %v", stream, seq, err)
	}
	var resp struct {
		Message *struct {
			Seq  uint64 `json:"seq"`
			Data string `json:"data"`
		} `json:"message"`
	}
	if err := json.Unmarshal(msg.Data, &resp); err != nil || resp.Message == nil {
		t.Fatalf("decode STREAM.MSG.GET seq %d failed: %s", seq, string(msg.Data))
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Message.Data)
	if err != nil {
		t.Fatalf("base64 decode seq %d: %v", seq, err)
	}
	return raw
}

func TestMixedStreamJSONv1AndProtobufV2Replay(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx := context.Background()
	ns := "mixedbus"
	js, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()

	if _, _, err := js.ProvisionNamespaceStreams(ctx, ns); err != nil {
		t.Fatal(err)
	}
	paths, err := natsutil.Subjects(ns)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Seed legacy JSON v1 events directly into ABUS_mixedbus.
	legacyRoom := "legacy-room"
	legacySubj := "PROJ-10"
	legacyEnv, err := envelope.CreateEnvelope(envelope.CreateInput{
		ID:      "legacy-msg-1",
		Room:    &legacyRoom,
		From:    "alpha",
		To:      legacyRoom,
		Marker:  "HANDOFF",
		Subject: "PROJ-10 legacy handoff",
		Body:    "stored in v1.4.0 JSON format",
		Via:     []string{"nats"},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyEvents := []map[string]any{
		{
			"v":    1,
			"kind": "create",
			"room": adapters.Room{
				Name:      legacyRoom,
				Purpose:   "initial legacy purpose",
				Subject:   &legacySubj,
				Private:   true,
				Owner:     "alpha",
				State:     "open",
				CreatedAt: "2026-04-01T10:00:00.000Z",
				Refs:      []string{"https://example.test/legacy-1"},
			},
		},
		{
			"v":    1,
			"kind": "update",
			"name": legacyRoom,
			"changes": map[string]any{
				"purpose": "updated legacy purpose",
				"refs":    []string{"https://example.test/legacy-2"},
			},
		},
		{
			"v":    1,
			"kind": "members",
			"name": legacyRoom,
			"changes": [][]string{
				{"beta", "invited"},
				{"beta", "member"},
			},
		},
		{
			"v":         1,
			"kind":      "binding",
			"endpoint":  "alpha@sess-legacy",
			"principal": "alpha",
		},
		{
			"v":        1,
			"kind":     "post",
			"envelope": legacyEnv,
			"targets":  []string{"beta"},
		},
		{
			"v":    1,
			"kind": "create",
			"room": adapters.Room{
				Name:      "legacy-archived",
				Purpose:   "to archive",
				Private:   false,
				Owner:     "alpha",
				State:     "open",
				CreatedAt: "2026-04-01T10:01:00.000Z",
				Refs:      []string{},
			},
		},
		{
			"v":    1,
			"kind": "archive",
			"name": "legacy-archived",
			"at":   "2026-04-01T10:05:00.000Z",
		},
	}
	for _, ev := range legacyEvents {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.JS.Publish(paths.Events, raw, nats.Context(ctx)); err != nil {
			t.Fatalf("publish legacy event: %v", err)
		}
	}

	// 2. Seed Protobuf v2 events into the SAME ABUS_mixedbus stream.
	protoCodec := wire.NewProtobufV2Codec()
	protoRoom := "proto-room"
	protoSubj := "PROJ-20"
	protoEnv, err := envelope.CreateEnvelope(envelope.CreateInput{
		ID:      "proto-msg-1",
		Room:    &protoRoom,
		From:    "beta",
		To:      protoRoom,
		Marker:  "PROGRESS",
		Subject: "PROJ-20 protobuf update",
		Body:    "stored in protobuf-v2 binary format",
		Via:     []string{"nats"},
		Protocol: &envelope.ProtocolRef{
			ID:       "core.default",
			Sequence: 1,
			Revision: strings.Repeat("a", 64),
			Digest:   strings.Repeat("b", 64),
		},
		ProtocolFields: map[string]any{
			"priority": "high",
			"attempt":  int64(3),
			"verified": true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	newPurpose := "updated proto purpose"
	protoEvents := []*agentbusv2.BackboneEvent{
		{
			V: 2,
			Body: &agentbusv2.BackboneEvent_CreateRoom{
				CreateRoom: &agentbusv2.CreateRoomEvent{
					Room: wire.RoomToProto(adapters.Room{
						Name:      protoRoom,
						Purpose:   "initial proto purpose",
						Subject:   &protoSubj,
						Private:   true,
						Owner:     "beta",
						State:     "open",
						CreatedAt: "2026-04-02T10:00:00.000Z",
						Refs:      []string{"https://example.test/proto-1"},
					}),
				},
			},
		},
		{
			V: 2,
			Body: &agentbusv2.BackboneEvent_UpdateRoom{
				UpdateRoom: &agentbusv2.UpdateRoomEvent{
					Name: protoRoom,
					Changes: &agentbusv2.RoomUpdateChanges{
						Purpose:      &newPurpose,
						ClearSubject: true,
						ReplaceRefs:  true,
						Refs:         []string{"https://example.test/proto-2"},
					},
				},
			},
		},
		{
			V: 2,
			Body: &agentbusv2.BackboneEvent_Members{
				Members: &agentbusv2.MembersEvent{
					Name: protoRoom,
					Changes: []*agentbusv2.MemberChange{
						{Address: "alpha", Status: "member"},
					},
				},
			},
		},
		{
			V: 2,
			Body: &agentbusv2.BackboneEvent_Binding{
				Binding: &agentbusv2.BindingEvent{
					Endpoint:  "beta@sess-proto",
					Principal: "beta",
				},
			},
		},
		{
			V: 2,
			Body: &agentbusv2.BackboneEvent_Post{
				Post: &agentbusv2.PostEvent{
					Envelope: wire.EnvelopeToProto(protoEnv),
					Targets:  []string{"alpha"},
				},
			},
		},
	}
	for _, ev := range protoEvents {
		raw, err := protoCodec.MarshalBackboneEvent(ev)
		if err != nil {
			t.Fatal(err)
		}
		if !wire.IsProtobufV2(raw) {
			t.Fatalf("expected MagicV2 prefix on protobuf backbone event")
		}
		if _, err := js.JS.PublishMsg(&nats.Msg{
			Subject: paths.Events,
			Data:    raw,
			Header:  nats.Header{wire.HeaderContentType: []string{wire.ContentTypeProtobufV2}},
		}, nats.Context(ctx)); err != nil {
			t.Fatalf("publish proto event: %v", err)
		}
	}

	// Verify both JSON and Protobuf payloads physically coexist in the stream.
	if seq1 := fetchRawStreamPayload(t, ctx, js, paths.Stream, 1); wire.IsProtobufV2(seq1) || seq1[0] != '{' {
		t.Fatalf("expected seq 1 to be JSON v1, got %q", seq1[:min(len(seq1), 16)])
	}
	if seq8 := fetchRawStreamPayload(t, ctx, js, paths.Stream, 8); !wire.IsProtobufV2(seq8) {
		t.Fatalf("expected seq 8 to be Protobuf v2, got %q", seq8[:min(len(seq8), 16)])
	}

	// 3. Start cold Authority -> must replay all 12 mixed events seamlessly.
	auth, stopAuth := startAuthorityHelper(t, ctx, js, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision: false,
	})
	defer stopAuth()

	// Verify replayed bindings directly on authority state.
	auth.mu.RLock()
	bindLegacy := auth.bindings["alpha@sess-legacy"]
	bindProto := auth.bindings["beta@sess-proto"]
	auth.mu.RUnlock()
	if bindLegacy != "alpha" || bindProto != "beta" {
		t.Fatalf("replayed bindings mismatch: legacy=%q proto=%q", bindLegacy, bindProto)
	}

	alphaAd, _ := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "alpha",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecProtobufV2,
	})
	betaAd, _ := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "beta",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecJSONV1,
	})
	defer func() { _ = alphaAd.Close(); _ = betaAd.Close() }()

	// Verify rooms replayed identically from both codecs.
	legacyRm, err := betaAd.VisibleRoom(ctx, legacyRoom)
	if err != nil || legacyRm == nil || legacyRm.Purpose != "updated legacy purpose" || len(legacyRm.Refs) != 1 || legacyRm.Refs[0] != "https://example.test/legacy-2" {
		t.Fatalf("replayed legacy-room mismatch: %+v err=%v", legacyRm, err)
	}
	protoRm, err := alphaAd.VisibleRoom(ctx, protoRoom)
	if err != nil || protoRm == nil || protoRm.Purpose != "updated proto purpose" || protoRm.Subject != nil || len(protoRm.Refs) != 1 || protoRm.Refs[0] != "https://example.test/proto-2" {
		t.Fatalf("replayed proto-room mismatch: %+v err=%v", protoRm, err)
	}
	archRooms, err := alphaAd.ListRooms(ctx, "archived")
	if err != nil || len(archRooms) != 1 || archRooms[0].Name != "legacy-archived" || archRooms[0].ArchivedAt == nil {
		t.Fatalf("replayed archived room mismatch: %+v err=%v", archRooms, err)
	}

	// Verify messages & outboxes replayed identically from both codecs.
	betaHist, err := betaAd.History(ctx, adapters.HistoryFilter{Address: "beta", Box: "inbox"})
	if err != nil || len(betaHist) != 1 || betaHist[0].Envelope.ID != "legacy-msg-1" {
		t.Fatalf("replayed beta inbox mismatch: %+v err=%v", betaHist, err)
	}
	alphaHist, err := alphaAd.History(ctx, adapters.HistoryFilter{Address: "alpha", Box: "inbox"})
	if err != nil || len(alphaHist) != 1 || alphaHist[0].Envelope.ID != "proto-msg-1" {
		t.Fatalf("replayed alpha inbox mismatch: %+v err=%v", alphaHist, err)
	}
	if pf := alphaHist[0].Envelope.ProtocolFields; pf["priority"] != "high" || pf["verified"] != true {
		t.Fatalf("replayed protocol_fields mismatch: %+v", pf)
	}
	alphaOut, err := alphaAd.History(ctx, adapters.HistoryFilter{Address: "alpha", Box: "outbox"})
	if err != nil || len(alphaOut) != 1 || alphaOut[0].Envelope.ID != "legacy-msg-1" {
		t.Fatalf("replayed alpha outbox mismatch: %+v err=%v", alphaOut, err)
	}
}

func TestMixedClientJSONv1AndProtobufV2Interop(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx := context.Background()
	ns := "interopbus"
	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	_, stopAuth := startAuthorityHelper(t, ctx, authJS, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision: true,
		Admins:    []string{"admin"},
	})
	defer stopAuth()

	// Tap NATS RPC traffic to prove alpha uses JSON v1 and beta uses Protobuf v2 on the wire.
	paths, _ := natsutil.Subjects(ns)
	var tapMu sync.Mutex
	seenJSONReq := 0
	seenProtoReq := 0
	seenJSONReply := 0
	seenProtoReply := 0
	tapSubRPC, err := authJS.Conn.Subscribe(paths.RPC+"*", func(m *nats.Msg) {
		tapMu.Lock()
		if wire.IsProtobufV2(m.Data) && m.Header.Get(wire.HeaderContentType) == wire.ContentTypeProtobufV2 {
			seenProtoReq++
		} else if len(m.Data) > 0 && m.Data[0] == '{' {
			seenJSONReq++
		}
		tapMu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tapSubRPC.Unsubscribe() }()
	tapSubReply, err := authJS.Conn.Subscribe(paths.Reply+">", func(m *nats.Msg) {
		tapMu.Lock()
		if wire.IsProtobufV2(m.Data) && m.Header.Get(wire.HeaderContentType) == wire.ContentTypeProtobufV2 {
			seenProtoReply++
		} else if len(m.Data) > 0 && m.Data[0] == '{' {
			seenJSONReply++
		}
		tapMu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tapSubReply.Unsubscribe() }()
	_ = authJS.Conn.Flush()

	alphaJSON, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "alpha",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecJSONV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	betaProto, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "beta",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alphaJSON.Close(); _ = betaProto.Close() }()

	// Verify health advertises both codecs on both JSON v1 and Protobuf v2 clients.
	for _, tc := range []struct {
		name string
		ad   *adapters.NatsAdapter
	}{{"json-v1", alphaJSON}, {"protobuf-v2", betaProto}} {
		raw, err := tc.ad.RPC(ctx, "health", map[string]any{})
		if err != nil {
			t.Fatalf("%s health RPC failed: %v", tc.name, err)
		}
		var h struct {
			Ok              bool     `json:"ok"`
			Namespace       string   `json:"namespace"`
			WireCodecs      []string `json:"wire_codecs"`
			ActiveWireCodec string   `json:"active_wire_codec"`
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatalf("%s health decode: %v", tc.name, err)
		}
		if !h.Ok || h.Namespace != ns || h.ActiveWireCodec != wire.CodecProtobufV2 || len(h.WireCodecs) != 2 {
			t.Fatalf("%s unexpected health payload: %+v", tc.name, h)
		}
	}

	// Concurrent room creation & lifecycle across json-v1 and protobuf-v2 clients.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := alphaJSON.CreateRoom(ctx, adapters.CreateRoomInput{
			Name: "room-from-json", Purpose: "json created", Private: true, Refs: []string{"https://example.test/j1"},
		}); err != nil {
			t.Errorf("alphaJSON CreateRoom: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := betaProto.CreateRoom(ctx, adapters.CreateRoomInput{
			Name: "room-from-proto", Purpose: "proto created", Private: true, Refs: []string{"https://example.test/p1"},
		}); err != nil {
			t.Errorf("betaProto CreateRoom: %v", err)
		}
	}()
	wg.Wait()

	// Cross-codec invites, system INVITE notice, joins, updates, and messages.
	inv1, err := alphaJSON.Invite(ctx, "room-from-json", []string{"beta"})
	if err != nil || len(inv1) != 1 || inv1[0].Status != "invited" {
		t.Fatalf("alphaJSON Invite: %+v err=%v", inv1, err)
	}
	inv2, err := betaProto.Invite(ctx, "room-from-proto", []string{"alpha", "beta"})
	if err != nil || len(inv2) != 2 {
		t.Fatalf("betaProto Invite: %+v err=%v", inv2, err)
	}
	// System INVITE notice over protobuf-v2 to invited non-member alpha must succeed!
	rmProto := "room-from-proto"
	sysInvite, _ := envelope.CreateEnvelope(envelope.CreateInput{
		Room: &rmProto, From: "beta", To: "alpha", Marker: "INVITE", Subject: "PROJ-2 invite", Body: "join room-from-proto",
	})
	if _, err := betaProto.Send(ctx, sysInvite, adapters.SendOptions{Recipients: []string{"alpha"}, System: true}); err != nil {
		t.Fatalf("betaProto system INVITE send failed: %v", err)
	}

	if _, err := betaProto.Join(ctx, "room-from-json"); err != nil {
		t.Fatalf("betaProto Join: %v", err)
	}
	if _, err := alphaJSON.Join(ctx, "room-from-proto"); err != nil {
		t.Fatalf("alphaJSON Join: %v", err)
	}

	newPurp := "updated over proto"
	updRm, err := betaProto.UpdateRoom(ctx, adapters.UpdateRoomInput{Name: "room-from-proto", Purpose: &newPurp, Refs: []string{"https://example.test/p2"}})
	if err != nil || updRm.Purpose != newPurp || len(updRm.Refs) != 1 || updRm.Refs[0] != "https://example.test/p2" {
		t.Fatalf("betaProto UpdateRoom: %+v err=%v", updRm, err)
	}

	// Missing room lookup returns nil on protobuf-v2.
	if missing, err := betaProto.VisibleRoom(ctx, "does-not-exist"); err != nil || missing != nil {
		t.Fatalf("expected nil for missing lookup, got %+v err=%v", missing, err)
	}

	// Send room messages in both directions + verify idempotent duplicate receipt over protobuf-v2.
	rmJSON := "room-from-json"
	msgFromJSON, _ := envelope.CreateEnvelope(envelope.CreateInput{
		Room: &rmJSON, From: "alpha", To: rmJSON, Marker: "HANDOFF", Subject: "PROJ-3 from json", Body: "hello proto peer",
	})
	msgFromProto, _ := envelope.CreateEnvelope(envelope.CreateInput{
		Room: &rmProto, From: "beta", To: rmProto, Marker: "ANSWER", Subject: "PROJ-3 from proto", Body: "hello json peer",
	})
	if _, err := alphaJSON.Send(ctx, msgFromJSON, adapters.SendOptions{Recipients: []string{"beta"}}); err != nil {
		t.Fatalf("alphaJSON Send: %v", err)
	}
	rcp1, err := betaProto.Send(ctx, msgFromProto, adapters.SendOptions{Recipients: []string{"alpha"}})
	if err != nil || rcp1.Duplicate || rcp1.ID != msgFromProto.ID {
		t.Fatalf("betaProto Send: %+v err=%v", rcp1, err)
	}
	rcpDup, err := betaProto.Send(ctx, msgFromProto, adapters.SendOptions{Recipients: []string{"alpha"}})
	if err != nil || !rcpDup.Duplicate {
		t.Fatalf("betaProto duplicate Send expected Duplicate=true: %+v err=%v", rcpDup, err)
	}

	// Verify filtered history (room + outbox + forbidden foreign address) over protobuf-v2.
	betaIn, err := betaProto.History(ctx, adapters.HistoryFilter{Address: "beta", Box: "inbox", Room: &rmJSON})
	if err != nil || len(betaIn) != 1 || betaIn[0].Envelope.ID != msgFromJSON.ID {
		t.Fatalf("betaProto filtered inbox mismatch: %+v err=%v", betaIn, err)
	}
	betaOut, err := betaProto.History(ctx, adapters.HistoryFilter{Address: "beta", Box: "outbox", Room: &rmProto})
	if err != nil || len(betaOut) != 2 {
		t.Fatalf("betaProto outbox mismatch: %+v err=%v", betaOut, err)
	}
	if _, err := betaProto.History(ctx, adapters.HistoryFilter{Address: "alpha"}); !buserr.HasCode(err, "forbidden") {
		t.Fatalf("expected forbidden reading another agent mailbox over protobuf-v2, got %v", err)
	}

	alphaIn, err := alphaJSON.History(ctx, adapters.HistoryFilter{Address: "alpha", Box: "inbox", Room: &rmProto})
	if err != nil || len(alphaIn) != 2 {
		t.Fatalf("alphaJSON inbox mismatch: %+v err=%v", alphaIn, err)
	}

	// Verify members, leave, archive over protobuf-v2.
	mems, err := betaProto.Members(ctx, "room-from-proto")
	if err != nil || len(mems) != 2 {
		t.Fatalf("betaProto Members mismatch: %+v err=%v", mems, err)
	}
	if _, err := betaProto.Leave(ctx, "room-from-json"); err != nil {
		t.Fatalf("betaProto Leave: %v", err)
	}
	arch, err := betaProto.ArchiveRoom(ctx, "room-from-proto")
	if err != nil || arch.State != "archived" {
		t.Fatalf("betaProto ArchiveRoom: %+v err=%v", arch, err)
	}

	tapMu.Lock()
	jr, pr, jrep, prep := seenJSONReq, seenProtoReq, seenJSONReply, seenProtoReply
	tapMu.Unlock()
	if jr == 0 || pr == 0 || jrep == 0 || prep == 0 {
		t.Fatalf("expected both JSON v1 and Protobuf v2 wire traffic; got jsonReq=%d protoReq=%d jsonReply=%d protoReply=%d", jr, pr, jrep, prep)
	}
}

func TestBinarySealedFrameSessionRPCAndSecurity(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx := context.Background()
	ns := "sealedbus"
	dir := identity.NewFileDirectory(t.TempDir())

	alphaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "claude", Principal: "alpha", Session: "s-alpha", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	betaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "codex", Principal: "beta", Session: "s-beta", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	regMap := map[string]any{
		"agents": map[string]any{
			"alpha": map[string]any{"may_send": "*", "identity_devices": []string{alphaID.Device}},
			"beta":  map[string]any{"may_send": "*", "identity_devices": []string{betaID.Device}},
		},
	}

	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	_, stopAuth := startAuthorityHelper(t, ctx, authJS, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision: true,
		Directory: dir,
		Registry:  regMap,
	})
	defer stopAuth()

	paths, _ := natsutil.Subjects(ns)
	var tapMu sync.Mutex
	var capturedReq *agentbusv2.AuthorityRPCRequest
	var capturedReply *agentbusv2.AuthorityRPCResponse
	var capturedReplyCT string
	protoCodec := wire.NewProtobufV2Codec()

	subReq, err := authJS.Conn.Subscribe(paths.RPC+"*", func(m *nats.Msg) {
		if wire.IsProtobufV2(m.Data) {
			if req, err := protoCodec.UnmarshalRPCRequest(m.Data); err == nil {
				tapMu.Lock()
				capturedReq = req
				tapMu.Unlock()
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subReq.Unsubscribe() }()

	subRep, err := authJS.Conn.Subscribe(paths.Reply+">", func(m *nats.Msg) {
		if wire.IsProtobufV2(m.Data) {
			if resp, err := protoCodec.UnmarshalRPCResponse(m.Data); err == nil {
				tapMu.Lock()
				capturedReply = resp
				capturedReplyCT = m.Header.Get(wire.HeaderContentType)
				tapMu.Unlock()
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subRep.Unsubscribe() }()
	_ = authJS.Conn.Flush()

	alphaAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     alphaID.Address,
		Principal: "alpha",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Identity:  alphaID,
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alphaAd.Close() }()

	if _, err := alphaAd.CreateRoom(ctx, adapters.CreateRoomInput{
		Name: "sealed-room", Purpose: "verify binary sealed frame", Private: true, Refs: []string{"https://example.test/s1"},
	}); err != nil {
		t.Fatalf("sealed protobuf-v2 CreateRoom failed: %v", err)
	}

	// Wait briefly for tap subscribers to observe the already-flushed messages.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tapMu.Lock()
		ok := capturedReq != nil && capturedReply != nil
		tapMu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	tapMu.Lock()
	reqSnap := capturedReq
	repSnap := capturedReply
	repCT := capturedReplyCT
	tapMu.Unlock()

	if reqSnap == nil || reqSnap.Proof == nil || len(reqSnap.Proof.Signature) != ed25519.SignatureSize || reqSnap.ResponseKey == "" {
		t.Fatalf("expected binary SessionProof + ResponseKey on protobuf-v2 request, got %+v", reqSnap)
	}
	if repSnap == nil || repSnap.WireVersion != 2 || repSnap.Sealed == nil || repSnap.Result != nil || repCT != wire.ContentTypeProtobufV2 {
		t.Fatalf("expected binary SealedFrame outer AuthorityRPCResponse with Content-Type=%q, got ct=%q resp=%+v", wire.ContentTypeProtobufV2, repCT, repSnap)
	}
	if repSnap.Sealed.WireVersion != 2 || len(repSnap.Sealed.Ciphertext) == 0 || repSnap.Sealed.SenderCurvePub == "" {
		t.Fatalf("unexpected SealedFrame fields: %+v", repSnap.Sealed)
	}

	// Forged session proof must be rejected with identity error.
	forgedReq := &agentbusv2.AuthorityRPCRequest{
		WireVersion: 2,
		Op:          "health",
		Nonce:       "forged-nonce-1",
		Endpoint:    alphaID.Address,
		ResponseKey: reqSnap.ResponseKey,
		Proof: &agentbusv2.SessionProof{
			Session:      alphaID.ID,
			Device:       alphaID.LeaseOwner,
			TsMs:         time.Now().UnixMilli(),
			Signature:    bytes.Repeat([]byte{0x42}, ed25519.SignatureSize),
			SignatureB64: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, ed25519.SignatureSize)),
		},
		Payload: &agentbusv2.AuthorityRPCRequest_Health{Health: &agentbusv2.HealthRequest{}},
	}
	forgedBytes, err := protoCodec.MarshalRPCRequest(forgedReq)
	if err != nil {
		t.Fatal(err)
	}
	replySubj := paths.Reply + natsutil.AgentToken("alpha") + ".0123456789abcdef0123456789abcdef"
	subForged, err := authJS.Conn.SubscribeSync(replySubj)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subForged.Unsubscribe() }()
	if err := authJS.Conn.PublishMsg(&nats.Msg{
		Subject: paths.RPC + natsutil.AgentToken("alpha"),
		Reply:   replySubj,
		Data:    forgedBytes,
		Header: nats.Header{
			wire.HeaderContentType: []string{wire.ContentTypeProtobufV2},
			wire.HeaderAccept:      []string{wire.ContentTypeProtobufV2},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = authJS.Conn.Flush()
	forgedReplyMsg, err := subForged.NextMsg(2 * time.Second)
	if err != nil {
		t.Fatalf("no reply to forged RPC: %v", err)
	}
	forgedResp, err := protoCodec.UnmarshalRPCResponse(forgedReplyMsg.Data)
	if err != nil || forgedResp.Sealed == nil {
		t.Fatalf("expected sealed error response for forged proof, got resp=%+v err=%v", forgedResp, err)
	}

	// Replayed nonce on mutating protobuf-v2 RPC must be rejected with operation_replayed.
	replayReq := &agentbusv2.AuthorityRPCRequest{
		WireVersion: 2,
		Op:          "create",
		Nonce:       "fixed-replay-nonce-42",
		Payload: &agentbusv2.AuthorityRPCRequest_CreateRoom{
			CreateRoom: &agentbusv2.CreateRoomRequest{Name: "replay-check-room", Purpose: "nonce check"},
		},
	}
	replayRaw, _ := protoCodec.MarshalRPCRequest(replayReq)
	sendRawProto := func(actor string, raw []byte) *agentbusv2.AuthorityRPCResponse {
		t.Helper()
		rSubj := paths.Reply + natsutil.AgentToken(actor) + "." + natsutil.AgentToken(time.Now().Format("150405.000000000"))
		s, err := authJS.Conn.SubscribeSync(rSubj)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Unsubscribe() }()
		if err := authJS.Conn.PublishMsg(&nats.Msg{
			Subject: paths.RPC + natsutil.AgentToken(actor),
			Reply:   rSubj,
			Data:    raw,
			Header: nats.Header{
				wire.HeaderContentType: []string{wire.ContentTypeProtobufV2},
				wire.HeaderAccept:      []string{wire.ContentTypeProtobufV2},
			},
		}); err != nil {
			t.Fatal(err)
		}
		_ = authJS.Conn.Flush()
		m, err := s.NextMsg(2 * time.Second)
		if err != nil {
			t.Fatalf("no reply: %v", err)
		}
		resp, err := protoCodec.UnmarshalRPCResponse(m.Data)
		if err != nil {
			t.Fatalf("unmarshal reply: %v", err)
		}
		return resp
	}
	r1 := sendRawProto("beta", replayRaw)
	if r1.Error != nil {
		t.Fatalf("first RPC with nonce should succeed, got error %+v", r1.Error)
	}
	r2 := sendRawProto("beta", replayRaw)
	if r2.Error == nil || r2.Error.Code != "operation_replayed" {
		t.Fatalf("expected operation_replayed on duplicate nonce, got %+v", r2)
	}

	// Binding hijacking: beta trying to claim alphaID.Address (already bound to alpha) fails with identity.
	hijackAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     alphaID.Address,
		Principal: "beta",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Identity:  betaID,
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hijackAd.Close() }()
	if _, err := hijackAd.ListRooms(ctx, "open"); !buserr.HasCode(err, "identity") {
		t.Fatalf("expected identity error when beta hijacks alpha endpoint, got %v", err)
	}
}

func TestProtocolWireCodecCutoverAndRollback(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx := context.Background()
	ns := "cutoverbus"
	protoRoot := t.TempDir()
	if _, err := protocol.InitKeys(protoRoot, nil); err != nil {
		t.Fatal(err)
	}
	protoReg, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root:       protoRoot,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer protoReg.Close()
	protoRT := protocol.OpenRuntime(protoReg)

	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()
	paths, _ := natsutil.Subjects(ns)

	// Start Authority configured for json-v1 baseline; protocol runtime will govern cutover & rollback.
	_, stopAuth := startAuthorityHelper(t, ctx, authJS, Options{
		Client:          natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision:       true,
		ProtocolRuntime: protoRT,
		WireCodec:       wire.CodecJSONV1,
	})

	clientAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "alpha",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecJSONV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	clientAd.SetWireCodecFn(protoRT.ActiveWireCodec)
	defer func() { _ = clientAd.Close() }()

	// Phase 1: Baseline json-v1 -> health reports json-v1, room event stored as JSON v1.
	healthCheck := func(wantCodec string) {
		t.Helper()
		raw, err := clientAd.RPC(ctx, "health", map[string]any{})
		if err != nil {
			t.Fatalf("health failed: %v", err)
		}
		var h map[string]any
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatal(err)
		}
		if h["active_wire_codec"] != wantCodec {
			t.Fatalf("health active_wire_codec = %v, want %q", h["active_wire_codec"], wantCodec)
		}
	}
	healthCheck(wire.CodecJSONV1)

	if _, err := clientAd.CreateRoom(ctx, adapters.CreateRoomInput{Name: "room-phase-1", Purpose: "baseline json"}); err != nil {
		t.Fatalf("phase 1 CreateRoom: %v", err)
	}
	if seq1 := fetchRawStreamPayload(t, ctx, authJS, paths.Stream, 1); wire.IsProtobufV2(seq1) || seq1[0] != '{' {
		t.Fatalf("expected phase 1 event to be JSON v1, got %q", seq1[:min(len(seq1), 16)])
	}

	// Phase 2: SwitchWireCodec("protobuf-v2") -> protocol_barrier -> journal switches to Protobuf v2!
	v1Rec, err := protoReg.SwitchWireCodec(ctx, protocol.WireCodecProtobufV2, false, protocol.PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("SwitchWireCodec(protobuf-v2): %v", err)
	}
	barrier1, err := clientAd.ProtocolBarrier(ctx, nil, nil, nil)
	if err != nil || barrier1["ok"] != true || barrier1["active_wire_codec"] != wire.CodecProtobufV2 || barrier1["revision"] != v1Rec.Revision {
		t.Fatalf("barrier1 mismatch: %+v err=%v", barrier1, err)
	}
	healthCheck(wire.CodecProtobufV2)

	if _, err := clientAd.CreateRoom(ctx, adapters.CreateRoomInput{Name: "room-phase-2", Purpose: "cutover protobuf"}); err != nil {
		t.Fatalf("phase 2 CreateRoom: %v", err)
	}
	// seq 2 is the protocol barrier event, seq 3 is room-phase-2; both must be Protobuf v2!
	for _, seq := range []uint64{2, 3} {
		raw := fetchRawStreamPayload(t, ctx, authJS, paths.Stream, seq)
		if !wire.IsProtobufV2(raw) {
			t.Fatalf("expected seq %d after protobuf-v2 cutover to start with MagicV2, got %q", seq, raw[:min(len(raw), 16)])
		}
	}

	// Phase 3: Rollback/switch back to "json-v1" -> protocol_barrier -> journal reverts to JSON v1!
	v2Rec, err := protoReg.SwitchWireCodec(ctx, protocol.WireCodecJSONV1, false, protocol.PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("SwitchWireCodec(json-v1): %v", err)
	}
	barrier2, err := clientAd.ProtocolBarrier(ctx, nil, nil, nil)
	if err != nil || barrier2["ok"] != true || barrier2["active_wire_codec"] != wire.CodecJSONV1 || barrier2["revision"] != v2Rec.Revision {
		t.Fatalf("barrier2 mismatch: %+v err=%v", barrier2, err)
	}
	healthCheck(wire.CodecJSONV1)

	if _, err := clientAd.CreateRoom(ctx, adapters.CreateRoomInput{Name: "room-phase-3", Purpose: "rolled back json"}); err != nil {
		t.Fatalf("phase 3 CreateRoom: %v", err)
	}
	// seq 4 is the rollback protocol barrier, seq 5 is room-phase-3; both must be JSON v1!
	for _, seq := range []uint64{4, 5} {
		raw := fetchRawStreamPayload(t, ctx, authJS, paths.Stream, seq)
		if wire.IsProtobufV2(raw) || raw[0] != '{' {
			t.Fatalf("expected seq %d after rollback to json-v1 to be JSON, got %q", seq, raw[:min(len(raw), 16)])
		}
	}

	// Cold restart Authority -> all 3 rooms from JSON -> Protobuf -> JSON phases must replay cleanly!
	stopAuth()

	authJS2, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{url}, Namespace: ns}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS2.Close()
	_, stopAuth2 := startAuthorityHelper(t, ctx, authJS2, Options{
		Client:          natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision:       false,
		ProtocolRuntime: protoRT,
		WireCodec:       wire.CodecJSONV1,
	})
	defer stopAuth2()

	rooms, err := clientAd.ListRooms(ctx, "open")
	if err != nil || len(rooms) != 3 {
		t.Fatalf("expected 3 replayed rooms after cutover+rollback restart, got %+v err=%v", rooms, err)
	}
}

func TestProtobufV2SoloRoomEmptyRecipients(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx := context.Background()
	ns := "soloroompb"
	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	_, stopAuth := startAuthorityHelper(t, ctx, authJS, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision: true,
		WireCodec: wire.CodecProtobufV2,
	})
	defer stopAuth()

	pbAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "solo-pb",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pbAd.Close() }()

	if _, err := pbAd.CreateRoom(ctx, adapters.CreateRoomInput{
		Name:    "solo-room",
		Purpose: "solo room send regression",
		Private: true,
	}); err != nil {
		t.Fatalf("CreateRoom(solo-room): %v", err)
	}

	// Send with explicit empty recipients slice (router behavior when no other members exist in room).
	roomName := "solo-room"
	env := &envelope.Envelope{
		ID:      "solo-pb-msg-1",
		Room:    &roomName,
		Thread:  "solo-thread",
		From:    "solo-pb",
		To:      roomName,
		Marker:  "PROGRESS",
		Subject: "Solo room protobuf-v2 send",
		Body:    "empty recipients slice must not fall back to room name",
		Needs:   "none",
		TS:      time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Refs:    []string{},
		Via:     []string{},
	}
	rcp, err := pbAd.Send(ctx, env, adapters.SendOptions{Recipients: []string{}})
	if err != nil {
		t.Fatalf("protobuf-v2 Send to solo room with empty recipients failed: %v", err)
	}
	if rcp.ID != env.ID || len(rcp.Delivered) != 0 {
		t.Fatalf("unexpected solo room receipt: %+v", rcp)
	}

	// Verify the sender's outbox contains the message when read back over JSON v1.
	jsonAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     "solo-pb",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecJSONV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = jsonAd.Close() }()

	outRows, err := jsonAd.History(ctx, adapters.HistoryFilter{
		Address: "solo-pb",
		Box:     "outbox",
		Room:    &roomName,
	})
	if err != nil || len(outRows) != 1 || outRows[0].Envelope.ID != env.ID {
		t.Fatalf("expected 1 outbox row readable via json-v1, got %+v err=%v", outRows, err)
	}

	// Also verify backwards compatibility with a v2.2.0 protobuf client that omits has_recipients on a room broadcast.
	paths, _ := natsutil.Subjects(ns)
	protoCodec := wire.CodecTypes[wire.CodecProtobufV2]
	legacyEnv := *env
	legacyEnv.ID = "solo-pb-legacy-msg-2"
	legacyReq := &agentbusv2.AuthorityRPCRequest{
		WireVersion: 2,
		Op:          "send",
		Nonce:       "legacy-v220-room-send-nonce",
		Payload: &agentbusv2.AuthorityRPCRequest_Send{
			Send: &agentbusv2.SendRequest{
				Envelope:      wire.EnvelopeToProto(&legacyEnv),
				Recipients:    nil,
				HasRecipients: false,
			},
		},
	}
	rawReq, err := protoCodec.MarshalRPCRequest(legacyReq)
	if err != nil {
		t.Fatal(err)
	}
	rSubj := paths.Reply + natsutil.AgentToken("solo-pb") + ".legacyroom"
	sub, err := authJS.Conn.SubscribeSync(rSubj)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := authJS.Conn.PublishMsg(&nats.Msg{
		Subject: paths.RPC + natsutil.AgentToken("solo-pb"),
		Reply:   rSubj,
		Data:    rawReq,
		Header: nats.Header{
			wire.HeaderContentType: []string{wire.ContentTypeProtobufV2},
			wire.HeaderAccept:      []string{wire.ContentTypeProtobufV2},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = authJS.Conn.Flush()
	replyMsg, err := sub.NextMsg(2 * time.Second)
	if err != nil {
		t.Fatalf("no legacy room send reply: %v", err)
	}
	replyResp, err := protoCodec.UnmarshalRPCResponse(replyMsg.Data)
	if err != nil {
		t.Fatalf("unmarshal legacy reply: %v", err)
	}
	if replyResp.Error != nil {
		t.Fatalf("legacy v2.2.0 room broadcast should succeed, got error: %+v", replyResp.Error)
	}
	if replyResp.GetSend() == nil || replyResp.GetSend().Id != legacyEnv.ID {
		t.Fatalf("unexpected legacy send response: %+v", replyResp)
	}
}

func TestAuthoritySubscribeAndRPCSurviveShortLeaseBoundaryAndSurfaceErrors(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const ns = "leasebound"
	const shortTTLMS = int64(450)

	dir := identity.NewFileDirectory(t.TempDir())
	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	alphaRoot := t.TempDir()
	betaRoot := t.TempDir()
	betaCWD := t.TempDir()
	alphaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: alphaRoot, CWD: t.TempDir(), Host: "claude", Principal: "alpha", Session: "s-alpha", Directory: dir, LeaseTTLMS: shortTTLMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	betaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: betaRoot, CWD: betaCWD, Host: "codex", Principal: "beta", Session: "s-beta", ConnectionID: "conn-1", Directory: dir, LeaseTTLMS: shortTTLMS,
	})
	if err != nil {
		t.Fatal(err)
	}

	readyCh := make(chan struct{})
	auth, err := New(authJS, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision: true,
		Admins:    []string{"admin"},
		Directory: dir,
		OnReady:   func() { close(readyCh) },
	})
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	go func() { _ = auth.Serve(serveCtx) }()
	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}

	alphaAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     alphaID.Address,
		Principal: "alpha",
		Identity:  alphaID,
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alphaAd.Close() }()

	betaAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent:     betaID.Address,
		Principal: "beta",
		Identity:  betaID,
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		PollMS:    120,
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = betaAd.Close() }()

	// Subscribe on beta BEFORE its 450ms lease expires, capture messages and any subscribe errors.
	gotCh := make(chan string, 16)
	errCh := make(chan error, 16)
	unsub, err := betaAd.Subscribe(ctx, adapters.HistoryFilter{
		Address: betaID.Address,
		Box:     "inbox",
		OnError: func(e error) {
			select {
			case errCh <- e:
			default:
			}
		},
	}, func(m adapters.InboundMessage) {
		if m.Envelope != nil {
			gotCh <- m.Envelope.ID
		}
	})
	if err != nil {
		t.Fatalf("beta Subscribe: %v", err)
	}
	defer unsub()

	// Sleep well past two lease TTLs (> 950ms > 2 * 450ms) so an unrenewed lease would be expired on both alpha and beta.
	time.Sleep(1050 * time.Millisecond)

	// Send 4 consecutive messages from alpha (whose lease also expired while idle, proving RPC auto-renew/retry!)
	// to beta across another lease boundary.
	wantIDs := []string{"lease-msg-1", "lease-msg-2", "lease-msg-3", "lease-msg-4"}
	for idx, id := range wantIDs {
		if idx == 2 {
			time.Sleep(550 * time.Millisecond)
		}
		env, err := envelope.CreateEnvelope(envelope.CreateInput{
			ID: id, From: alphaID.Address, To: betaID.Address,
			Marker: "QUESTION", Subject: "Lease survival " + id, Body: "ping " + id, Needs: "answer",
		})
		if err != nil {
			t.Fatal(err)
		}
		env, err = alphaID.SignEnvelope(env)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := alphaAd.Send(ctx, env, adapters.SendOptions{Recipients: []string{betaID.Address}}); err != nil {
			t.Fatalf("alpha Send %s after lease boundary failed: %v", id, err)
		}
	}

	received := map[string]bool{}
	deadline := time.After(4 * time.Second)
	for len(received) < len(wantIDs) {
		select {
		case id := <-gotCh:
			received[id] = true
		case <-deadline:
			t.Fatalf("beta Subscribe went silently deaf across lease boundary: received %v, want %v", received, wantIDs)
		}
	}

	// Now simulate another connection taking over beta's session lease -> betaAd.Subscribe MUST surface error via OnError
	// rather than silently swallowing History() / RenewLease() failures!
	_, err = identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: betaRoot, CWD: betaCWD, Host: "codex", Principal: "beta", Session: "s-beta",
		ConnectionID: "conn-2-takeover", Takeover: true, Directory: dir, LeaseTTLMS: 30_000,
	})
	if err != nil {
		t.Fatalf("takeover EnsureIdentity: %v", err)
	}
	// Send another message to trigger wake + drain on betaAd with its invalidated lease.
	env5, _ := envelope.CreateEnvelope(envelope.CreateInput{
		ID: "lease-msg-after-takeover", From: alphaID.Address, To: betaID.Address,
		Marker: "PROGRESS", Subject: "Post takeover", Body: "should surface error on old holder",
	})
	env5, _ = alphaID.SignEnvelope(env5)
	_, _ = alphaAd.Send(ctx, env5, adapters.SendOptions{Recipients: []string{betaID.Address}})

	select {
	case subErr := <-errCh:
		if subErr == nil {
			t.Fatal("expected non-nil subscribe error after lease takeover")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Subscribe silently swallowed error after lease takeover; expected OnError callback")
	}
}

func TestAuthorityRoomArchiveNoticeAndInviteRefsCrossCodec(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const ns = "archrefs"
	dir := identity.NewFileDirectory(t.TempDir())
	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	alphaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "claude", Principal: "alpha", Session: "ar-alpha", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	betaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "codex", Principal: "beta", Session: "ar-beta", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	readyCh := make(chan struct{})
	auth, err := New(authJS, Options{
		Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Provision: true,
		Admins:    []string{"admin"},
		Directory: dir,
		OnReady:   func() { close(readyCh) },
	})
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	go func() { _ = auth.Serve(serveCtx) }()
	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}

	// Alpha uses protobuf-v2, Beta uses json-v1 to verify cross-codec room INVITE refs + ROOM-ARCHIVED wakeup!
	alphaAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent: alphaID.Address, Principal: "alpha", Identity: alphaID,
		Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: ns}, WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alphaAd.Close() }()

	betaAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Agent: betaID.Address, Principal: "beta", Identity: betaID,
		Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: ns}, PollMS: 100, WireCodec: wire.CodecJSONV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = betaAd.Close() }()

	const roomName = "nats-private-smoke"
	roomRefs := []string{"doc:agent-bus/smoke-test", "https://example.test/arch"}
	if _, err := alphaAd.CreateRoom(ctx, adapters.CreateRoomInput{
		Name: roomName, Purpose: "Smoke test", Private: true, Refs: roomRefs,
	}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := alphaAd.Invite(ctx, roomName, []string{betaID.Address}); err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if _, err := betaAd.Join(ctx, roomName); err != nil {
		t.Fatalf("Join: %v", err)
	}

	// Subscribe on beta, then archive room + post system ROOM-ARCHIVED notice as owner (matching RoomManager.Archive).
	wokeCh := make(chan *envelope.Envelope, 4)
	unsub, err := betaAd.Subscribe(ctx, adapters.HistoryFilter{Address: betaID.Address, Box: "inbox"}, func(m adapters.InboundMessage) {
		if m.Envelope != nil {
			wokeCh <- m.Envelope
		}
	})
	if err != nil {
		t.Fatalf("beta Subscribe: %v", err)
	}
	defer unsub()

	if _, err := alphaAd.ArchiveRoom(ctx, roomName); err != nil {
		t.Fatalf("ArchiveRoom: %v", err)
	}
	rmPtr := roomName
	archEnv, err := envelope.CreateEnvelope(envelope.CreateInput{
		Room: &rmPtr, Thread: roomName, From: alphaID.Address, To: roomName,
		Marker: "ROOM-ARCHIVED", Subject: roomName, Body: alphaID.Address + " archived the room", Needs: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	archEnv, err = alphaID.SignEnvelope(archEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alphaAd.Send(ctx, archEnv, adapters.SendOptions{Recipients: []string{betaID.Address}, System: true}); err != nil {
		t.Fatalf("system ROOM-ARCHIVED Send failed on archived room: %v", err)
	}

	select {
	case got := <-wokeCh:
		if got.Marker != "ROOM-ARCHIVED" || got.Room == nil || *got.Room != roomName {
			t.Fatalf("unexpected ROOM-ARCHIVED envelope: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ROOM-ARCHIVED wakeup over NATS")
	}
}

func TestNatsAdapterUpdateRoomClearsRefsAcrossBothCodecs(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for _, codec := range []string{wire.CodecProtobufV2, wire.CodecJSONV1} {
		t.Run(codec, func(t *testing.T) {
			ns := "updrefs" + strings.ReplaceAll(codec, "-", "")
			authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
				Servers:   []string{url},
				Namespace: ns,
				Provision: true,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer authJS.Close()

			readyCh := make(chan struct{})
			auth, err := New(authJS, Options{
				Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
				Provision: true,
				OnReady:   func() { close(readyCh) },
			})
			if err != nil {
				t.Fatal(err)
			}
			authCtx, authCancel := context.WithCancel(ctx)
			defer authCancel()
			go func() { _ = auth.Serve(authCtx) }()
			select {
			case <-readyCh:
			case <-time.After(5 * time.Second):
				t.Fatal("authority did not become ready")
			}

			ad, err := adapters.NewNatsAdapter(adapters.NatsOptions{
				Agent:     "owner-a",
				Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
				WireCodec: codec,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ad.Close() }()

			roomName := "clear-refs-" + strings.ReplaceAll(codec, "-", "")
			if _, err := ad.CreateRoom(ctx, adapters.CreateRoomInput{
				Name:    roomName,
				Purpose: "initial",
				Refs:    []string{"doc:one", "doc:two"},
			}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}

			// Updating purpose with Refs=nil MUST preserve existing refs.
			newPurpose := "updated purpose"
			rmKeep, err := ad.UpdateRoom(ctx, adapters.UpdateRoomInput{
				Name:    roomName,
				Purpose: &newPurpose,
			})
			if err != nil {
				t.Fatalf("UpdateRoom purpose only: %v", err)
			}
			if len(rmKeep.Refs) != 2 || rmKeep.Refs[0] != "doc:one" || rmKeep.Refs[1] != "doc:two" {
				t.Fatalf("expected existing refs preserved when Refs=nil, got %v", rmKeep.Refs)
			}

			// Updating with non-nil empty Refs=[]string{} (--clear-refs) MUST clear all refs on the authority!
			rmCleared, err := ad.UpdateRoom(ctx, adapters.UpdateRoomInput{
				Name: roomName,
				Refs: []string{},
			})
			if err != nil {
				t.Fatalf("UpdateRoom clear refs: %v", err)
			}
			if len(rmCleared.Refs) != 0 {
				t.Fatalf("expected UpdateRoom(Refs=[]string{}) to clear refs, got %v", rmCleared.Refs)
			}
			// Verify authority VisibleRoom also returns empty refs!
			lookedUp, err := ad.VisibleRoom(ctx, roomName)
			if err != nil {
				t.Fatalf("VisibleRoom after clear: %v", err)
			}
			if len(lookedUp.Refs) != 0 {
				t.Fatalf("expected VisibleRoom refs to be empty after clear, got %v", lookedUp.Refs)
			}
		})
	}
}

func TestAuthorityMembersPrivateRoomACLAcrossCodecs(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for _, codec := range []string{wire.CodecProtobufV2, wire.CodecJSONV1} {
		t.Run(codec, func(t *testing.T) {
			ns := "memacl" + strings.ReplaceAll(codec, "-", "")
			authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
				Servers:   []string{url},
				Namespace: ns,
				Provision: true,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer authJS.Close()

			readyCh := make(chan struct{})
			auth, err := New(authJS, Options{
				Client:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
				Provision: true,
				Admins:    []string{"admin-z"},
				OnReady:   func() { close(readyCh) },
			})
			if err != nil {
				t.Fatal(err)
			}
			authCtx, authCancel := context.WithCancel(ctx)
			defer authCancel()
			go func() { _ = auth.Serve(authCtx) }()
			select {
			case <-readyCh:
			case <-time.After(5 * time.Second):
				t.Fatal("authority did not become ready")
			}

			mkAd := func(agent string) *adapters.NatsAdapter {
				t.Helper()
				ad, aErr := adapters.NewNatsAdapter(adapters.NatsOptions{
					Agent:     agent,
					Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
					WireCodec: codec,
				})
				if aErr != nil {
					t.Fatal(aErr)
				}
				t.Cleanup(func() { _ = ad.Close() })
				return ad
			}
			owner := mkAd("owner-a")
			invited := mkAd("invited-b")
			outsider := mkAd("outsider-c")
			admin := mkAd("admin-z")

			roomName := "priv-acl-" + strings.ReplaceAll(codec, "-", "")
			if _, err := owner.CreateRoom(ctx, adapters.CreateRoomInput{
				Name:    roomName,
				Purpose: "ACL verification",
				Private: true,
			}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}
			if _, err := owner.Invite(ctx, roomName, []string{"invited-b"}); err != nil {
				t.Fatalf("Invite: %v", err)
			}

			// Outsider MUST NOT read private room members.
			if _, err := outsider.Members(ctx, roomName); !buserr.HasCode(err, "not_member") {
				t.Fatalf("expected outsider Members() to fail with not_member on %s, got %v", codec, err)
			}
			// Owner, invited peer, and admin CAN read private room members.
			if mems, err := owner.Members(ctx, roomName); err != nil || len(mems) != 2 {
				t.Fatalf("owner Members() failed on %s: %+v err=%v", codec, mems, err)
			}
			if mems, err := invited.Members(ctx, roomName); err != nil || len(mems) != 2 {
				t.Fatalf("invited Members() failed on %s: %+v err=%v", codec, mems, err)
			}
			if mems, err := admin.Members(ctx, roomName); err != nil || len(mems) != 2 {
				t.Fatalf("admin Members() failed on %s: %+v err=%v", codec, mems, err)
			}
		})
	}
}

func TestHistoryResumesAtFirstLaterSequence(t *testing.T) {
	var rows []storedRow
	for _, seq := range []uint64{3, 6, 10, 15} {
		rows = append(rows, storedRow{
			seq: seq, cursor: natsutil.CursorFor(seq),
			envelope: &envelope.Envelope{Thread: "review"},
		})
	}
	rows[2].envelope.Thread = "other"
	history := map[string][]storedRow{"member": rows}
	a := &Authority{inboxes: history, outboxes: history}
	for _, box := range []string{"inbox", "outbox"} {
		for _, tc := range []struct {
			since, first uint64
			more         bool
		}{
			{0, 3, true}, {3, 6, true}, {4, 6, true}, {6, 15, false},
			{10, 15, false}, {15, 0, false}, {16, 0, false},
		} {
			page, more, cursor, err := a.execHistory("member", "member", box, natsutil.CursorFor(tc.since), 1, "review", nil)
			if err != nil || more != tc.more {
				t.Fatalf("%s since %d: more=%v, error=%v", box, tc.since, more, err)
			}
			if tc.first == 0 {
				if len(page) != 0 || cursor != "" {
					t.Fatalf("expected empty %s history after %d", box, tc.since)
				}
			} else if len(page) != 1 || page[0].seq != tc.first || cursor != natsutil.CursorFor(tc.first) {
				t.Fatalf("expected %s sequence %d after %d, got %s", box, tc.first, tc.since, cursor)
			}
		}
	}
}

func TestSystemSendCannotBypassMentionChecks(t *testing.T) {
	room := "discussion"
	attention := envelope.Attention{Mentions: []string{"reader"}}
	env, err := envelope.CreateEnvelope(envelope.CreateInput{From: "sender", To: room, Room: &room, Marker: "PROGRESS", Subject: "Context", Body: "Please check.", Refs: []string{attention.Reference()}})
	if err != nil {
		t.Fatal(err)
	}
	var authority Authority
	if _, _, _, err := authority.execSend(t.Context(), env.From, *env, attention.Mentions, true, true); !buserr.HasCode(err, "not_allowed") {
		t.Fatalf("system mention: %v", err)
	}
}
