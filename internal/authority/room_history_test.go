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
)

type roomHistoryHarness struct {
	auth       *Authority
	clients    map[string]*adapters.NatsAdapter
	identities map[string]*identity.Session
	cleanup    func()
}

func startRoomHistoryHarness(t *testing.T, agents ...string) *roomHistoryHarness {
	t.Helper()
	url, stopBroker := startTestJetStreamServer(t)
	ctx, cancel := context.WithCancel(context.Background())

	dir := identity.NewFileDirectory(t.TempDir())
	cc := natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: "histbus",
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
		Client:    cc,
		Provision: true,
		Admins:    []string{"admin"},
		Directory: dir,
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
	return &roomHistoryHarness{auth: auth, clients: clients, identities: identities, cleanup: cleanup}
}

func (h *roomHistoryHarness) postRoomMsg(t *testing.T, ag, room, body string) {
	t.Helper()
	ad := h.clients[ag]
	id := h.identities[ag]
	r := room
	env, err := envelope.CreateEnvelope(envelope.CreateInput{
		From:    ad.Agent(),
		To:      room,
		Room:    &r,
		Thread:  "hist-thread",
		Marker:  "PROGRESS",
		Subject: "History update",
		Body:    body,
	})
	if err != nil {
		t.Fatalf("CreateEnvelope: %v", err)
	}
	signed, err := id.SignEnvelope(env)
	if err != nil {
		t.Fatalf("SignEnvelope: %v", err)
	}
	if _, err := ad.Send(t.Context(), signed, adapters.SendOptions{Recipients: []string{ad.Agent()}}); err != nil {
		t.Fatalf("Send(%s): %v", body, err)
	}
}

func TestRoomHistoryBackwardAndForwardPaging(t *testing.T) {
	h := startRoomHistoryHarness(t, "alpha", "beta", "outsider")
	ctx := t.Context()

	if _, err := h.clients["alpha"].CreateRoom(ctx, adapters.CreateRoomInput{Name: "design", Private: false}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := h.clients["beta"].Join(ctx, "design"); err != nil {
		t.Fatalf("Join: %v", err)
	}
	for i := 1; i <= 7; i++ {
		h.postRoomMsg(t, "alpha", "design", fmt.Sprintf("Message number %d.", i))
	}

	hc, ok := any(h.clients["beta"]).(adapters.RoomHistoryCapable)
	if !ok {
		t.Fatal("NatsAdapter does not implement RoomHistoryCapable")
	}

	// Latest 3 messages (5, 6, 7)
	p1, err := hc.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "design", Limit: 3})
	if err != nil {
		t.Fatalf("RoomHistory page 1: %v", err)
	}
	if len(p1.Rows) != 3 || !p1.HasMore {
		t.Fatalf("page 1 = %d rows, hasMore=%v; want 3, true", len(p1.Rows), p1.HasMore)
	}
	if p1.Rows[0].Envelope.Body != "Message number 5." || p1.Rows[2].Envelope.Body != "Message number 7." {
		t.Fatalf("page 1 bodies = [%q .. %q]; want 5..7", p1.Rows[0].Envelope.Body, p1.Rows[2].Envelope.Body)
	}
	if p1.NextBefore != p1.Rows[0].Seq {
		t.Fatalf("page 1 NextBefore = %d; want %d", p1.NextBefore, p1.Rows[0].Seq)
	}

	// Backward page before page 1 (2, 3, 4)
	p2, err := hc.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "design", BeforeSeq: p1.NextBefore, Limit: 3})
	if err != nil {
		t.Fatalf("RoomHistory page 2: %v", err)
	}
	if len(p2.Rows) != 3 || !p2.HasMore {
		t.Fatalf("page 2 = %d rows, hasMore=%v; want 3, true", len(p2.Rows), p2.HasMore)
	}
	if p2.Rows[0].Envelope.Body != "Message number 2." || p2.Rows[2].Envelope.Body != "Message number 4." {
		t.Fatalf("page 2 bodies = [%q .. %q]; want 2..4", p2.Rows[0].Envelope.Body, p2.Rows[2].Envelope.Body)
	}

	// Backward final page (1)
	p3, err := hc.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "design", BeforeSeq: p2.NextBefore, Limit: 3})
	if err != nil {
		t.Fatalf("RoomHistory page 3: %v", err)
	}
	if len(p3.Rows) != 1 || p3.HasMore || p3.Rows[0].Envelope.Body != "Message number 1." {
		t.Fatalf("page 3 = %+v; want single msg 1, hasMore=false", p3)
	}

	// Forward catch-up after message 2 -> (3, 4, 5)
	fwd, err := hc.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "design", AfterSeq: p2.Rows[0].Seq, Limit: 3})
	if err != nil {
		t.Fatalf("RoomHistory forward: %v", err)
	}
	if len(fwd.Rows) != 3 || !fwd.HasMore {
		t.Fatalf("forward = %d rows, hasMore=%v; want 3, true", len(fwd.Rows), fwd.HasMore)
	}
	if fwd.Rows[0].Envelope.Body != "Message number 3." || fwd.Rows[2].Envelope.Body != "Message number 5." {
		t.Fatalf("forward bodies = [%q .. %q]; want 3..5", fwd.Rows[0].Envelope.Body, fwd.Rows[2].Envelope.Body)
	}

	// Non-member outsider is rejected on public room with not_member
	outHC := any(h.clients["outsider"]).(adapters.RoomHistoryCapable)
	if _, err := outHC.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "design", Limit: 5}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("outsider RoomHistory err = %v; want not_member", err)
	}
}

