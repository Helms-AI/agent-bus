package envelope

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func adeValidationMessage() Envelope {
	parent := "parent-1"
	return Envelope{
		ID: "answer-1", Thread: "review", From: "alpha", To: "beta", Marker: "ANSWER",
		Subject: "Review result", Body: "Café", ReplyTo: &parent, Needs: "none", TS: "2026-01-12T12:00:00Z",
		Refs: []string{"doc:review"}, Via: []string{"local"},
	}
}

func TestADEValidationRepresentations(t *testing.T) {
	msg := adeValidationMessage()
	opts := []Option{nil, WithAllowedMarkers([]string{"ANSWER"}), WithMaxBody(5)}
	if err := Validate(msg, opts...); err != nil {
		t.Fatal(err)
	}
	if !IsValid(&msg, opts...) {
		t.Fatal("pointer rejected at exact UTF-8 byte limit")
	}
	if err := Validate(msg, WithMaxBody(4)); !buserr.HasCode(err, "invalid_envelope") || !strings.Contains(err.Error(), "body is 5 bytes (limit is 4)") {
		t.Fatalf("body limit: %v", err)
	}
	if err := Validate(&msg, WithAllowedMarkers([]string{"QUESTION"})); !buserr.HasCode(err, "invalid_envelope") || !strings.Contains(err.Error(), "marker ANSWER") {
		t.Fatalf("marker policy: %v", err)
	}

	msg.Refs = nil
	msg.Via = nil
	want := []string{"refs must be a list of links with no whitespace", "via must be a list of adapter names"}
	if got := Problems(msg); !slices.Equal(got, want) {
		t.Fatalf("nil lists: %v", got)
	}
	if err := Validate(&msg); !buserr.HasCode(err, "invalid_envelope") || !strings.Contains(err.Error(), strings.Join(want, "; ")) {
		t.Fatalf("aggregate validation failure: %v", err)
	}

	var empty *Envelope
	if got := Problems(empty); len(got) == 0 || !slices.Equal(got, Problems("not an envelope")) {
		t.Fatalf("missing fields: %v", got)
	}
}

// Apply each JSON fragment to a fresh valid transport object. The dynamic
// values stay at the decoder boundary and are validated before any use.
func adeValidationWire(t *testing.T, patch, want string) {
	t.Helper()
	raw, err := json.Marshal(adeValidationMessage())
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(patch))
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		t.Fatal(err)
	}
	err = Validate(wire, WithAllowedMarkers([]string{"ANSWER"}), WithMaxBody(5))
	if want == "" {
		if err != nil {
			t.Fatalf("valid wire object rejected: %v", err)
		}
		return
	}
	problems := Problems(wire)
	if !buserr.HasCode(err, "invalid_envelope") || len(problems) != 1 || !strings.HasPrefix(problems[0], want) {
		t.Fatalf("expected one %q problem, got %v (%v)", want, problems, err)
	}
}

