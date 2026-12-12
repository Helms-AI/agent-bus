package router

import (
	"testing"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/crypto"
	"github.com/ryanhelms/agent-bus/internal/envelope"
)

func TestLegacyRoomSubmissionReplayKeepsReplyTarget(t *testing.T) {
	room, id := "chat", "original"
	e := &envelope.Envelope{To: room, Room: &room, ReplyTo: &id, Thread: "thread", Needs: "none"}
	intent := newIntent(SendRequest{Body: "Private reply."}, e)
	legacy := intent
	legacy.ReplyTo, legacy.Room = nil, nil
	input, err := canonical.Bytes(legacy, false)
	if err != nil {
		t.Fatal(err)
	}
	signature := crypto.SHA256Hex(input)
	retry := intent.forRecord(e, signature)
	if retry.ReplyTo != nil || retry.Room != nil {
		t.Fatal("lost compatibility with older outbox")
	}
	other := "unrelated"
	intent.ReplyTo = &other
	if intent.forRecord(e, signature).ReplyTo == nil {
		t.Fatal("changed reply matched a legacy digest")
	}
}

func TestDirectRoomContextIsNeverReinterpretedAsLocalRole(t *testing.T) {
	room := "chat"
	router := Router{Self: "reader", RawConfig: map[string]any{"registry": map[string]any{"roles": map[string]any{"peer": "reader"}}}}
	if router.addressedToMe(&envelope.Envelope{Room: &room, To: "peer"}) {
		t.Fatal("matched a private address through a local role")
	}
	if !router.addressedToMe(&envelope.Envelope{To: "peer"}) {
		t.Fatal("lost ordinary role addressing")
	}
}
