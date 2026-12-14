package router

import (
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestExpectedRespondersPreferOriginalSnapshotAndExcludeInvitees(t *testing.T) {
	ctx := t.Context()
	hub := adapters.NewFakeHub()
	owner := adapters.NewFakeAdapter(adapters.FakeOptions{Hub: hub, Agent: "owner"})
	member := adapters.NewFakeAdapter(adapters.FakeOptions{Hub: hub, Agent: "member"})
	router := New(Options{
		Self: "owner", Routes: []string{"room-fixture"}, Adapters: map[string]adapters.Adapter{"room-fixture": owner},
	})
	room := "fixture-room"
	if _, err := owner.CreateRoom(ctx, adapters.CreateRoomInput{Name: room, Private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Invite(ctx, room, []string{"member", "invited"}); err != nil {
		t.Fatal(err)
	}
	if _, err := member.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	legacy := &envelope.Envelope{Room: &room, To: room, From: "owner", Needs: "answer"}
	expect := func(msg SentMessage, want ...string) {
		t.Helper()
		addresses, err := router.expected(ctx, msg)
		if err != nil || !slices.Equal(addresses, want) {
			t.Fatalf("expected responders %v, want %v, error %v", addresses, want, err)
		}
	}
	expect(SentMessage{Envelope: legacy}, "member")
	recorded := SentMessage{Envelope: legacy, Recipients: []string{"original-recipient"}}
	expect(recorded, "original-recipient")
	addresses, err := router.expected(ctx, recorded)
	if err != nil {
		t.Fatal(err)
	}
	addresses[0] = "changed"
	expect(recorded, "original-recipient")
	expect(SentMessage{Envelope: &envelope.Envelope{Room: &room, To: "member", From: "owner"}}, "member")

	mentioned := *legacy
	mentioned.Refs = []string{(envelope.Attention{Mentions: []string{"member"}, Responders: []string{"member"}}).Reference()}
	expect(SentMessage{Envelope: &mentioned, Recipients: recorded.Recipients}, "member")

	missing := "missing"
	if _, err := router.expected(ctx, SentMessage{Envelope: &envelope.Envelope{Room: &missing, To: missing}}); !buserr.HasCode(err, "no_room") {
		t.Fatalf("unavailable legacy membership returned %v", err)
	}
}