func TestRoomHistoryClampsLimitAndByteBudget(t *testing.T) {
	h := startRoomHistoryHarness(t, "alpha")
	ctx := t.Context()

	if _, err := h.clients["alpha"].CreateRoom(ctx, adapters.CreateRoomInput{Name: "bulk", Private: false}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	// Post 110 small messages to verify MaxRoomHistoryLimit = 100 clamping.
	for i := 1; i <= 110; i++ {
		h.postRoomMsg(t, "alpha", "bulk", fmt.Sprintf("Bulk item %d.", i))
	}

	hc := any(h.clients["alpha"]).(adapters.RoomHistoryCapable)
	page, err := hc.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "bulk", Limit: 500})
	if err != nil {
		t.Fatalf("RoomHistory(500): %v", err)
	}
	if len(page.Rows) != adapters.MaxRoomHistoryLimit || !page.HasMore {
		t.Fatalf("clamped rows = %d, hasMore=%v; want %d, true", len(page.Rows), page.HasMore, adapters.MaxRoomHistoryLimit)
	}

	// Verify 1 MiB cumulative byte budget cap on large messages.
	if _, err := h.clients["alpha"].CreateRoom(ctx, adapters.CreateRoomInput{Name: "heavy", Private: false}); err != nil {
		t.Fatalf("CreateRoom(heavy): %v", err)
	}
	// Each message ~60 KiB -> 20 messages = ~1.2 MiB > 1 MiB.
	bigBody := "Large payload summary.\n" + strings.Repeat("- Check item payload line.\n", 2300)
	for i := 1; i <= 20; i++ {
		h.postRoomMsg(t, "alpha", "heavy", fmt.Sprintf("Heavy %d.\n%s", i, bigBody))
	}
	heavyPage, err := hc.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "heavy", Limit: 100})
	if err != nil {
		t.Fatalf("RoomHistory(heavy): %v", err)
	}
	if len(heavyPage.Rows) == 0 || len(heavyPage.Rows) >= 20 || !heavyPage.HasMore {
		t.Fatalf("byte-capped rows = %d, hasMore=%v; want 0 < rows < 20 and hasMore=true", len(heavyPage.Rows), heavyPage.HasMore)
	}
}

