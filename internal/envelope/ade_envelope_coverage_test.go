package envelope

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestADEEnvelopeCopiesAndSigningOrder(t *testing.T) {
	const sent = "2026-02-03T04:05:06Z"
	room, reply, v, ttl := "review", "parent", "abcdeff", 2.5
	input := CreateInput{
		ID: "message", Room: &room, Thread: "topic", From: "alice", To: "review", Marker: "ANSWER", Subject: "Update", Body: "Reviewed",
		Refs: []string{"plan.md"}, ReplyTo: &reply, Needs: "none", TS: sent, TTL: &ttl, Via: []string{"local"}, V: &v,
		Protocol:    &ProtocolRef{ID: "example", Sequence: 3, Revision: strings.Repeat("a", 64), Digest: strings.Repeat("b", 64)},
		SessionAuth: &SessionAuth{ID: strings.Repeat("c", 64), Sig: strings.Repeat("A", 86) + "=="},
	}
	if err := json.Unmarshal([]byte(`{"reviewed":true}`), &input.ProtocolFields); err != nil {
		t.Fatal(err)
	}
	original, err := CreateEnvelope(input)
	if err != nil {
		t.Fatal(err)
	}
	tuple, err := json.Marshal(original.SigningTuple())
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`["agent-bus-envelope-v1","message","review","topic","alice","review","ANSWER","Update","Reviewed",["plan.md"],"parent","none",%q,2.5,"abcdeff",{"digest":%q,"id":"example","revision":%q,"sequence":3},{"reviewed":true}]`, sent, input.Protocol.Digest, input.Protocol.Revision)
	if string(tuple) != want {
		t.Fatalf("unexpected canonical field order: %s", tuple)
	}
	room, reply, v, ttl = "other", "changed", "abcdefa", 50
	input.Refs[0] = "other.md"
	input.Via[0] = "relay"
	input.Protocol.Sequence = 7
	input.ProtocolFields["reviewed"] = false
	input.SessionAuth.Sig = ""
	copy, err := original.WithChanges(nil)
	if err != nil || !reflect.DeepEqual(copy, original) || copy == original {
		t.Fatal("copy did not retain valid data", err)
	}
	changed, err := original.WithChanges(func(next *Envelope) {
		*next.Room = "archive"
		*next.ReplyTo = "reply"
		*next.TTL = 8
		*next.V = "abcaabc"
		next.Refs[0] = "changed.md"
		next.Via[0] = "relay"
		next.Protocol.Sequence = 42
		next.ProtocolFields["reviewed"] = false
		next.SessionAuth.ID = strings.Repeat("d", 64)
	})
	if err != nil || changed.Protocol.Sequence != 42 || *changed.Room != "archive" {
		t.Fatal("valid edit rejected", err)
	}
	after, err := json.Marshal(original.SigningTuple())
	if err != nil || string(after) != want || !reflect.DeepEqual(copy, original) || original.Via[0] != "local" || original.SessionAuth.ID != strings.Repeat("c", 64) {
		t.Fatal("input or edit modified original")
	}
	if bad, err := original.WithChanges(func(e *Envelope) { *e.TTL = -1 }); err == nil || bad != nil || *original.TTL != 2.5 {
		t.Fatal("invalid edit escaped")
	}
	var empty *Envelope
	if empty.Clone() != nil {
		t.Fatal("nil clone allocated")
	}
	if got, err := empty.WithChanges(nil); got != nil || err == nil {
		t.Fatal("empty envelope accepted")
	}
	direct, err := CreateEnvelope(CreateInput{From: "alice", To: "bob", Subject: "Question", Marker: "ASK"})
	if err != nil {
		t.Fatal(err)
	}
	edited, err := direct.WithChanges(func(next *Envelope) { next.Refs = append(next.Refs, "doc.md") })
	if err != nil || edited.Room != nil || edited.V != nil || edited.TTL != nil || len(direct.Refs) != 0 || !slices.Equal(edited.Refs, []string{"doc.md"}) {
		t.Fatal("editing an unversioned direct message changed its scope", err)
	}
	fallback, err := json.Marshal((&Envelope{ID: "bare"}).SigningTuple())
	if err != nil || string(fallback) != `["agent-bus-envelope-v1","bare",null,"","","","","","",[],null,"","",null,null,null,null]` {
		t.Fatal("optional signing fields changed", string(fallback), err)
	}
}

