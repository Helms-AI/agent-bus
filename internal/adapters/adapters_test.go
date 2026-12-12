package adapters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/ryanhelms/agent-bus/internal/crypto"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

func runAdapterRoomContract(t *testing.T, label string, makePair func() (Adapter, Adapter, Adapter)) {
	t.Helper()
	ctx := context.Background()
	a, b, c := makePair()
	defer func() { _ = a.Close(); _ = b.Close(); _ = c.Close() }()

	e1, _ := envelope.CreateEnvelope(envelope.CreateInput{From: "agent-a", To: "agent-b", Marker: "PROGRESS", Subject: "PROJ-1", Body: "hi"})
	rec, err := a.Send(ctx, e1, SendOptions{Recipients: []string{"agent-b"}})
	if err != nil || rec.Duplicate {
		t.Fatalf("%s Send failed: %+v err=%v", label, rec, err)
	}
	// Duplicate idempotent delivery
	recDup, err := a.Send(ctx, e1, SendOptions{Recipients: []string{"agent-b"}})
	if err != nil || !recDup.Duplicate {
		t.Fatalf("%s expected duplicate=true: %+v err=%v", label, recDup, err)
	}

	hist, err := b.History(ctx, HistoryFilter{Address: "agent-b"})
	if err != nil || len(hist) != 1 || hist[0].Envelope.ID != e1.ID {
		t.Fatalf("%s History mismatch: %+v err=%v", label, hist, err)
	}

	// Path traversal / identity binding checks
	if errEnv, _ := envelope.CreateEnvelope(envelope.CreateInput{From: "agent-c", To: "agent-b", Marker: "PROGRESS", Subject: "PROJ-1"}); true {
		if _, err := a.Send(ctx, errEnv, SendOptions{}); !buserr.HasCode(err, "identity") {
			t.Fatalf("%s expected identity error for spoofed sender, got %v", label, err)
		}
	}

	ra, okA := a.(RoomCapable)
	rb, okB := b.(RoomCapable)
	rc, okC := c.(RoomCapable)
	if !okA || !okB || !okC {
		t.Fatalf("%s expected RoomCapable", label)
	}

	// Concurrent private createRoom race -> exactly 1 creator wins; loser receives room_conflict (no private metadata leak)
	var wg sync.WaitGroup
	createdFlags := make([]bool, 2)
	conflictFlags := make([]bool, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		r, err := ra.CreateRoom(ctx, CreateRoomInput{Name: "work-room", Private: true, Refs: []string{"https://example.test/1"}})
		if err != nil {
			if buserr.HasCode(err, "room_conflict") {
				conflictFlags[0] = true
				return
			}
			t.Errorf("%s create A: %v", label, err)
			return
		}
		createdFlags[0] = r.Created
	}()
	go func() {
		defer wg.Done()
		r, err := rb.CreateRoom(ctx, CreateRoomInput{Name: "work-room", Private: true, Refs: []string{"https://example.test/1"}})
		if err != nil {
			if buserr.HasCode(err, "room_conflict") {
				conflictFlags[1] = true
				return
			}
			t.Errorf("%s create B: %v", label, err)
			return
		}
		createdFlags[1] = r.Created
	}()
	wg.Wait()
	if createdFlags[0] == createdFlags[1] || conflictFlags[0] == conflictFlags[1] || createdFlags[0] == conflictFlags[0] {
		t.Fatalf("%s expected 1 created=true and 1 room_conflict in private race, got created=%v conflict=%v", label, createdFlags, conflictFlags)
	}

	// Non-member C cannot join or inspect private room membership directly
	if _, err := rc.Join(ctx, "work-room"); !buserr.HasCode(err, "not_invited") {
		t.Fatalf("%s expected not_invited for C, got %v", label, err)
	}
	if _, err := rc.Members(ctx, "work-room"); !buserr.HasCode(err, "not_member") {
		t.Fatalf("%s expected not_member for uninvited C Members(), got %v", label, err)
	}

	// Owner invites C -> C joins -> visible & can post
	ownerAd, guestAd := a, c
	if createdFlags[1] {
		ownerAd = b
	}
	if _, err := ownerAd.(RoomCapable).Invite(ctx, "work-room", []string{"agent-c"}); err != nil {
		t.Fatalf("%s Invite failed: %v", label, err)
	}
	if _, err := rc.Join(ctx, "work-room"); err != nil {
		t.Fatalf("%s Join after invite failed: %v", label, err)
	}
	roomName := "work-room"
	rmMsg, _ := envelope.CreateEnvelope(envelope.CreateInput{From: "agent-c", To: roomName, Room: &roomName, Marker: "PROGRESS", Subject: "PROJ-1", Body: "joined"})
	if _, err := guestAd.Send(ctx, rmMsg, SendOptions{Recipients: []string{ownerAd.Agent()}}); err != nil {
		t.Fatalf("%s room post failed: %v", label, err)
	}

	// Non-owner cannot archive
	otherAd := b
	if ownerAd == b {
		otherAd = a
	}
	if _, err := otherAd.(RoomCapable).ArchiveRoom(ctx, "work-room"); !buserr.HasCode(err, "forbidden") {
		t.Fatalf("%s expected forbidden for non-owner archive, got %v", label, err)
	}
	archived, err := ownerAd.(RoomCapable).ArchiveRoom(ctx, "work-room")
	if err != nil || archived.State != "archived" {
		t.Fatalf("%s ArchiveRoom failed: %+v err=%v", label, archived, err)
	}
}