func TestADEValidationWireFields(t *testing.T) {
	for _, tc := range []struct{ name, patch, want string }{
		{"optional nulls", `{"v":null,"protocol":null,"protocol_fields":null,"reply_to":null,"room":null,"ttl":null}`, ""},
		{"room address", `{"room":"` + strings.Repeat("a", 80) + `","to":"` + strings.Repeat("a", 80) + `","ttl":0.5,"v":"ab01234"}`, ""},
		{"empty id", `{"id":""}`, "id must"},
		{"room type", `{"room":[]}`, "room must"},
		{"room case", `{"room":"Review"}`, "room must"},
		{"empty thread", `{"thread":""}`, "thread must"},
		{"thread spacing", `{"thread":"two words"}`, "thread must"},
		{"sender", `{"from":"bad sender"}`, "from must"},
		{"recipient", `{"to":"bad recipient"}`, "to must"},
		{"empty marker", `{"marker":""}`, "marker must"},
		{"marker case", `{"marker":"answer"}`, "marker must"},
		{"long marker", `{"marker":"` + strings.Repeat("A", 65) + `"}`, "marker must"},
		{"empty subject", `{"subject":""}`, "subject must"},
		{"subject newline", `{"subject":"two\nlines"}`, "subject must"},
		{"body shape", `{"body":false}`, "body must"},
		{"parent type", `{"reply_to":23}`, "reply_to must"},
		{"parent id", `{"reply_to":"a b"}`, "reply_to must"},
		{"unsupported need", `{"needs":"receipt"}`, "needs must"},
		{"bad calendar date", `{"ts":"2026-02-29"}`, "ts must"},
		{"zero lifetime", `{"ttl":0}`, "ttl must"},
		{"lifetime type", `{"ttl":"30"}`, "ttl must"},
		{"commit type", `{"v":7}`, "v must"},
		{"commit syntax", `{"v":"abcdefg"}`, "v must"},
		{"reference type", `{"refs":[false]}`, "refs must"},
		{"route type", `{"via":[null]}`, "via must"},
		{"null signature", `{"session_auth":null}`, "invalid session signature"},
		{"signature shape", `{"session_auth":"text"}`, "invalid session signature"},
		{"signature missing field", `{"session_auth":{"id":"session"}}`, "invalid session signature"},
		{"signature format", `{"session_auth":{"id":"session","sig":"short"}}`, "invalid session signature"},
	} {
		t.Run(tc.name, func(t *testing.T) { adeValidationWire(t, tc.patch, tc.want) })
	}
}

func TestADEValidationUnicodeLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		max  int
	}{
		{"thread", MaxThreadLength}, {"subject", MaxSubjectLength},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Astral runes count as two UTF-16 code units on the JS peer.
			boundary := strings.Repeat("🌐", tc.max/2)
			field := func(value string) string { return `{"` + tc.name + `":"` + value + `"}` }
			adeValidationWire(t, field(boundary), "")
			adeValidationWire(t, field(boundary+"x"), tc.name+" must")
		})
	}
}

func TestADEValidationLists(t *testing.T) {
	for _, tc := range []struct {
		field, valid string
		max          int
		invalid      []string
	}{
		{"refs", strings.Repeat("x", MaxRefLength), MaxRefsCount, []string{"", "two words", strings.Repeat("x", MaxRefLength+1)}},
		{"via", "local", MaxViaCount, []string{"", "Local", strings.Repeat("a", 33)}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			check := func(items []string, valid bool) {
				t.Helper()
				msg := adeValidationMessage()
				if tc.field == "refs" {
					msg.Refs = items
				} else {
					msg.Via = items
				}
				if IsValid(msg) != valid {
					t.Fatalf("structured list of length %d: %v", len(items), Problems(msg))
				}
				// Native adapters may supply []string instead of decoded JSON arrays.
				raw, err := json.Marshal(adeValidationMessage())
				if err != nil {
					t.Fatal(err)
				}
				var wire map[string]any
				if err := json.Unmarshal(raw, &wire); err != nil {
					t.Fatal(err)
				}
				wire[tc.field] = items
				if IsValid(wire) != valid {
					t.Fatalf("native list of length %d: %v", len(items), Problems(wire))
				}
			}
			atLimit := slices.Repeat([]string{tc.valid}, tc.max)
			check(atLimit, true)
			check(append(atLimit, tc.valid), false)
			for _, bad := range tc.invalid {
				check([]string{bad}, false)
			}
		})
	}
}