func TestPrivateRoomRejectsPreJoinReplayByDefault(t *testing.T) {
	h := startRoomHistoryHarness(t, "owner", "invitee", "outsider")
	ctx := t.Context()

	if _, err := h.clients["owner"].CreateRoom(ctx, adapters.CreateRoomInput{Name: "secret", Private: true}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	h.postRoomMsg(t, "owner", "secret", "Pre-join private note.")
	if _, err := h.clients["owner"].Invite(ctx, "secret", []string{h.clients["invitee"].Agent()}); err != nil {
		t.Fatalf("Invite: %v", err)
	}

	// Non-member outsider querying private room history must get no_room (no existence leak).
	outHC := any(h.clients["outsider"]).(adapters.RoomHistoryCapable)
	if _, err := outHC.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: "secret", Limit: 10}); !buserr.HasCode(err, "no_room") {
		t.Fatalf("outsider private RoomHistory err = %v; want no_room", err)
	}

	// Invitee requesting replay_last > 0 on default private room must be rejected with not_allowed.
	invHC := any(h.clients["invitee"]).(adapters.RoomHistoryCapable)
	if _, err := invHC.JoinWithOptions(ctx, "secret", adapters.JoinRoomOptions{ReplayLast: 5}); !buserr.HasCode(err, "not_allowed") {
		t.Fatalf("private join with replay_last=5 err = %v; want not_allowed", err)
	}

	// Invitee joining with replay_last = 0 succeeds with zero replayed messages.
	res, err := invHC.JoinWithOptions(ctx, "secret", adapters.JoinRoomOptions{ReplayLast: 0})
	if err != nil {
		t.Fatalf("private join with replay_last=0: %v", err)
	}
	if len(res.Replayed) != 0 {
		t.Fatalf("replayed = %d; want 0", len(res.Replayed))
	}
}

func TestPrivateRoomAllowsConfiguredReplayOnJoin(t *testing.T) {
	h := startRoomHistoryHarness(t, "owner", "invitee")
	ctx := t.Context()

	replayCap := 3
	if _, err := h.clients["owner"].CreateRoom(ctx, adapters.CreateRoomInput{
		Name:         "briefing",
		Private:      true,
		ReplayOnJoin: &replayCap,
	}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	for i := 1; i <= 5; i++ {
		h.postRoomMsg(t, "owner", "briefing", fmt.Sprintf("Briefing note %d.", i))
	}
	if _, err := h.clients["owner"].Invite(ctx, "briefing", []string{h.clients["invitee"].Agent()}); err != nil {
		t.Fatalf("Invite: %v", err)
	}

	invHC := any(h.clients["invitee"]).(adapters.RoomHistoryCapable)
	// Request 10, clamped to room's ReplayOnJoin=3 -> last 3 messages (3, 4, 5) chronologically.
	res, err := invHC.JoinWithOptions(ctx, "briefing", adapters.JoinRoomOptions{ReplayLast: 10})
	if err != nil {
		t.Fatalf("JoinWithOptions: %v", err)
	}
	if len(res.Replayed) != 3 {
		t.Fatalf("replayed = %d; want 3", len(res.Replayed))
	}
	if res.Replayed[0].Envelope.Body != "Briefing note 3." || res.Replayed[2].Envelope.Body != "Briefing note 5." {
		t.Fatalf("replayed bodies = [%q .. %q]; want 3..5", res.Replayed[0].Envelope.Body, res.Replayed[2].Envelope.Body)
	}
}

func TestPublicRoomDefaultsReplayOnJoinTo25(t *testing.T) {
	h := startRoomHistoryHarness(t, "owner", "joiner")
	ctx := t.Context()

	if _, err := h.clients["owner"].CreateRoom(ctx, adapters.CreateRoomInput{Name: "lobby", Private: false}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	for i := 1; i <= 30; i++ {
		h.postRoomMsg(t, "owner", "lobby", fmt.Sprintf("Lobby update %d.", i))
	}

	joinerHC := any(h.clients["joiner"]).(adapters.RoomHistoryCapable)
	// Request 50 -> clamped to default public room replay ceiling of 25 (messages 6..30).
	res, err := joinerHC.JoinWithOptions(ctx, "lobby", adapters.JoinRoomOptions{ReplayLast: 50})
	if err != nil {
		t.Fatalf("JoinWithOptions: %v", err)
	}
	if len(res.Replayed) != adapters.DefaultPublicReplayOnJoin {
		t.Fatalf("replayed = %d; want %d", len(res.Replayed), adapters.DefaultPublicReplayOnJoin)
	}
	if res.Replayed[0].Envelope.Body != "Lobby update 6." || res.Replayed[24].Envelope.Body != "Lobby update 30." {
		t.Fatalf("replayed range = [%q .. %q]; want 6..30", res.Replayed[0].Envelope.Body, res.Replayed[24].Envelope.Body)
	}
}