func TestFakeAndLocalAdaptersContract(t *testing.T) {
	t.Run("fake", func(t *testing.T) {
		hub := NewFakeHub()
		runAdapterRoomContract(t, "fake", func() (Adapter, Adapter, Adapter) {
			return NewFakeAdapter(FakeOptions{Agent: "agent-a", Hub: hub}),
				NewFakeAdapter(FakeOptions{Agent: "agent-b", Hub: hub}),
				NewFakeAdapter(FakeOptions{Agent: "agent-c", Hub: hub})
		})
	})

	t.Run("local", func(t *testing.T) {
		root := t.TempDir()
		runAdapterRoomContract(t, "local", func() (Adapter, Adapter, Adapter) {
			a, err := NewLocalAdapter(LocalOptions{Agent: "agent-a", Root: root})
			if err != nil {
				t.Fatal(err)
			}
			b, err := NewLocalAdapter(LocalOptions{Agent: "agent-b", Root: root})
			if err != nil {
				t.Fatal(err)
			}
			c, err := NewLocalAdapter(LocalOptions{Agent: "agent-c", Root: root})
			if err != nil {
				t.Fatal(err)
			}
			return a, b, c
		})
	})
}

func TestSlackAdapterHTTPAndEnroll(t *testing.T) {
	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":       true,
				"channels": []any{map[string]any{"id": "C12345", "name": "agent-bus"}},
			})
		case "/chat.postMessage":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			posted = append(posted, body)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1700000001.000100"})
		case "/conversations.history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"messages": []any{
					map[string]any{"ts": "1700000002.000100", "user": "U0USER1", "text": "STATUS check queue"},
				},
			})
		case "/auth.test":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "unknown_method"})
		}
	}))
	defer srv.Close()

	ad := NewSlackAdapter(SlackOptions{
		Agent:   "agent-a",
		Channel: "agent-bus",
		APIBase: srv.URL,
		Env:     map[string]string{SlackEnvBot: "fake-" + "bot-val"},
		Users:   map[string]string{"operator": "U0USER1"},
	})
	if _, err := ad.Issue("agent-b", "", func(string) string { return "" }); !buserr.HasCode(err, "credential_missing") {
		t.Fatalf("expected credential_missing, got %v", err)
	}
	env, _ := envelope.CreateEnvelope(envelope.CreateInput{From: "agent-a", To: "agent-b", Marker: "PROGRESS", Subject: "PROJ-1", Body: "ok"})
	rec, err := ad.Send(context.Background(), env, SendOptions{})
	if err != nil || rec.Ref != "slack:C12345/1700000001.000100" || len(posted) != 1 {
		t.Fatalf("Slack Send mismatch: rec=%+v err=%v", rec, err)
	}
	room := "agent-bus"
	env.Room = &room
	if _, err := ad.Send(t.Context(), env, SendOptions{}); !buserr.HasCode(err, "unknown_recipient") || len(posted) != 1 {
		t.Fatalf("private post reached a Slack channel: %v", err)
	}
	env.To = "operator"
	ad.users[env.To] = "U1234567"
	if _, err := ad.Send(t.Context(), env, SendOptions{}); err != nil || len(posted) != 2 || posted[1]["channel"] != "U1234567" {
		t.Fatalf("mapped private recipient: %v", err)
	}
	env.To = room
	env.Refs = []string{envelope.Attention{Mentions: []string{"operator"}}.Reference()}
	if _, err := ad.Send(t.Context(), env, SendOptions{}); err != nil || len(posted) != 3 || posted[2]["channel"] != "C12345" {
		t.Fatalf("room mention routing: %v", err)
	}
	if posted[2]["mrkdwn"] != false || posted[2]["link_names"] != false {
		t.Fatal("Slack must not expand message content into native pings")
	}
	text, _ := posted[2]["text"].(string)
	framed, err := envelope.ParseText(text)
	if err != nil || len(envelope.AttentionFor(framed).Mentions) != 1 {
		t.Fatalf("lost signed metadata: %v", err)
	}
	ad.users["operator"] = "U0USER1"
	hist, err := ad.History(context.Background(), HistoryFilter{})
	if err != nil || len(hist) != 1 || hist[0].Envelope.From != "operator" || hist[0].Envelope.Marker != "STATUS" {
		t.Fatalf("Slack person history mismatch: %+v err=%v", hist, err)
	}
}

