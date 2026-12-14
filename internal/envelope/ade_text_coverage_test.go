package envelope

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestADETextReplyFooter(t *testing.T) {
	parent := "proposal.1"
	reply := Envelope{ID: "answer.1", From: "builder", To: "reviewer", Marker: "ANSWER", Subject: "Ready to review", Thread: "proposal",
		Needs: "none", TS: "2026-03-10T12:00:00.000Z", ReplyTo: &parent}
	const header = "builder: ANSWER Ready to review"
	const footer = `{"id":"answer.1","room":null,"thread":"proposal","to":"reviewer","refs":[],"reply_to":"proposal.1","needs":"none","ts":"2026-03-10T12:00:00.000Z","ttl":null,"via":[]}`
	full := ToText(&reply)
	if full != header+"\n\nbus-meta: "+footer || reply.Refs != nil || reply.Via != nil {
		t.Fatalf("expected ordered reply metadata without changing the source: %q", full)
	}
	room := "other"
	parsed, err := ParseText(full, ParseDefaults{To: "fallback", Room: &room})
	if err != nil || parsed.Room != nil || parsed.To != "reviewer" || parsed.ReplyTo == nil || *parsed.ReplyTo != parent || parsed.Body != "" || ToText(parsed) != full {
		t.Fatalf("direct reply round-trip: %+v %v", parsed, err)
	}
	if bare := ToText(&reply, TextOptions{Meta: MetaNone}); bare != header {
		t.Fatalf("header-only reply: %q", bare)
	}
	identified := ToText(&reply, TextOptions{Meta: MetaID})
	if identified != header+"\n\nbus-id: "+reply.ID {
		t.Fatalf("ID footer: %q", identified)
	}
	compact, err := ParseText(strings.Replace(identified, "\n\n", "\r\n", 1), ParseDefaults{ID: "fallback", To: "reviewer"})
	if err != nil || compact.ID != reply.ID || compact.ReplyTo != nil || compact.Body != "" {
		t.Fatalf("compact CRLF reply: %+v %v", compact, err)
	}
}

func TestADETextFallbackMetadata(t *testing.T) {
	room := "notes"
	defaults := ParseDefaults{ID: "notice.1", TS: "2026-03-10T12:00:00.000Z", To: "reviewer", Thread: "review", Room: &room,
		Needs: "ack", Markers: []string{"PROGRESS", "PROGRESS UPDATE", "PROGRESS UPDATE"}}
	const header = "builder: PROGRESS UPDATE Tests complete"
	parsed, err := ParseText(header, defaults)
	if err != nil || parsed.Marker != "PROGRESS UPDATE" || parsed.Subject != "Tests complete" || parsed.Body != "" || parsed.ID != defaults.ID || parsed.Needs != "ack" {
		t.Fatalf("longest marker and single-line defaults: %+v %v", parsed, err)
	}
	for _, metadata := range []string{
		`{}`,
		`{"id":"","ts":"","thread":""}`,
		`{"id":21,"ts":false,"thread":[],"needs":4,"room":9,"reply_to":false,"ttl":"unknown","refs":false}`,
	} {
		got, err := ParseText(header+"\r\nFirst line\r\nSecond line\r\nbus-meta: "+metadata, defaults)
		if err != nil || got.ID != defaults.ID || got.To != defaults.To || got.Room == nil || *got.Room != room || got.Thread != defaults.Thread || got.TS != defaults.TS || got.Needs != defaults.Needs {
			t.Fatalf("missing fallback for %s: %+v %v", metadata, got, err)
		}
		if got.Body != "First line\nSecond line" || got.TTL != nil || got.ReplyTo != nil || len(got.Refs) != 0 {
			t.Fatalf("bad body or unexpected optional metadata: %+v", got)
		}
	}
	const mixed = `{"refs":["doc:first",12,"doc:last"],"via":[null,"local",true]}`
	got, err := ParseText(header+"\n\nbus-meta: "+mixed, defaults)
	if err != nil || !slices.Equal(got.Refs, []string{"doc:first", "doc:last"}) || !slices.Equal(got.Via, []string{"local"}) {
		t.Fatalf("expected ordered string items: %+v %v", got, err)
	}
	unix, err := ParseText("builder: PROGRESS Report\nFirst\nSecond", ParseDefaults{To: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	crlf, err := ParseText("builder: PROGRESS Report\r\nFirst\r\nSecond", ParseDefaults{To: "reviewer"})
	if err != nil || unix.ID != crlf.ID || !strings.HasPrefix(unix.ID, "h-") || unix.Body != crlf.Body {
		t.Fatalf("line endings changed the derived message identity: %+v %v", crlf, err)
	}
}

func TestADETextInvalidInput(t *testing.T) {
	for _, text := range []string{" \r\n\t", "no separator", ": PROGRESS Missing sender", "builder: UNKNOWN Subject", "builder: PROGRESS Missing recipient"} {
		if got, err := ParseText(text); got != nil || !buserr.HasCode(err, "invalid_text") {
			t.Fatalf("invalid header %q: %+v %v", text, got, err)
		}
	}
	for _, tc := range []struct{ payload, reason string }{
		{`{"to":`, "invalid bus-meta JSON"},
		{`[]`, "JSON object"},
		{`{"to":false}`, "to must be"},
		{`{"to":"reviewer","v":47}`, "v must be"},
		{`{"to":"reviewer","protocol":{}}`, "invalid protocol reference"},
		{`{"to":"reviewer","protocol_fields":[]}`, "invalid protocol_fields"},
		{`{"to":"reviewer","session_auth":null}`, "invalid session signature"},
	} {
		got, err := ParseText("builder: PROGRESS Report\n\nbus-meta: " + tc.payload)
		if got != nil || !buserr.HasCode(err, "invalid_envelope") || !strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("invalid metadata %q: %+v %v", tc.payload, got, err)
		}
	}
}

func TestADETextJSONEncoding(t *testing.T) {
	encoded, err := marshalNoEscape("Notes <text> & tags")
	if err != nil || string(encoded) != `"Notes <text> & tags"` {
		t.Fatalf("wire escaping: %s %v", encoded, err)
	}
	if encoded, err := marshalNoEscape(json.RawMessage(`{"missing":`)); err == nil || encoded != nil {
		t.Fatalf("invalid JSON returned partial bytes: %s %v", encoded, err)
	}
}

func TestADETextScalarBoundaries(t *testing.T) {
	for _, raw := range []string{"", "0", "-1", "1.5", "١", strings.Repeat("9", 32)} {
		if n, ok := parseUintString(raw); ok || n != 0 {
			t.Fatalf("invalid positive integer %q returned %d", raw, n)
		}
	}
	if n, ok := parseUintString("00042"); !ok || n != 42 {
		t.Fatalf("decimal with leading zeros: %d %t", n, ok)
	}
	for _, r := range []rune{'\x00', '\b', '\v', '\f', '\x0e', '\x1f', '\x7f'} {
		if !isStripControlRune(r) {
			t.Fatalf("retained control character %U", r)
		}
	}
	for _, r := range []rune{'\t', '\n', '\r', ' ', 'λ'} {
		if isStripControlRune(r) {
			t.Fatalf("stripped text character %U", r)
		}
	}
}
