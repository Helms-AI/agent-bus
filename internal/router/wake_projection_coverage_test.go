package router

import (
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

func TestWakeProjectionKeepsVerifiedAttentionAndOmitsPrivatePayload(t *testing.T) {
	room := "fixture"
	targets := envelope.Attention{Mentions: []string{"reader"}, Responders: []string{"reader"}}
	wire := &envelope.Envelope{
		ID: "fixture-id", Room: &room, To: room, From: "sender", Needs: "answer",
		Body: "Private content", Refs: []string{targets.Reference()},
	}
	rows := WaitMetadata([]InboxItem{
		{},
		{Envelope: wire, Kind: "person", Held: true, SignatureVerified: true, ReplyRequested: true, Mentioned: true},
		{Envelope: wire, Held: false, SignatureVerified: false, ReplyRequested: true, Mentioned: true},
		{Envelope: &envelope.Envelope{ID: "direct", To: "reader"}},
	})
	if len(rows) != 3 {
		t.Fatalf("projection did not skip empty item: %+v", rows)
	}
	verified, unverified, direct := rows[0], rows[1], rows[2]
	mentions, ok := verified["mentions"].([]string)
	responders, okResponders := verified["responders"].([]string)
	if verified["room"] != room || verified["kind"] != "person" || verified["held"] != true ||
		verified["reply_requested"] != true || verified["mentioned"] != true ||
		!ok || !okResponders || !slices.Equal(mentions, targets.Mentions) || !slices.Equal(responders, targets.Responders) {
		t.Fatalf("verified wake projection lost routing context: %+v", verified)
	}
	for _, attr := range []string{"held", "reply_requested", "mentions", "mentioned", "responders", "body", "session_auth"} {
		if _, exists := unverified[attr]; exists {
			t.Errorf("unverified projection exposed %q: %+v", attr, unverified)
		}
	}
	if refs, ok := direct["refs"].([]string); !ok || refs == nil || len(refs) != 0 || direct["kind"] != "agent" || direct["room"] != nil {
		t.Fatalf("direct projection default metadata is invalid: %+v", direct)
	}
	if _, exists := verified["body"]; exists {
		t.Fatalf("wake projection includes whole message body: %+v", verified)
	}
}
