package router

import (
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestRoomListingMergesAdaptersAndUsesActivityForIdleFilter(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Add(3 * time.Hour)
	clock := func() time.Time { return now }
	left := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "left", Agent: "owner"})
	right := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "right", Agent: "owner"})
	store := state.NewFileState(t.TempDir(), clock)
	router := New(Options{
		State: store, Self: "owner", Now: clock, Routes: []string{"left", "right"},
		Adapters: map[string]adapters.Adapter{"left": left, "right": right},
		RawConfig: map[string]any{"rooms": map[string]any{
			"adapters": []string{"left", "right"}, "private_by_default": false, "max_idle_hours": 2, "max_open": int64(4),
		}},
	})
	subject := "  Old / Topic  "
	old, err := router.Rooms.Create(ctx, adapters.CreateRoomInput{Subject: &subject}, nil)
	if err != nil || old.Room.Name != "old-topic" || old.Room.Private {
		t.Fatalf("room name and visibility defaults: %+v, %v", old, err)
	}
	if err := store.TouchRoom(ctx, old.Room.Name, now.Add(-3*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	fresh, err := router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "fresh"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TouchRoom(ctx, fresh.Room.Name, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	rooms, err := router.Rooms.ListRooms(ctx, ListRoomsOptions{Idle: true, State: "open"})
	if err != nil || len(rooms) != 1 || rooms[0]["name"] != old.Room.Name || rooms[0]["idle"] != true {
		t.Fatalf("idle projection = %+v, %v", rooms, err)
	}
	rooms, err = router.Rooms.ListRooms(ctx, ListRoomsOptions{})
	if err != nil || len(rooms) != 2 || rooms[0]["name"] != fresh.Room.Name || rooms[0]["idle"] != false {
		t.Fatalf("merged room ordering = %+v, %v", rooms, err)
	}
	archivedAt := now.Format(time.RFC3339Nano)
	if _, err := router.Rooms.Archive(ctx, old.Room.Name); err != nil {
		t.Fatal(err)
	}
	archived, err := router.Rooms.ListRooms(ctx, ListRoomsOptions{State: "archived"})
	if err != nil || len(archived) != 1 || archived[0]["archived_by"] != "owner" || archived[0]["archived_at"] == "" {
		t.Fatalf("archived projection = %+v, %v", archived, err)
	}

	// With no room-capable adapter, the offline cache supplies visible rooms.
	offline := New(Options{State: store, Self: "owner", Now: clock})
	if err := store.PutRoom(ctx, map[string]any{
		"name": "cached", "state": "archived", "archived_at": archivedAt,
	}); err != nil {
		t.Fatal(err)
	}
	cached, err := offline.Rooms.ShowRoom(ctx, "cached")
	if err != nil || cached["archived_at"] != archivedAt || cached["viewers"] == nil {
		t.Fatalf("offline room projection = %+v, %v", cached, err)
	}
	if _, err := offline.Rooms.ShowRoom(ctx, "missing"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("missing cached room = %v", err)
	}
	list, err := offline.Rooms.ListRooms(ctx, ListRoomsOptions{State: "archived"})
	if err != nil || len(list) != 2 {
		t.Fatalf("offline archived room list = %+v, %v", list, err)
	}
}

func TestRoomSlugBoundsAndAdminRoleMatching(t *testing.T) {
	if got := slugRoom(strings.Repeat("a", 63) + " / trailing"); got != strings.Repeat("a", 63) {
		t.Fatalf("room slug retained trailing delimiter: %s", got)
	}
	if got := slugRoom("☃ // "); got != "room" {
		t.Fatalf("room slug did not use default for empty result: %s", got)
	}
	router := New(Options{Self: "owner"})
	rules := RoomConfig{Admins: []string{"owner"}}
	if !router.Rooms.isRoomAdmin("owner", rules) || router.Rooms.isRoomAdmin("", rules) || router.Rooms.isRoomAdmin("guest", rules) {
		t.Fatal("room admin matching changed")
	}
}
