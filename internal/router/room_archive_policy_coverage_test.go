package router

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestRoomArchiveChecksAllRoutesBeforeMutationAndNotifiesOnce(t *testing.T) {
	ctx := t.Context()
	room := "fixture-room"
	hub := adapters.NewFakeHub()
	owner := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "primary", Agent: "owner", Hub: hub})
	member := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "primary", Agent: "member", Hub: hub})
	unsupported := adapters.NewFakeAdapter(adapters.FakeOptions{
		Name: "unsupported", Agent: "owner", Capabilities: &adapters.Capabilities{Rooms: true},
	})
	router := New(Options{Self: "owner", State: state.NewFileState(t.TempDir()),
		Routes: []string{"primary", "unsupported"}, Adapters: map[string]adapters.Adapter{"primary": owner, "unsupported": unsupported}})
	title := "fixture-room-thread"
	if _, err := owner.CreateRoom(ctx, adapters.CreateRoomInput{Name: room, Subject: &title, Private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Invite(ctx, room, []string{"member"}); err != nil {
		t.Fatal(err)
	}
	if _, err := member.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Rooms.Archive(ctx, room); !buserr.HasCode(err, "archive_unsupported") {
		t.Fatalf("archive preflight ignored adapter support: %v", err)
	}
	if visible, err := owner.VisibleRoom(ctx, room); err != nil || visible == nil || visible.State != "open" {
		t.Fatalf("earlier adapter mutated before preflight finished: %+v, %v", visible, err)
	}
	router.Routes = nil
	if _, err := router.Rooms.Archive(ctx, room); !buserr.HasCode(err, "rooms_unsupported") {
		t.Fatalf("archive unexpectedly worked without a room route: %v", err)
	}
	router.Routes = []string{"primary"}
	if _, err := router.Rooms.Archive(ctx, "absent"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("unknown room archive = %v", err)
	}
	for i := 0; i < 2; i++ {
		doc, err := router.Rooms.Archive(ctx, room)
		if err != nil || doc["state"] != "archived" || doc["archived_by"] != "owner" {
			t.Fatalf("archive attempt %d = %+v, %v", i+1, doc, err)
		}
	}
	rows, err := member.History(ctx, adapters.HistoryFilter{Address: "member", Box: "inbox"})
	if err != nil || len(rows) != 1 || rows[0].Envelope.Marker != "ROOM-ARCHIVED" || rows[0].Envelope.Thread != title {
		t.Fatalf("archive retry emitted duplicate or misthreaded notice: %+v, %v", rows, err)
	}
}
