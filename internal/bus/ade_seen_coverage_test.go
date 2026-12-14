package bus

import (
	"context"
	"errors"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type adeUnavailablePauseStore struct{ state.Store }

func (adeUnavailablePauseStore) IsPaused(context.Context, string) (bool, error) {
	return false, errors.New("fixture pause state unavailable")
}

func TestADESeenReceiptEligibilityAndRecovery(t *testing.T) {
	f := newAttentionRoom(t)
	reader := f.join(memberOptions{principal: "peer"})
	ctx := t.Context()
	sent, err := f.owner.SendTyped(ctx, SendOptions{To: attentionRoom, Room: attentionRoom, Marker: "QUESTION", Subject: "Review", Body: "Ready?", Responders: []string{"peer"}})
	if err != nil {
		t.Fatal(err)
	}
	inbox, _, err := reader.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil || len(inbox.Messages) != 1 {
		t.Fatalf("expected one visible message: %v %v", inbox, err)
	}
	item := inbox.Messages[0]
	if item.Envelope == nil || item.Envelope.ID != sent.Envelope.ID || !item.SignatureVerified {
		t.Fatal("expected a verified message")
	}
	store, closeStore, err := OpenReactionStore(ctx, reader.Config, reader.Env, reader.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	expectNoRead := func(t *testing.T) {
		t.Helper()
		if receipt, err := store.Get(ctx, sent.Envelope.ID); err != nil || receipt != nil && receipt.Total != 0 {
			t.Fatalf("unexpected receipt %+v, err %v", receipt, err)
		}
	}

	for _, tc := range []struct {
		name   string
		change func(*Context)
	}{
		{"no identity", func(c *Context) { c.Identity = nil }},
		{"view only", func(c *Context) {
			c.Identity = &identity.Session{Address: reader.Identity.Address, Presence: identity.PresenceViewing}
		}},
		{"no config", func(c *Context) { c.Config = nil }},
		{"no router", func(c *Context) { c.Router = nil }},
		{"opted out", func(c *Context) { c.Env = map[string]string{"AGENT_BUS_AUTO_SEEN": "0"} }},
		{"pause check failed", func(c *Context) { c.State = adeUnavailablePauseStore{c.State} }},
		{"no actor", func(c *Context) { c.Identity = &identity.Session{}; c.Router = &router.Router{}; c.Agent = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := *reader
			tc.change(&candidate)
			candidate.RecordReads(ctx, inbox.Messages)
			expectNoRead(t)
		})
	}
	if err := reader.State.SetPaused(ctx, "ALL", true); err != nil {
		t.Fatal(err)
	}
	reader.RecordReads(ctx, inbox.Messages)
	expectNoRead(t)
	if err := reader.State.SetPaused(ctx, "ALL", false); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	stateless := *reader
	stateless.State = nil
	stateless.RecordReads(canceled, inbox.Messages)
	expectNoRead(t)

	handled := item
	handled.Handled = true
	self := item
	own := *item.Envelope
	own.From = reader.Identity.Address
	self.Envelope = &own
	emptyRoom := item
	noRoom := *item.Envelope
	empty := ""
	noRoom.Room = &empty
	emptyRoom.Envelope = &noRoom
	reader.RecordReads(ctx, []router.InboxItem{{}, handled, self, emptyRoom})
	expectNoRead(t)

	// An unavailable room must not prevent a later valid read in the same batch.
	missing := "unavailable-room"
	stale := item
	staleEnvelope := *item.Envelope
	staleEnvelope.Room = &missing
	staleEnvelope.To = missing
	staleEnvelope.ID = "unavailable-message"
	stale.Envelope = &staleEnvelope
	addressed := item
	qualified := *item.Envelope
	qualified.To = "room:" + attentionRoom
	addressed.Envelope = &qualified
	reader.RecordReads(ctx, []router.InboxItem{stale, addressed})
	if receipt, err := store.Get(ctx, staleEnvelope.ID); err != nil || receipt != nil && receipt.Total != 0 {
		t.Fatalf("inaccessible receipt %+v err %v", receipt, err)
	}
	if receipt, err := store.Get(ctx, sent.Envelope.ID); err != nil || receipt == nil || receipt.Total != 1 || len(receipt.Groups) != 1 || receipt.Groups[0].Emoji != "eyes" {
		t.Fatalf("expected next valid receipt, got %+v err %v", receipt, err)
	}
}
