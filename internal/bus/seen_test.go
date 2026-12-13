package bus

import (
	"github.com/ryanhelms/agent-bus/internal/router"
	"testing"
)

func TestReadIsAReactionNotAnAnswer(t *testing.T) {
	f := newAttentionRoom(t)
	reader := f.join(memberOptions{principal: "peer"})
	ctx := t.Context()
	sent, err := f.owner.SendTyped(ctx, SendOptions{To: attentionRoom, Room: attentionRoom, Marker: "QUESTION", Subject: "Check", Body: "Please check", Responders: []string{"peer"}})
	if err != nil {
		t.Fatal(err)
	}
	inbox, _, err := reader.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil || len(inbox.Messages) != 1 {
		t.Fatalf("inbox %v %v", inbox, err)
	}
	item := inbox.Messages[0]
	store, closeStore, err := OpenReactionStore(ctx, reader.Config, reader.Env, reader.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	direct := *item.Envelope
	direct.To = reader.Endpoint
	private := item
	private.Envelope = &direct
	held := item
	held.Held = true
	unverified := item
	unverified.SignatureVerified = false
	reader.RecordReads(ctx, []router.InboxItem{private, held, unverified})
	if s, err := store.Get(ctx, sent.Envelope.ID); err != nil || s != nil && s.Total != 0 {
		t.Fatalf("passive or private read leaked %v %v", s, err)
	}
	reader.RecordReads(ctx, inbox.Messages)
	reader.RecordReads(ctx, inbox.Messages)
	s, err := store.Get(ctx, sent.Envelope.ID)
	if err != nil || s == nil || s.Total != 1 || s.Groups[0].Emoji != "eyes" || s.Groups[0].Actors[0].Address != reader.Identity.Address {
		t.Fatalf("receipt %v %v %+v", s, err, item)
	}
	after, _, err := reader.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil || len(after.Messages) != 1 || !after.Messages[0].ReplyRequested || after.Messages[0].Handled {
		t.Fatal("a read must leave the request pending")
	}
}
