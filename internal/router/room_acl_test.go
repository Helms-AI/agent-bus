package router

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func newLocalRoomRouter(t *testing.T, root, agent string, dir *identity.FileDirectory) *Router {
	t.Helper()
	st := state.NewFileState(filepath.Join(root, "state"))
	sess, err := identity.EnsureIdentity(context.Background(), identity.EnsureOptions{
		Root:      filepath.Join(root, "sess", agent),
		Principal: agent,
		Host:      "test-host",
		Session:   "sess-" + agent,
		Directory: dir,
	})
	if err != nil {
		t.Fatalf("ensure session %s: %v", agent, err)
	}
	ad, err := adapters.NewLocalAdapter(adapters.LocalOptions{
		Name:  "local",
		Root:  filepath.Join(root, "local"),
		Agent: sess.Address,
	})
	if err != nil {
		t.Fatalf("new local adapter %s: %v", agent, err)
	}
	cfg := config.BuiltinDefaults()
	cfg["agent"] = agent
	cfg["routes"] = []any{"local"}
	return New(Options{
		Self:      sess.Address,
		State:     st,
		Adapters:  map[string]adapters.Adapter{"local": ad},
		Routes:    []string{"local"},
		Identity:  sess,
		RawConfig: cfg,
	})
}

func TestRoomManagerPrivateRoomACLsAndCacheIsolation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := identity.NewFileDirectory(filepath.Join(root, "identities"))

	alpha := newLocalRoomRouter(t, root, "agent-alpha", dir)
	beta := newLocalRoomRouter(t, root, "agent-beta", dir)
	outsider := newLocalRoomRouter(t, root, "agent-outsider", dir)

	// Register an active operator viewing the private room.
	if _, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root:           filepath.Join(root, "sess", "op"),
		ActorKind:      identity.ActorKindOperator,
		Host:           "test-host",
		Session:        "sess-op-viewer",
		Directory:      dir,
		Presence:       identity.PresenceViewing,
		ViewingRoom:    "secret-warroom",
		HasViewingRoom: true,
		Operator:       &identity.OperatorInfo{Handle: "ops-watch", Name: "Ops Watch", Email: "ops@example.com"},
	}); err != nil {
		t.Fatalf("ensure operator session: %v", err)
	}

	priv := true
	// Alpha creates a private room (writes to shared FileState root AND LocalAdapter).
	if _, err := alpha.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "secret-warroom",
		Purpose: "Classified incident triage",
		Private: true,
		Refs:    []string{"doc:incident/1"},
	}, &priv); err != nil {
		t.Fatalf("alpha create private room: %v", err)
	}

	// 1. Outsider sharing the exact same FileState root must NOT see the private room via Viewers, ShowRoom, ListRooms, Create, or Leave!
	if _, err := outsider.Rooms.Viewers(ctx, "secret-warroom"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected no_room for outsider Viewers on private room, got %v", err)
	}
	if _, err := outsider.Rooms.ShowRoom(ctx, "secret-warroom"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected no_room for outsider ShowRoom on private room, got %v", err)
	}
	outsiderList, err := outsider.Rooms.ListRooms(ctx, ListRoomsOptions{})
	if err != nil {
		t.Fatalf("outsider ListRooms error: %v", err)
	}
	if len(outsiderList) != 0 {
		t.Fatalf("outsider ListRooms leaked private room from shared FileState: %+v", outsiderList)
	}
	if _, err := outsider.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "secret-warroom", Private: true}, &priv); !buserr.HasCode(err, "room_conflict") {
		t.Fatalf("expected room_conflict for outsider Create on existing private room, got %v", err)
	}
	if _, err := outsider.Rooms.Leave(ctx, "secret-warroom"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected no_room for outsider Leave on private room (no existence oracle/metadata leak), got %v", err)
	}

	// 2. Member (alpha) CAN see Viewers, ShowRoom, ListRooms, and idempotent Create.
	viewers, err := alpha.Rooms.Viewers(ctx, "secret-warroom")
	if err != nil || len(viewers) != 1 || viewers[0].Handle != "ops-watch" {
		t.Fatalf("expected alpha to see 1 operator viewer, got len=%d err=%v viewers=%+v", len(viewers), err, viewers)
	}
	if res, err := alpha.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "secret-warroom", Private: true}, &priv); err != nil || res.Created {
		t.Fatalf("expected idempotent Create for member alpha (Created=false), got res=%+v err=%v", res, err)
	}

	// 3. Invite + Join beta, update room as alpha, verify beta ShowRoom reflects FRESH purpose (never stale cache!), then beta Leaves and loses access!
	if _, err := alpha.Rooms.Invite(ctx, "secret-warroom", []string{"agent-beta"}); err != nil {
		t.Fatalf("invite beta: %v", err)
	}
	if _, err := beta.Rooms.Join(ctx, "secret-warroom"); err != nil {
		t.Fatalf("beta join: %v", err)
	}
	newPurpose := "Updated purpose after rotation"
	if _, err := alpha.Rooms.Update(ctx, adapters.UpdateRoomInput{Name: "secret-warroom", Purpose: &newPurpose}); err != nil {
		t.Fatalf("alpha update room: %v", err)
	}
	betaShown, err := beta.Rooms.ShowRoom(ctx, "secret-warroom")
	if err != nil {
		t.Fatalf("beta ShowRoom: %v", err)
	}
	if betaShown["purpose"] != newPurpose || betaShown["private"] != true || betaShown["owner"] != alpha.Self {
		t.Fatalf("expected fresh full metadata in beta ShowRoom, got %+v", betaShown)
	}

	// Beta leaves private room -> immediately loses ShowRoom, ListRooms, Viewers, and repeated Leave!
	if _, err := beta.Rooms.Leave(ctx, "secret-warroom"); err != nil {
		t.Fatalf("beta leave: %v", err)
	}
	if _, err := beta.Rooms.ShowRoom(ctx, "secret-warroom"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected ex-member beta ShowRoom to fail with no_room, got %v", err)
	}
	if _, err := beta.Rooms.Viewers(ctx, "secret-warroom"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected ex-member beta Viewers to fail with no_room, got %v", err)
	}
	betaList, err := beta.Rooms.ListRooms(ctx, ListRoomsOptions{})
	if err != nil || len(betaList) != 0 {
		t.Fatalf("expected ex-member beta ListRooms empty, got %+v err=%v", betaList, err)
	}
	if _, err := beta.Rooms.Leave(ctx, "secret-warroom"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected ex-member beta second Leave to fail with no_room, got %v", err)
	}
}

