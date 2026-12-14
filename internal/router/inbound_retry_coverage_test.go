package router

import (
	"context"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type unstableMembershipInbox struct {
	*adapters.FakeAdapter
	unavailable bool
	reads       int
}

func (a *unstableMembershipInbox) Members(ctx context.Context, room string) ([]adapters.RoomMember, error) {
	a.reads++
	if a.unavailable {
		return nil, buserr.New("network", "fixture membership lookup disconnected")
	}
	return a.FakeAdapter.Members(ctx, room)
}

type unstableDispositionStore struct {
	state.Store
	key string
}

func (s unstableDispositionStore) HandledHow(ctx context.Context, agent, id string) (string, error) {
	if id == s.key {
		return "", buserr.New("network", "fixture disposition lookup disconnected")
	}
	return s.Store.HandledHow(ctx, agent, id)
}

func TestRouterRetriesMembershipAndDispositionFailuresWithoutAdvancingFloor(t *testing.T) {
	ctx := t.Context()
	hub := adapters.NewFakeHub()
	sender := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "sender", Hub: hub})
	recipient := &unstableMembershipInbox{
		FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "reader", Hub: hub}),
	}
	room := "fixture-room"
	if _, err := sender.CreateRoom(ctx, adapters.CreateRoomInput{Name: room, Private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Invite(ctx, room, []string{"reader"}); err != nil {
		t.Fatal(err)
	}
	if _, err := recipient.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first-room-update", "second-room-update"} {
		e, err := envelope.CreateEnvelope(envelope.CreateInput{
			ID: id, From: "sender", To: room, Room: &room, Marker: "PROGRESS", Subject: "Fixture update",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sender.Send(ctx, e, adapters.SendOptions{Recipients: []string{"reader"}}); err != nil {
			t.Fatal(err)
		}
	}
	backing := state.NewFileState(t.TempDir(), nil)
	router := New(Options{
		Self: "reader", Routes: []string{"fake"}, Adapters: map[string]adapters.Adapter{"fake": recipient}, State: backing,
	})
	recipient.unavailable = true
	blocked, err := router.Receive(ctx, ReceiveFilter{})
	if err != nil || len(blocked.Messages) != 0 || len(blocked.Errors) != 2 ||
		blocked.Errors[0].Code != "network" || recipient.reads != 2 {
		t.Fatalf("temporary membership failures were treated as admission or cached: %+v, %v", blocked, err)
	}
	if floor, err := backing.Floor(ctx, "reader", "fake"); err != nil || floor != "" {
		t.Fatalf("membership failure advanced floor: %q, %v", floor, err)
	}
	recipient.unavailable = false
	router.State = unstableDispositionStore{Store: backing, key: "first-room-update"}
	partial, err := router.Receive(ctx, ReceiveFilter{})
	if err != nil || len(partial.Messages) != 1 || partial.Messages[0].Envelope.ID != "second-room-update" ||
		len(partial.Errors) != 1 || partial.Errors[0].Code != "network" {
		t.Fatalf("temporary disposition failure hid another message: %+v, %v", partial, err)
	}
	router.State = backing
	if err := router.MarkHandled(ctx, partial.Messages); err != nil {
		t.Fatal(err)
	}
	if floor, err := backing.Floor(ctx, "reader", "fake"); err != nil || floor != "" {
		t.Fatalf("out-of-order disposition advanced floor: %q, %v", floor, err)
	}
	before := recipient.reads
	recovered, err := router.Receive(ctx, ReceiveFilter{DryRun: true, IncludeHandled: true})
	if err != nil || len(recovered.Messages) != 2 || recovered.Messages[0].Envelope.ID != "first-room-update" ||
		recovered.Messages[0].Handled || !recovered.Messages[1].Handled || recipient.reads-before != 1 {
		t.Fatalf("recovery lost messages or duplicated successful membership checks: %+v, %v, reads %d",
			recovered, err, recipient.reads-before)
	}
}
