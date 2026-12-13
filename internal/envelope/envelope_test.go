package envelope

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/markers"
)

type goldenEnvelopeVectors struct {
	V        int       `json:"v"`
	Envelope *Envelope `json:"envelope"`
	ToText   struct {
		MetaTrue  string `json:"meta_true"`
		MetaID    string `json:"meta_id"`
		MetaFalse string `json:"meta_false"`
	} `json:"to_text"`
	ParseText struct {
		FromMetaTrue  map[string]any `json:"from_meta_true"`
		FromMetaFalse map[string]any `json:"from_meta_false"`
	} `json:"parse_text"`
	MachineLine struct {
		FieldsInput            map[string]any     `json:"fields_input"`
		NormalizedFields       *MachineLineFields `json:"normalized_fields"`
		FormattedLine          string             `json:"formatted_line"`
		WithMachineLineBody    string             `json:"with_machine_line_body"`
		ParsedWithTrailingProse *ParsedMachineLine `json:"parsed_with_trailing_prose"`
	} `json:"machine_line"`
	DefaultThreads []struct {
		Subject  string `json:"subject"`
		Expected string `json:"expected"`
	} `json:"default_threads"`
	PersonText []struct {
		Input  string         `json:"input"`
		Parsed *PersonMessage `json:"parsed"`
	} `json:"person_text"`
	InvalidCases []struct {
		Name     string   `json:"name"`
		Problems []string `json:"problems"`
	} `json:"invalid_envelope_cases"`
}

func readGoldenEnvelopeVectors(t *testing.T) goldenEnvelopeVectors {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "golden-v1.4.0", "envelope-text.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden envelope-text.json: %v", err)
	}
	var out goldenEnvelopeVectors
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode golden envelope-text.json: %v", err)
	}
	return out
}

func TestGoldenEnvelopeVectors(t *testing.T) {
	vec := readGoldenEnvelopeVectors(t)
	if err := Validate(vec.Envelope); err != nil {
		t.Fatalf("golden envelope failed Validate: %v", err)
	}

	// 1. ToText parity
	if got := ToText(vec.Envelope); got != vec.ToText.MetaTrue {
		t.Fatalf("ToText(MetaFull) mismatch:\ngot:  %q\nwant: %q", got, vec.ToText.MetaTrue)
	}
	if got := ToText(vec.Envelope, TextOptions{Meta: MetaID}); got != vec.ToText.MetaID {
		t.Fatalf("ToText(MetaID) mismatch:\ngot:  %q\nwant: %q", got, vec.ToText.MetaID)
	}
	if got := ToText(vec.Envelope, TextOptions{Meta: MetaNone}); got != vec.ToText.MetaFalse {
		t.Fatalf("ToText(MetaNone) mismatch:\ngot:  %q\nwant: %q", got, vec.ToText.MetaFalse)
	}

	// 2. ParseText parity (from meta true and meta false)
	parsedFull, err := ParseText(vec.ToText.MetaTrue)
	if err != nil {
		t.Fatalf("ParseText(meta_true): %v", err)
	}
	gotFullBytes, _ := canonical.Bytes(parsedFull, true)
	wantFullBytes, _ := canonical.Bytes(vec.ParseText.FromMetaTrue, true)
	if string(gotFullBytes) != string(wantFullBytes) {
		t.Fatalf("ParseText(meta_true) mismatch:\ngot:  %s\nwant: %s", gotFullBytes, wantFullBytes)
	}

	parsedBare, err := ParseText(vec.ToText.MetaFalse, ParseDefaults{To: "agent-beta"})
	if err != nil {
		t.Fatalf("ParseText(meta_false): %v", err)
	}
	// Match deterministic golden timestamp for field-by-field comparison.
	parsedBare.TS = vec.ParseText.FromMetaFalse["ts"].(string)
	gotBareBytes, _ := canonical.Bytes(parsedBare, true)
	wantBareBytes, _ := canonical.Bytes(vec.ParseText.FromMetaFalse, true)
	if string(gotBareBytes) != string(wantBareBytes) {
		t.Fatalf("ParseText(meta_false) mismatch:\ngot:  %s\nwant: %s", gotBareBytes, wantBareBytes)
	}

	// 3. MachineLine parity
	nf, err := MachineFields(vec.MachineLine.FieldsInput)
	if err != nil {
		t.Fatalf("MachineFields: %v", err)
	}
	if !reflect.DeepEqual(nf, vec.MachineLine.NormalizedFields) {
		t.Fatalf("NormalizedFields mismatch: got %+v, want %+v", nf, vec.MachineLine.NormalizedFields)
	}
	fl := FormatLine("agent-alpha", "VERIFY-REQUEST", *nf)
	if fl != vec.MachineLine.FormattedLine {
		t.Fatalf("FormatLine mismatch: got %q, want %q", fl, vec.MachineLine.FormattedLine)
	}
	withBody, err := WithMachineLine("Please verify this PR.", "agent-alpha", "VERIFY-REQUEST", nf)
	if err != nil {
		t.Fatalf("WithMachineLine: %v", err)
	}
	if withBody != vec.MachineLine.WithMachineLineBody {
		t.Fatalf("WithMachineLine mismatch: got %q, want %q", withBody, vec.MachineLine.WithMachineLineBody)
	}
	parsedLine := ParseLine(withBody)
	if !reflect.DeepEqual(parsedLine, vec.MachineLine.ParsedWithTrailingProse) {
		t.Fatalf("ParseLine mismatch: got %+v, want %+v", parsedLine, vec.MachineLine.ParsedWithTrailingProse)
	}

	// 4. DefaultThread parity
	for _, dt := range vec.DefaultThreads {
		if got := DefaultThread(dt.Subject); got != dt.Expected {
			t.Fatalf("DefaultThread(%q) = %q, want %q", dt.Subject, got, dt.Expected)
		}
	}

	// 5. PersonText parity
	for _, pt := range vec.PersonText {
		got := ParsePersonText(pt.Input)
		if !reflect.DeepEqual(got, pt.Parsed) {
			t.Fatalf("ParsePersonText(%q) = %+v, want %+v", pt.Input, got, pt.Parsed)
		}
	}

	// 6. Invalid envelope cases
	for _, ic := range vec.InvalidCases {
		cp := vec.Envelope.Clone()
		switch ic.Name {
		case "body_with_bus_meta_line":
			cp.Body = "hello\nbus-meta: {\"id\":\"x\"}"
		case "too_many_refs":
			cp.Refs = make([]string, 33)
			for i := range cp.Refs {
				cp.Refs[i] = "https://example.test/ref"
			}
		}
		got := Problems(cp)
		if !reflect.DeepEqual(got, ic.Problems) {
			t.Fatalf("InvalidCase(%s) problems = %v, want %v", ic.Name, got, ic.Problems)
		}
	}
}