func TestRoomManagerFakeAdapterPrivateACLsAndZeroAdapterArchiveRefusal(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	stA := state.NewFileState(filepath.Join(t.TempDir(), "state-a"))
	stB := state.NewFileState(filepath.Join(t.TempDir(), "state-b"))
	cfg := config.BuiltinDefaults()
	cfg["routes"] = []any{"fake"}

	rA := New(Options{
		Self:      "agent-a",
		State:     stA,
		Adapters:  map[string]adapters.Adapter{"fake": adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fake", Hub: hub, Agent: "agent-a"})},
		Routes:    []string{"fake"},
		RawConfig: cfg,
	})
	rB := New(Options{
		Self:      "agent-b",
		State:     stB,
		Adapters:  map[string]adapters.Adapter{"fake": adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fake", Hub: hub, Agent: "agent-b"})},
		Routes:    []string{"fake"},
		RawConfig: cfg,
	})

	priv := true
	if _, err := rA.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "priv-fake", Purpose: "Secret", Private: true}, &priv); err != nil {
		t.Fatalf("rA create: %v", err)
	}
	if _, err := rB.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "priv-fake", Private: true}, &priv); !buserr.HasCode(err, "room_conflict") {
		t.Fatalf("expected FakeAdapter CreateRoom room_conflict for non-member, got %v", err)
	}
	if _, err := rB.Rooms.Leave(ctx, "priv-fake"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected FakeAdapter Leave no_room for non-member, got %v", err)
	}

	// Zero room adapters -> Archive and Update must fail with rooms_unsupported instead of fabricating state!
	rEmpty := New(Options{
		Self:      "agent-empty",
		State:     state.NewFileState(filepath.Join(t.TempDir(), "state-empty")),
		Adapters:  map[string]adapters.Adapter{},
		RawConfig: config.BuiltinDefaults(),
	})
	if _, err := rEmpty.Rooms.Archive(ctx, "ghost-room"); !buserr.HasCode(err, "rooms_unsupported") {
		t.Fatalf("expected rooms_unsupported when archiving with 0 room adapters, got %v", err)
	}
	p := "nope"
	if _, err := rEmpty.Rooms.Update(ctx, adapters.UpdateRoomInput{Name: "ghost-room", Purpose: &p}); !buserr.HasCode(err, "rooms_unsupported") {
		t.Fatalf("expected rooms_unsupported when updating with 0 room adapters, got %v", err)
	}
}
