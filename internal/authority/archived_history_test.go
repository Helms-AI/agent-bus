package authority

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/storage"
)

type archivedHistoryHarness struct {
	auth    *Authority
	store   storage.Store
	clients map[string]*adapters.NatsAdapter
	cleanup func()
}

func startArchivedHistoryHarness(t *testing.T, policy *roomarchive.Policy, wireCodec string, agents ...string) *archivedHistoryHarness {
	t.Helper()
	url, stopBroker := startTestJetStreamServer(t)
	ctx, cancel := context.WithCancel(context.Background())

	dir := identity.NewFileDirectory(t.TempDir())
	cc := natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: "archbus",
		Provision: true,
	}
	authJS, err := natsutil.OpenJetStream(ctx, cc, nil)
	if err != nil {
		cancel()
		stopBroker()
		t.Fatalf("OpenJetStream: %v", err)
	}

	identities := make(map[string]*identity.Session, len(agents))
	for _, ag := range agents {
		id, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
			Root: t.TempDir(), CWD: t.TempDir(), Host: "claude", Principal: ag, Session: "s-" + ag, Directory: dir,
		})
		if err != nil {
			authJS.Close()
			cancel()
			stopBroker()
			t.Fatalf("EnsureIdentity(%s): %v", ag, err)
		}
		identities[ag] = id
	}

	ready := make(chan struct{}, 1)
	auth, err := New(authJS, Options{
		Client:      cc,
		Provision:   true,
		Admins:      []string{"admin"},
		Directory:   dir,
		RoomArchive: policy,
		OnReady: func() {
			select {
			case ready <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		authJS.Close()
		cancel()
		stopBroker()
		t.Fatalf("authority.New: %v", err)
	}
	if err := auth.Setup(ctx, true); err != nil {
		auth.Close()
		authJS.Close()
		cancel()
		stopBroker()
		t.Fatalf("authority.Setup: %v", err)
	}
	go func() { _ = auth.Serve(ctx) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		auth.Close()
		authJS.Close()
		cancel()
		stopBroker()
		t.Fatal("authority not ready")
	}

	clients := make(map[string]*adapters.NatsAdapter, len(agents))
	for _, ag := range agents {
		ad, err := adapters.NewNatsAdapter(adapters.NatsOptions{
			Name:      "nats",
			Agent:     identities[ag].Address,
			Principal: ag,
			Config:    cc,
			Identity:  identities[ag],
			WireCodec: wireCodec,
		})
		if err != nil {
			auth.Close()
			authJS.Close()
			cancel()
			stopBroker()
			t.Fatalf("NewNatsAdapter(%s): %v", ag, err)
		}
		clients[ag] = ad
	}

	cleanup := func() {
		for _, ad := range clients {
			_ = ad.Close()
		}
		cancel()
		auth.Close()
		authJS.Close()
		stopBroker()
	}
	t.Cleanup(cleanup)

	var st storage.Store
	if policy != nil {
		st = policy.Stores["main"]
	}
	return &archivedHistoryHarness{auth: auth, store: st, clients: clients, cleanup: cleanup}
}

func makeArchivedPolicy(t *testing.T, st storage.Store) *roomarchive.Policy {
	t.Helper()
	if st == nil {
		var err error
		st, err = storage.Providers["local"](map[string]any{"path": t.TempDir()}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	return &roomarchive.Policy{
		Stores: map[string]storage.Store{"main": st},
		Rules:  []roomarchive.Rule{{Rooms: "ticket-*", Store: "main", Keep: 24 * time.Hour}},
	}
}

func makeRoomMsg(t *testing.T, from, room, body string) *envelope.Envelope {
	t.Helper()
	e, err := envelope.CreateEnvelope(envelope.CreateInput{
		From:    from,
		To:      room,
		Room:    &room,
		Marker:  "PROGRESS",
		Subject: "Archived note",
		Body:    body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestArchivedHistoryNotConfigured(t *testing.T) {
	h := startArchivedHistoryHarness(t, nil, "protobuf-v2", "alice")
	ahc, ok := any(h.clients["alice"]).(adapters.ArchivedRoomHistoryCapable)
	if !ok {
		t.Fatal("NatsAdapter does not implement ArchivedRoomHistoryCapable")
	}
	_, err := ahc.ArchivedRoomHistory(context.Background(), adapters.ArchivedRoomHistoryQuery{Room: "ticket-1"})
	if !buserr.HasCode(err, "archive_not_configured") {
		t.Fatalf("err = %v; want archive_not_configured", err)
	}
}

func TestArchivedHistoryAllowsFormerMemberAndAdmin(t *testing.T) {
	for _, codec := range []string{"protobuf-v2", "json-v1"} {
		t.Run(codec, func(t *testing.T) {
			policy := makeArchivedPolicy(t, nil)
			h := startArchivedHistoryHarness(t, policy, codec, "alice", "former", "invited", "admin")
			ctx := context.Background()

			room := "ticket-42"
			rec := roomarchive.Record{
				Namespace: "archbus",
				Log:       "log-1",
				Room:      adapters.Room{Name: room, Owner: "alice", State: "archived", Private: true},
				Members: []adapters.RoomMember{
					{Address: h.clients["alice"].Agent(), Status: "member"},
					{Address: h.clients["former"].Agent(), Status: "left"},
					{Address: h.clients["invited"].Agent(), Status: "invited"},
				},
				Messages: []roomarchive.Message{
					{Seq: 10, Envelope: makeRoomMsg(t, "alice", room, "first")},
					{Seq: 20, Envelope: makeRoomMsg(t, "former", room, "second")},
				},
			}
			if err := roomarchive.Keep(ctx, h.store, rec); err != nil {
				t.Fatal(err)
			}

			for _, who := range []string{"alice", "former", "admin"} {
				ahc, ok := any(h.clients[who]).(adapters.ArchivedRoomHistoryCapable)
				if !ok {
					t.Fatal("NatsAdapter does not implement ArchivedRoomHistoryCapable")
				}
				page, err := ahc.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: room, Limit: 10})
				if err != nil {
					t.Fatalf("%s ArchivedRoomHistory: %v", who, err)
				}
				if len(page.Rows) != 2 || page.Rows[0].Seq != 10 || page.Rows[1].Seq != 20 || page.HasMore {
					t.Fatalf("%s got rows=%d hasMore=%v; want 2, false", who, len(page.Rows), page.HasMore)
				}
			}

			// Invited-only user was never a member and must be denied.
			invAHC := any(h.clients["invited"]).(adapters.ArchivedRoomHistoryCapable)
			if _, err := invAHC.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: room}); !buserr.HasCode(err, "not_member") {
				t.Fatalf("invited user err = %v; want not_member", err)
			}
		})
	}
}

func TestArchivedHistoryDeniesNonMember(t *testing.T) {
	policy := makeArchivedPolicy(t, nil)
	h := startArchivedHistoryHarness(t, policy, "protobuf-v2", "alice", "outsider")
	ctx := context.Background()

	room := "ticket-99"
	rec := roomarchive.Record{
		Namespace: "archbus",
		Log:       "log-1",
		Room:      adapters.Room{Name: room, Owner: "alice", State: "archived"},
		Members:   []adapters.RoomMember{{Address: h.clients["alice"].Agent(), Status: "member"}},
		Messages:  []roomarchive.Message{{Seq: 5, Envelope: makeRoomMsg(t, "alice", room, "secret")}},
	}
	if err := roomarchive.Keep(ctx, h.store, rec); err != nil {
		t.Fatal(err)
	}

	outAHC, ok := any(h.clients["outsider"]).(adapters.ArchivedRoomHistoryCapable)
	if !ok {
		t.Fatal("NatsAdapter does not implement ArchivedRoomHistoryCapable")
	}
	_, err := outAHC.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: room})
	if !buserr.HasCode(err, "not_member") {
		t.Fatalf("outsider err = %v; want not_member", err)
	}
}

func TestArchivedHistoryPaginatesWithinByteCap(t *testing.T) {
	policy := makeArchivedPolicy(t, nil)
	h := startArchivedHistoryHarness(t, policy, "protobuf-v2", "alice")
	ctx := context.Background()

	// 110 small messages -> verify MaxRoomHistoryLimit = 100 clamping and cursor paging.
	room := "ticket-bulk"
	msgs := make([]roomarchive.Message, 0, 110)
	for i := 1; i <= 110; i++ {
		msgs = append(msgs, roomarchive.Message{
			Seq:      uint64(i),
			Envelope: makeRoomMsg(t, "alice", room, fmt.Sprintf("msg-%d", i)),
		})
	}
	if err := roomarchive.Keep(ctx, h.store, roomarchive.Record{
		Namespace: "archbus",
		Log:       "log-1",
		Room:      adapters.Room{Name: room, Owner: "alice", State: "archived"},
		Members:   []adapters.RoomMember{{Address: h.clients["alice"].Agent(), Status: "member"}},
		Messages:  msgs,
	}); err != nil {
		t.Fatal(err)
	}

	ahc, ok := any(h.clients["alice"]).(adapters.ArchivedRoomHistoryCapable)
	if !ok {
		t.Fatal("NatsAdapter does not implement ArchivedRoomHistoryCapable")
	}
	p1, err := ahc.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: room, Limit: 500})
	if err != nil {
		t.Fatalf("ArchivedRoomHistory(500): %v", err)
	}
	if len(p1.Rows) != adapters.MaxRoomHistoryLimit || !p1.HasMore || p1.Rows[0].Seq != 11 || p1.Rows[99].Seq != 110 {
		t.Fatalf("p1 len=%d hasMore=%v first=%d last=%d", len(p1.Rows), p1.HasMore, p1.Rows[0].Seq, p1.Rows[len(p1.Rows)-1].Seq)
	}
	p2, err := ahc.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: room, BeforeSeq: p1.NextBefore, Limit: 50})
	if err != nil {
		t.Fatalf("ArchivedRoomHistory(before): %v", err)
	}
	if len(p2.Rows) != 10 || p2.HasMore || p2.Rows[0].Seq != 1 || p2.Rows[9].Seq != 10 {
		t.Fatalf("p2 len=%d hasMore=%v", len(p2.Rows), p2.HasMore)
	}
	pf, err := ahc.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: room, AfterSeq: 105, Limit: 3})
	if err != nil {
		t.Fatalf("ArchivedRoomHistory(after): %v", err)
	}
	if len(pf.Rows) != 3 || !pf.HasMore || pf.Rows[0].Seq != 106 || pf.Rows[2].Seq != 108 {
		t.Fatalf("pf len=%d hasMore=%v", len(pf.Rows), pf.HasMore)
	}

	// Large payloads -> verify 1 MiB cumulative byte cap.
	heavyRoom := "ticket-heavy"
	bigBody := strings.Repeat("x", 220*1024)
	heavyMsgs := make([]roomarchive.Message, 0, 8)
	for i := 1; i <= 8; i++ {
		heavyMsgs = append(heavyMsgs, roomarchive.Message{
			Seq:      uint64(i),
			Envelope: makeRoomMsg(t, "alice", heavyRoom, bigBody),
		})
	}
	if err := roomarchive.Keep(ctx, h.store, roomarchive.Record{
		Namespace: "archbus",
		Log:       "log-a",
		Room:      adapters.Room{Name: heavyRoom, Owner: "alice", State: "archived"},
		Members:   []adapters.RoomMember{{Address: h.clients["alice"].Agent(), Status: "member"}},
		Messages:  heavyMsgs,
	}); err != nil {
		t.Fatal(err)
	}
	// Also save a second log to test --log disambiguation.
	if err := roomarchive.Keep(ctx, h.store, roomarchive.Record{
		Namespace: "archbus",
		Log:       "log-b",
		Room:      adapters.Room{Name: heavyRoom, Owner: "alice", State: "archived"},
		Members:   []adapters.RoomMember{{Address: h.clients["alice"].Agent(), Status: "member"}},
		Messages:  heavyMsgs[:1],
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ahc.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: heavyRoom}); !buserr.HasCode(err, "archive_ambiguous") {
		t.Fatalf("ambiguous log err = %v; want archive_ambiguous", err)
	}
	heavyPage, err := ahc.ArchivedRoomHistory(ctx, adapters.ArchivedRoomHistoryQuery{Room: heavyRoom, Log: "log-a", Limit: 100})
	if err != nil {
		t.Fatalf("ArchivedRoomHistory(heavy): %v", err)
	}
	if len(heavyPage.Rows) >= 8 || len(heavyPage.Rows) == 0 || !heavyPage.HasMore {
		t.Fatalf("heavyPage rows=%d hasMore=%v; want 1..7 and true", len(heavyPage.Rows), heavyPage.HasMore)
	}
}