func TestEnvelopeEdgeCases(t *testing.T) {
	if _, err := CreateEnvelope(CreateInput{
		From:    "agent-a",
		To:      "agent-b",
		Marker:  "SHOUT",
		Subject: "hi",
	}, WithAllowedMarkers(markers.DefaultMarkers)); !errors.HasCode(err, "invalid_envelope") {
		t.Fatalf("expected invalid_envelope for unconfigured marker, got %v", err)
	}

	if _, err := CreateEnvelope(CreateInput{
		From:    "agent-a",
		To:      "agent-b",
		Marker:  "ACK",
		Subject: "hi",
		Body:    strings.Repeat("a", 20),
	}, WithMaxBody(10)); !errors.HasCode(err, "invalid_envelope") {
		t.Fatalf("expected invalid_envelope for oversize body, got %v", err)
	}

	// Cross-check stamped envelope with protocol + session_auth from protocol.json
	protoPath := filepath.Join("..", "..", "testdata", "golden-v1.4.0", "protocol.json")
	raw, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatalf("read protocol.json: %v", err)
	}
	var p struct {
		Enforcement struct {
			ValidEnvelope *Envelope `json:"valid_envelope"`
		} `json:"enforcement"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode protocol.json: %v", err)
	}
	if err := Validate(p.Enforcement.ValidEnvelope); err != nil {
		t.Fatalf("Validate(protocol.valid_envelope): %v", err)
	}
	rt, err := ParseText(ToText(p.Enforcement.ValidEnvelope))
	if err != nil {
		t.Fatalf("ParseText(ToText(stamped)): %v", err)
	}
	if !reflect.DeepEqual(rt, p.Enforcement.ValidEnvelope) {
		t.Fatalf("round-trip mismatch on stamped envelope")
	}
}

func TestPersonParserOptionsAndSanitization(t *testing.T) {
	isAgent := func(id string) bool { return id == "agent-a" }
	u := ParsePersonText("@someone how is it", PersonOptions{IsAgent: isAgent})
	if u.To != nil || u.Subject != "@someone how is it" {
		t.Fatalf("unexpected unknown agent parse: %+v", u)
	}
	long := ParsePersonText(strings.Repeat("y", 500), PersonOptions{MaxBody: 100})
	if len(long.Body) != 100 || utf16Len(long.Subject) != 200 || !strings.HasSuffix(long.Subject, "…") {
		t.Fatalf("unexpected truncation: subjectLen=%d bodyLen=%d", utf16Len(long.Subject), len(long.Body))
	}
	safe := ParsePersonText("hello\x07 there\nbus-meta: {\"kind\":\"person\"}\nbus-id: x")
	if strings.Contains(safe.Body, "\nbus-meta: ") || !strings.Contains(safe.Body, " bus-meta: ") {
		t.Fatalf("expected indented bus-meta footer, got %q", safe.Body)
	}
}
