package router

import (
	"encoding/json"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestRoomCreationPolicyGatesAllRoutesAndLeavesVisibleRetriesIdempotent(t *testing.T) {
	ctx := t.Context()
	full := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "owner", Name: "full"})
	publicOnly := adapters.NewFakeAdapter(adapters.FakeOptions{
		Agent: "owner", Name: "public-only", Capabilities: &adapters.Capabilities{Rooms: true},
	})
	config := map[string]any{
		"create_by": []string{"room-creator"}, "name_prefix": "Team-", "max_open": json.Number("1"),
		"adapters": []string{"full", "public-only"},
	}
	store := state.NewFileState(t.TempDir(), nil)
	router := New(Options{
		Self: "owner", State: store, Adapters: map[string]adapters.Adapter{"full": full, "public-only": publicOnly},
		RawConfig: map[string]any{
			"rooms": config, "registry": map[string]any{"roles": map[string]any{"room-creator": "owner"}},
		},
	})
	subject := "Weekly sync"
	request := adapters.CreateRoomInput{Subject: &subject}
	if _, err := router.Rooms.Create(ctx, request, nil); !buserr.HasCode(err, "rooms_unsupported") {
		t.Fatalf("private room should require every route to support privacy: %v", err)
	}
	if room, err := full.VisibleRoom(ctx, "team-weekly-sync"); err != nil || room != nil {
		t.Fatalf("failed route preflight created a partial room: %+v, %v", room, err)
	}
	private := false
	first, err := router.Rooms.Create(ctx, request, &private)
	if err != nil || !first.Created || first.Room.Private || first.Room.Name != "team-weekly-sync" {
		t.Fatalf("public override with role authorization = %+v, %v", first, err)
	}
	if _, err := router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "team-other"}, &private); !buserr.HasCode(err, "too_many_rooms") {
		t.Fatalf("create exceeded configured quota: %v", err)
	}
	again, err := router.Rooms.Create(ctx, request, &private)
	if err != nil || again.Created || again.Room.Name != first.Room.Name {
		t.Fatalf("visible room retry consumed quota: %+v, %v", again, err)
	}
	config["name_pattern"] = "["
	if _, err := router.Rooms.Create(ctx, request, &private); !buserr.HasCode(err, "bad_room_name") {
		t.Fatalf("invalid naming policy did not fail closed: %v", err)
	}
	config["create_by"] = "different-role"
	if _, err := router.Rooms.Create(ctx, request, &private); !buserr.HasCode(err, "forbidden") {
		t.Fatalf("unauthorized actor was allowed room creation: %v", err)
	}
}