func TestADEValidationProtocol(t *testing.T) {
	digest := strings.Repeat("a", 64)
	ref := func(sequence string) string {
		return `{"id":"review","revision":"` + digest + `","digest":"` + digest + `","sequence":` + sequence + `}`
	}
	for _, invalid := range []string{`"review"`, `{}`, ref("-1"), ref("1.5"), ref(`"1"`), ref("9007199254740992")} {
		adeValidationWire(t, `{"protocol":`+invalid+`}`, "invalid protocol reference")
	}
	adeValidationWire(t, `{"protocol_fields":{"attempt":1}}`, "invalid protocol_fields")
	withFields := func(fields string) string { return `{"protocol":` + ref("0") + `,"protocol_fields":` + fields + `}` }
	for _, invalid := range []string{`[]`, `{"BadKey":true}`, `{"state":[]}`, `{"amount":0.5}`, `{"state":null}`, `{"amount":-9007199254740992}`} {
		adeValidationWire(t, withFields(invalid), "invalid protocol_fields")
	}
	label := strings.Repeat("a", MaxProtocolFieldStrLen)
	adeValidationWire(t, withFields(`{"ready":true,"count":9007199254740991,"label":"`+label+`"}`), "")
	adeValidationWire(t, withFields(`{"label":"`+label+`a"}`), "invalid protocol_fields")
	fields := make(map[string]int)
	for i := range MaxProtocolFieldsCount + 1 {
		fields["field_"+strconv.Itoa(i)] = i
	}
	for _, count := range []int{MaxProtocolFieldsCount + 1, MaxProtocolFieldsCount} {
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if count > MaxProtocolFieldsCount {
			want = "invalid protocol_fields"
		}
		adeValidationWire(t, withFields(string(raw)), want)
		delete(fields, "field_0")
	}
}

func TestADEValidationNumericRepresentations(t *testing.T) {
	if seconds, ok := toFiniteNumber(int(60)); !ok || seconds != 60 {
		t.Fatalf("int seconds: %v %v", seconds, ok)
	}
	if seconds, ok := toFiniteNumber(int64(90)); !ok || seconds != 90 {
		t.Fatalf("int64 seconds: %v %v", seconds, ok)
	}
	if n, ok := isSafeInteger(int(-4)); !ok || n != -4 {
		t.Fatalf("int: %v %v", n, ok)
	}
	if n, ok := isSafeInteger(int64(MaxSafeInteger)); !ok || n != MaxSafeInteger {
		t.Fatalf("max int64: %v %v", n, ok)
	}
	if _, ok := isSafeInteger(int64(-MaxSafeInteger - 1)); ok {
		t.Fatal("accepted unsafe int64")
	}
	for _, n := range []float64{math.Inf(1), math.Inf(-1), math.NaN()} {
		msg := adeValidationMessage()
		msg.TTL = &n
		if IsValid(msg) {
			t.Fatalf("accepted nonfinite TTL %v", n)
		}
		if _, ok := isSafeInteger(n); ok {
			t.Fatalf("accepted nonfinite integer %v", n)
		}
	}
	for _, n := range []float64{0.5, -MaxSafeInteger - 1, MaxSafeInteger + 1} {
		if _, ok := isSafeInteger(n); ok {
			t.Fatalf("accepted unsafe float %v", n)
		}
	}
	// json.Number may also be constructed by an adapter before encoding.
	for _, n := range []json.Number{"NaN", "Inf", "-Inf", "invalid", "1e500"} {
		if _, ok := toFiniteNumber(n); ok {
			t.Fatalf("accepted nonfinite number %q", n)
		}
		if _, ok := isSafeInteger(n); ok {
			t.Fatalf("accepted nonfinite integer %q", n)
		}
	}
}

func TestADEValidationTimestampFormats(t *testing.T) {
	utc := time.Date(2026, 1, 12, 12, 30, 0, 0, time.UTC)
	for _, input := range []string{"2026-01-12T14:30:00+02:00", "2026-01-12T12:30:00", "2026-01-12 12:30:00"} {
		if got, ok := ParseTimestamp(input); !ok || !got.Equal(utc) {
			t.Fatalf("timestamp %q: %v %v", input, got, ok)
		}
	}
	if _, ok := ParseTimestamp(""); ok {
		t.Fatal("accepted missing timestamp")
	}
}