func startAdapterTestNATS(t *testing.T) (string, func()) {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("natsserver.NewServer: %v", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	return srv.ClientURL(), srv.Shutdown
}

func TestNatsAdapterAutoFallbackToLegacyJSONv1(t *testing.T) {
	url, stopBroker := startAdapterTestNATS(t)
	defer stopBroker()

	ctx := context.Background()
	ns := "legacybus"
	paths, err := natsutil.Subjects(ns)
	if err != nil {
		t.Fatal(err)
	}

	mockConn, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer mockConn.Close()

	curveKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	defer curveKP.Wipe()
	curvePub, _ := curveKP.PublicKey()

	var protoAttempts atomic.Int64
	var jsonAttempts atomic.Int64
	var nodeErrMode atomic.Bool

	sub, err := mockConn.Subscribe(paths.RPC+"*", func(m *nats.Msg) {
		var req struct {
			V           int            `json:"v"`
			Op          string         `json:"op"`
			Input       map[string]any `json:"input"`
			ResponseKey string         `json:"response_key"`
		}
		if err := json.Unmarshal(m.Data, &req); err != nil {
			protoAttempts.Add(1)
			var errPayload map[string]any
			if nodeErrMode.Load() {
				errPayload = map[string]any{
					"v":     1,
					"error": map[string]any{"code": "nats_unavailable", "message": "NATS authority could not complete this request"},
				}
			} else {
				errPayload = map[string]any{
					"v":     1,
					"error": map[string]any{"code": "usage", "message": "malformed NATS RPC JSON"},
				}
			}
			raw, _ := json.Marshal(errPayload)
			_ = mockConn.Publish(m.Reply, raw)
			return
		}
		jsonAttempts.Add(1)
		inner, _ := json.Marshal(map[string]any{
			"v":      1,
			"result": map[string]any{"ok": true, "namespace": ns},
		})
		if req.ResponseKey != "" {
			sealed, sealErr := crypto.CurveSeal(curveKP, inner, req.ResponseKey)
			if sealErr != nil {
				return
			}
			outer, _ := json.Marshal(map[string]any{
				"v":            1,
				"response_key": curvePub,
				"sealed":       base64.StdEncoding.EncodeToString(sealed),
			})
			_ = mockConn.Publish(m.Reply, outer)
			return
		}
		_ = mockConn.Publish(m.Reply, inner)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	_ = mockConn.Flush()

	// 1. Default "auto" adapter tries protobuf-v2 once, falls back to json-v1, caches negotiatedCodec, and succeeds.
	autoAd, err := NewNatsAdapter(NatsOptions{
		Agent:  "alpha",
		Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = autoAd.Close() }()

	if _, err := autoAd.Health(ctx); err != nil {
		t.Fatalf("auto Health against legacy Go v2.1 authority failed: %v", err)
	}
	if protoAttempts.Load() != 1 || jsonAttempts.Load() != 1 {
		t.Fatalf("expected 1 proto probe + 1 json fallback, got proto=%d json=%d", protoAttempts.Load(), jsonAttempts.Load())
	}

	// Second call must hit cached json-v1 directly with zero extra protobuf probes.
	if _, err := autoAd.Health(ctx); err != nil {
		t.Fatalf("cached json-v1 Health failed: %v", err)
	}
	if protoAttempts.Load() != 1 || jsonAttempts.Load() != 2 {
		t.Fatalf("expected cached json-v1 without re-probing proto, got proto=%d json=%d", protoAttempts.Load(), jsonAttempts.Load())
	}

	// 2. Authenticated (Curve-sealed) "auto" adapter also falls back cleanly and decrypts sealed JSON v1 reply.
	dir := identity.NewFileDirectory(t.TempDir())
	alphaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "claude", Principal: "alpha", Session: "s-auto", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	sealedAutoAd, err := NewNatsAdapter(NatsOptions{
		Agent:     alphaID.Address,
		Principal: "alpha",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		Identity:  alphaID,
		WireCodec: wireCodecAuto,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sealedAutoAd.Close() }()
	if _, err := sealedAutoAd.Health(ctx); err != nil {
		t.Fatalf("sealed auto Health against legacy JSON authority failed: %v", err)
	}

	// 3. Mock Node v1.4.0 JSON.parse catch response ("nats_unavailable") also triggers auto-fallback.
	nodeErrMode.Store(true)
	nodeAutoAd, err := NewNatsAdapter(NatsOptions{
		Agent:  "beta",
		Config: natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nodeAutoAd.Close() }()
	if _, err := nodeAutoAd.Health(ctx); err != nil {
		t.Fatalf("auto Health against legacy Node v1.4.0 authority failed: %v", err)
	}

	// 4. Explicit WireCodec: "protobuf-v2" must NOT silently downgrade to json-v1.
	nodeErrMode.Store(false)
	strictProtoAd, err := NewNatsAdapter(NatsOptions{
		Agent:     "gamma",
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: ns},
		WireCodec: wireCodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = strictProtoAd.Close() }()
	if _, err := strictProtoAd.Health(ctx); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error when strict protobuf-v2 talks to JSON-only authority, got %v", err)
	}

	// 5. Protocol SetWireCodecFn overrides explicit WireCodec ("protobuf-v2" -> "json-v1").
	strictProtoAd.SetWireCodecFn(func(context.Context) string { return wireCodecJSONV1 })
	if _, err := strictProtoAd.Health(ctx); err != nil {
		t.Fatalf("expected SetWireCodecFn(json-v1) override to succeed against JSON-only authority, got %v", err)
	}
}
