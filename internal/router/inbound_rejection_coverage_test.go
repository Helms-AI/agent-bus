package router

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type inboxHistoryFixture struct {
	adapters.Adapter
	history []adapters.InboundMessage
	failure error
}

func (f *inboxHistoryFixture) History(_ context.Context, filter adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	if f.failure != nil {
		return nil, f.failure
	}
	var result []adapters.InboundMessage
	for _, row := range f.history {
		if row.Cursor > filter.Since {
			result = append(result, row)
		}
	}
	return result, nil
}

func TestInboundRejectionsRespectAudienceAuthAndCachedDispositions(t *testing.T) {
	ctx := t.Context()
	clock := func() time.Time { return time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC) }
	newEnvelope := func(id, from, to string) *envelope.Envelope {
		t.Helper()
		e, err := envelope.CreateEnvelope(envelope.CreateInput{
			ID: id, From: from, To: to, Marker: "PROGRESS", Subject: "Fixture", Needs: "none",
			TS: clock().Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	tampered := newEnvelope("malformed", "sender", "reader")
	tampered.Needs = "invalid"
	wrongAudience := newEnvelope("audience", "sender", "other")
	outsider := newEnvelope("unauthorized", "outsider", "reader")
	room := "room"
	unsigned := newEnvelope("unsigned", "sender", room)
	unsigned.Room = &room
	unsigned.Refs = []string{(envelope.Attention{Mentions: []string{"reader"}}).Reference()}
	unverified := newEnvelope("verification", "sender", room)
	unverified.Room, unverified.Refs = &room, unsigned.Refs
	root := t.TempDir()
	signing, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: root, CWD: root, Principal: "sender", Session: "sender-session", Host: "codex",
		Directory: identity.NewFileDirectory(t.TempDir()),
	})
	if err != nil {
		t.Fatal(err)
	}
	unverified, err = signing.SignEnvelope(unverified)
	if err != nil {
		t.Fatal(err)
	}
	malformedAttention := newEnvelope("bad-attention", "sender", room)
	malformedAttention.Room, malformedAttention.Refs = &room, []string{"urn:agent-bus:attention:malformed"}
	good := newEnvelope("valid", "sender", "reader")
	goodAgain := newEnvelope("valid", "sender", "reader")

	backend := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "reader"})
	pull := &inboxHistoryFixture{
		Adapter: backend,
		history: []adapters.InboundMessage{
			{Cursor: "01", Envelope: tampered},
			{Cursor: "02", Envelope: wrongAudience},
			{Cursor: "03", Envelope: outsider},
			{Cursor: "04", Envelope: unsigned},
			{Cursor: "05", Envelope: malformedAttention},
			{Cursor: "06", Envelope: unverified},
			{Cursor: "07", Envelope: good},
			{Cursor: "08", Envelope: goodAgain},
		},
	}
	down := &inboxHistoryFixture{Adapter: backend, failure: buserr.New("offline", "fixture unavailable")}
	router := New(Options{
		Self: "reader", State: state.NewFileState(t.TempDir(), clock), Now: clock, Routes: []string{"down", "pull"},
		Adapters: map[string]adapters.Adapter{"pull": pull, "down": down},
		RawConfig: map[string]any{"registry": map[string]any{"agents": map[string]any{
			"sender": map[string]any{"may_send": "*"},
		}}},
	})
	read, err := router.Receive(ctx, ReceiveFilter{IncludeHandled: true, DryRun: true})
	if err != nil || len(read.Messages) != 1 || read.Messages[0].Envelope.ID != "valid" ||
		len(read.Errors) != 1 || read.Errors[0].Code != "offline" {
		t.Fatalf("receive failed to isolate unavailable route or duplicate: %+v, %v", read, err)
	}
	var reasons []string
	for _, rejection := range read.Rejected {
		reasons = append(reasons, rejection.Reason)
	}
	if !slices.Equal(reasons, []string{"invalid_envelope", "not_for_me", "not_allowed", "bad_signature", "bad_metadata", "verification_unavailable"}) {
		t.Fatalf("unexpected receive admission: %v", reasons)
	}
	if how, err := router.State.HandledHow(ctx, router.Self, tampered.ID); err != nil || how != "" {
		t.Fatalf("peek changed rejection disposition: %s, %v", how, err)
	}
	if _, err := router.Receive(ctx, ReceiveFilter{}); err != nil {
		t.Fatal(err)
	}
	if how, err := router.State.HandledHow(ctx, router.Self, tampered.ID); err != nil || how != "rejected:invalid_envelope" {
		t.Fatalf("permanent rejection was not cached: %s, %v", how, err)
	}
	if how, err := router.State.HandledHow(ctx, router.Self, unverified.ID); err != nil || how != "" {
		t.Fatalf("temporary verification failure was cached: %s, %v", how, err)
	}
	if floor, err := router.State.Floor(ctx, router.Self, "pull"); err != nil || floor != "05" {
		t.Fatalf("floor skipped a temporary rejection: %q, %v", floor, err)
	}
	snapshot, err := router.Receive(ctx, ReceiveFilter{IncludeHandled: true, DryRun: true})
	if err != nil || len(snapshot.Rejected) == 0 || snapshot.Rejected[0].Reason != "invalid_envelope" {
		t.Fatalf("cached rejections were not visible to handled read: %+v, %v", snapshot, err)
	}
}