func TestADEEnvelopeThreadAndLinkBounds(t *testing.T) {
	for subject, want := range map[string]string{
		" \t": "general", "Re: Fwd:": "general", "Re: Café notes": "cafe-notes", "東京  計画": "東京-計画",
		strings.Repeat("🚀", MaxThreadLength/2):   strings.Repeat("🚀", MaxThreadLength/2),
		strings.Repeat("🚀", MaxThreadLength/2+1): "general",
	} {
		if got := DefaultThread(subject); got != want {
			t.Errorf("thread for %q = %q want %q", subject, got, want)
		}
	}
	refs := slices.Repeat([]string{"doc.md"}, MaxRefsCount)
	refs[0] = strings.Repeat("🚀", MaxRefLength/2)
	clone, err := ValidateRefs(refs)
	if err != nil || !slices.Equal(refs, clone) {
		t.Fatal("at-limit references rejected", err)
	}
	clone[0] = "changed.md"
	if refs[0] == clone[0] {
		t.Fatal("refs share backing storage")
	}
	for _, invalid := range [][]string{{""}, {"two links"}, {refs[0] + "a"}, append(refs, "extra.md")} {
		if value, err := ValidateRefs(invalid); err == nil || value != nil {
			t.Fatal("invalid refs accepted")
		}
	}
}

func TestADEEnvelopeCanonicalMetadata(t *testing.T) {
	fields := url.Values{"correlation": {"request:one"}, "submission": {"one"}, "deadline": {"2026-02-03T04:05:06.123Z"}, "ttl": {"1"}}
	if parsed, ok := ParseMessagingMetadata(MessagingReference + fields.Encode()); !ok || !reflect.DeepEqual(fields, parsed) {
		t.Fatal("metadata did not round trip", parsed)
	}
	for _, ref := range []string{"note.md", MessagingReference, MessagingReference + "ttl=%", MessagingReference + "ttl=2&submission=one", MessagingReference + "ttl=1&ttl=1", MessagingReference + "submission=", MessagingReference + "correlation=bad+id", MessagingReference + "deadline=yesterday", MessagingReference + "ttl=0", MessagingReference + "ttl=-1", MessagingReference + "other=1"} {
		if got, ok := ParseMessagingMetadata(ref); ok || got != nil {
			t.Errorf("unexpected metadata for %q", ref)
		}
	}
}

func TestADEEnvelopeAttentionLimits(t *testing.T) {
	if a, err := ParseAttention(nil); err != nil || len(a.Mentions)+len(a.Responders) != 0 {
		t.Fatal(a, err)
	}
	room := "review"
	names := make([]string, MaxAttention+1)
	for i := range names {
		names[i] = fmt.Sprintf("guest%02d", i)
	}
	msg := Envelope{Room: &room, To: room, From: "owner", Needs: "answer"}
	atLimit := Attention{Mentions: names[:MaxAttention], Responders: names[:MaxAttention]}
	msg.Refs = []string{atLimit.Reference()}
	if got, err := ParseAttention(&msg); err != nil || !reflect.DeepEqual(got, atLimit) {
		t.Fatal(got, err)
	}
	for _, ref := range []string{attentionV1 + "mention=%", attentionV1 + "responder=guest", (Attention{Mentions: names}).Reference(), (Attention{Mentions: atLimit.Mentions, Responders: names}).Reference(), (Attention{Mentions: names[:2], Responders: []string{names[1], names[0]}}).Reference()} {
		msg.Refs = []string{ref}
		if got, err := ParseAttention(&msg); err == nil || len(got.Mentions)+len(got.Responders) > 0 {
			t.Errorf("invalid attention returned recipients for %q", ref)
		}
	}
}

func TestADEEnvelopePersonTextBounds(t *testing.T) {
	if ParsePersonText(" \t\r\n ") != nil {
		t.Fatal("empty note accepted")
	}
	for _, s := range []string{"ASK", "ASK:", "@peer ASK:"} {
		m := ParsePersonText(s)
		if m == nil || m.Subject != "ASK" || m.Marker != "ASK" || m.Body != "" {
			t.Fatalf("unexpected standalone command %q: %+v", s, m)
		}
	}
	for limit, want := range map[int]string{0: "", 1: "", 3: "", 4: "🚀", 5: "🚀a", 8: "🚀a"} {
		if got := truncateUTF8Bytes("🚀a", limit); got != want {
			t.Fatalf("byte limit %d: %q", limit, got)
		}
	}
	m := ParsePersonText("@peer ASK: Review\n🚀", PersonOptions{MaxBody: 9})
	if m == nil || m.Body != "Review\n" || m.To == nil || *m.To != "peer" {
		t.Fatalf("partial unicode character or missing recipient %+v", m)
	}
}