type leakingStore struct {
	value string
}

func (s leakingStore) Save(context.Context, string, []byte) error { return nil }
func (s leakingStore) List(context.Context, string) ([]string, error) {
	return nil, buserr.New("storage_unavailable", "R2 list failed with "+s.value)
}
func (s leakingStore) Read(context.Context, string) ([]byte, error) {
	return nil, buserr.New("storage_unavailable", "R2 read failed with "+s.value)
}

func TestArchivedHistoryScrubsStorageErrors(t *testing.T) {
	fixtureVal := strings.Join([]string{"r2", "test", "fixture", "9876543210"}, "-")
	secrets.RegisterSecret(fixtureVal)
	policy := makeArchivedPolicy(t, leakingStore{value: fixtureVal})
	h := startArchivedHistoryHarness(t, policy, "protobuf-v2", "alice")

	ahc, ok := any(h.clients["alice"]).(adapters.ArchivedRoomHistoryCapable)
	if !ok {
		t.Fatal("NatsAdapter does not implement ArchivedRoomHistoryCapable")
	}
	_, err := ahc.ArchivedRoomHistory(context.Background(), adapters.ArchivedRoomHistoryQuery{Room: "ticket-leak"})
	if err == nil {
		t.Fatal("expected storage error, got nil")
	}
	if strings.Contains(err.Error(), fixtureVal) {
		t.Fatalf("storage error leaked fixture value: %q", err.Error())
	}
}
