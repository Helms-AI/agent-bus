package router

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestBindAttentionResolvesExactEligibleMailboxes(t *testing.T) {
	d := mentionDirectory{
		byName:     map[string][]string{},
		humans:     map[string][]string{"casey": {"casey-mailbox"}},
		supervisor: "casey",
	}
	indexAddress(d.byName, "Beta", "beta-mailbox")
	indexAddress(d.byName, "beta", "beta-mailbox")
	indexAddress(d.byName, "", "ignored")
	indexAddress(d.byName, "ambiguous", "second")
	indexAddress(d.byName, "ambiguous", "first")
	attention, err := d.bind([]string{"@Beta", "@operator"}, []string{"beta"})
	if err != nil || !slices.Equal(attention.Mentions, []string{"beta-mailbox", "casey-mailbox"}) ||
		!slices.Equal(attention.Responders, []string{"beta-mailbox"}) || len(d.byName[""]) != 0 {
		t.Fatalf("attention = %+v, %v", attention, err)
	}
	for _, test := range []struct{ name, code string }{
		{"@everyone", "usage"}, {"@bad target", "usage"}, {"unknown", "unknown_recipient"}, {"ambiguous", "ambiguous_address"},
	} {
		if _, err := d.bind([]string{test.name}, nil); !buserr.HasCode(err, test.code) {
			t.Errorf("binding %q gave %v, want %s", test.name, err, test.code)
		}
	}
	many := make([]string, envelope.MaxAttention+1)
	for i := range many {
		many[i] = fmt.Sprintf("person-%d", i)
		indexAddress(d.byName, many[i], many[i])
	}
	if _, err := d.bind(many, nil); !buserr.HasCode(err, "usage") {
		t.Fatalf("binding beyond maximum = %v", err)
	}
}

func TestPrepareAttentionKeepsRetriedResponderAndRejectsInvalidIntent(t *testing.T) {
	router := &Router{}
	ctx := t.Context()
	room := "room"
	post := envelope.Envelope{Room: &room, To: room, From: "sender", Needs: "none", Marker: "QUESTION"}
	original := post
	original.Needs = "answer"
	signed := envelope.Attention{Mentions: []string{"original-mailbox"}, Responders: []string{"original-mailbox"}}
	original.Refs = []string{signed.Reference()}
	for _, test := range []struct {
		name, code string
		req        SendRequest
		edit       func(*envelope.Envelope)
	}{
		{"reserved", "bad_metadata", SendRequest{Refs: original.Refs}, nil},
		{"direct", "usage", SendRequest{Mentions: []string{"m"}}, func(e *envelope.Envelope) { e.Room = nil }},
		{"system", "usage", SendRequest{System: true, Mentions: []string{"m"}}, nil},
		{"enroll", "usage", SendRequest{Enroll: true, Mentions: []string{"m"}}, nil},
		{"ack", "usage", SendRequest{Mentions: []string{"m"}}, func(e *envelope.Envelope) { e.Marker = "ACK" }},
		{"timeout", "usage", SendRequest{Mentions: []string{"m"}}, func(e *envelope.Envelope) { e.Marker = "TIMEOUT" }},
		{"limit", "usage", SendRequest{Responders: make([]string, envelope.MaxAttention+1)}, nil},
		{"inconsistent needs", "usage", SendRequest{Responders: []string{"m"}, Needs: "ack"}, nil},
		{"missing responders", "usage", SendRequest{Body: "@m hello"}, func(e *envelope.Envelope) { e.Needs = "answer" }},
		{"missing identity", "identity", SendRequest{Body: "@member hello"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := post
			if test.edit != nil {
				test.edit(&candidate)
			}
			if err := router.prepareAttention(ctx, test.req, &candidate, nil, nil); !buserr.HasCode(err, test.code) {
				t.Fatalf("prepare attention = %v, want %s", err, test.code)
			}
		})
	}
	if err := router.prepareAttention(ctx, SendRequest{Body: "Ordinary update"}, &post, nil, nil); err != nil || len(post.Refs) != 0 {
		t.Fatalf("ordinary room post unexpectedly required identity: %+v, %v", post, err)
	}
	if err := router.prepareAttention(ctx, SendRequest{Responders: []string{"current-alias"}}, &post, nil, &original); err != nil {
		t.Fatal(err)
	}
	if post.Needs != "answer" || !slices.Equal(envelope.AttentionFor(&post).Responders, signed.Responders) {
		t.Fatalf("retried submission changed responder: %+v", post)
	}
}
