package envelope

import (
	"slices"
	"strings"
	"testing"
)

func TestAttentionSignedFramingAndValidation(t *testing.T) {
	room := "messaging"
	a := Attention{Mentions: []string{"human-3", "reader-1"}, Responders: []string{"reader-1"}}
	ref := a.Reference()
	e, err := CreateEnvelope(CreateInput{
		Room: &room, To: room, From: "writer", Marker: "QUESTION", Needs: "answer", Subject: "Verify checkpoints",
		Body: "Check the records.", Refs: []string{"doc:check", ref},
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseText(ToText(e))
	if err != nil || !slices.Equal(parsed.Refs, e.Refs) || !slices.Equal(AttentionFor(parsed).Responders, a.Responders) {
		t.Fatalf("text round trip: %v %+v", err, parsed)
	}
	for _, refs := range [][]string{
		{ref, ref}, {ref + "&extra=1"}, {strings.Replace(ref, "v1", "v2", 1)},
		{attentionV1 + "mention=reader-1&mention=reader-1"},
		{attentionV1 + "mention=reader-1&mention=human-3"},
		{attentionV1 + "mention=reader-1&responder=human-3"},
		{attentionV1 + "mention=reader-1"},
		{attentionV1 + "mention=writer&responder=writer"},
		{attentionV1 + "mention=reader%2d1&responder=reader-1"},
		{attentionV1 + "mention=*"},
	} {
		bad := *e
		bad.Refs = refs
		if _, err := ParseAttention(&bad); err == nil {
			t.Errorf("accepted %s", refs)
		}
	}
	e.To = "reader-1"
	if _, err := ParseAttention(e); err == nil {
		t.Error("accepted attention on direct post")
	}
}
