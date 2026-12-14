package protocol

import (
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestProtocolBundleRejectsMalformedConfigurationSections(t *testing.T) {
	for _, tc := range []struct {
		name, key, message string
		value              any
	}{
		{"schema", "schema", "schema", 2},
		{"identifier", "id", "id", ""},
		{"title", "title", "title", " "},
		{"instructions", "instructions", "instructions", 5},
		{"marker opt-in", "allow_other_markers", "boolean", "false"},
		{"capability type", "capabilities", "string list", "not-a-list"},
		{"capability value", "capabilities", "capability entry", []string{" "}},
		{"duplicate capability", "capabilities", "Duplicate capability", []string{CapWireProtobufV2, CapWireProtobufV2}},
		{"field section", "fields", "object", []string{"budget"}},
		{"field identifier", "fields", "field name", map[string]any{"$invalid": map[string]any{"type": "string"}}},
		{"field shape", "fields", "field spec", map[string]any{"budget": "string"}},
		{"field type", "fields", "Unsupported field", map[string]any{"budget": map[string]any{"type": "object"}}},
		{"enum shape", "fields", "enum", map[string]any{"budget": map[string]any{"type": "integer", "enum": []int{}}}},
		{"enum wrong value", "fields", "enum", map[string]any{"budget": map[string]any{"type": "integer", "enum": []string{"two"}}}},
		{"enum duplicate value", "fields", "enum", map[string]any{"budget": map[string]any{"type": "integer", "enum": []int{2, 2}}}},
		{"rule section", "rules", "object", []string{"PROGRESS"}},
		{"reserved marker", "rules", "reserved marker", map[string]any{"INVITE": map[string]any{}}},
		{"invalid rule", "rules", "Invalid rule", map[string]any{"PROGRESS": 1}},
		{"invalid required", "rules", "required fields", map[string]any{"PROGRESS": map[string]any{"required": "body"}}},
		{"unknown field", "rules", "required fields", map[string]any{"PROGRESS": map[string]any{"required": []string{"fields.missing"}}}},
		{"unknown machine field", "rules", "required fields", map[string]any{"PROGRESS": map[string]any{"required": []string{"machine.missing"}}}},
		{"invalid needs", "rules", "needs requirement", map[string]any{"PROGRESS": map[string]any{"needs": true}}},
		{"empty states", "rules", "states requirement", map[string]any{"PROGRESS": map[string]any{"states": []string{}}}},
		{"invalid state", "rules", "Invalid state", map[string]any{"PROGRESS": map[string]any{"states": []string{"invalid"}}}},
		{"route list", "routes", "non-empty list", []string{}},
		{"route value", "routes", "Invalid route", []string{"not/a/route"}},
		{"source shape", "source", "protocol source", []string{}},
		{"source page id", "source", "page_id", map[string]any{"page_id": "not-numeric"}},
		{"source version", "source", "page_version", map[string]any{"page_version": 0}},
		{"source title", "source", "source title", map[string]any{"title": "  "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := BuiltinProtocol().CanonicalMap()
			bundle[tc.key] = tc.value
			got, err := ValidateBundle(bundle)
			if got != nil || !buserr.HasCode(err, "invalid_protocol") || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("ValidateBundle(%s) = %+v, %v; expected %q", tc.key, got, err, tc.message)
			}
		})
	}
}

func TestProtocolEnforcesTypedEnumAndMachineFieldRequirements(t *testing.T) {
	base := BuiltinProtocol()
	base.Fields = map[string]FieldSpec{"priority": {Type: "integer", Enum: []any{1, 2}}, "reviewed": {Type: "boolean"}}
	base.Rules = map[string]RuleSpec{"PROGRESS": {Needs: "ack", Required: []string{
		"body", "refs", "fields.priority", "machine.key", "machine.pr", "machine.head", "machine.state", "machine.jira",
	}}}
	bundle, err := ValidateBundle(base)
	if err != nil {
		t.Fatal(err)
	}
	prID, head := 5, "abc1234"
	fields := envelope.MachineLineFields{
		Key: "PROJ-1", PR: &prID, Head: &head, State: "running", Extra: map[string]string{"jira": "42"},
	}
	body, err := envelope.WithMachineLine("Status update.", "sender", "PROGRESS", &fields)
	if err != nil {
		t.Fatal(err)
	}
	accepted := envelope.Envelope{
		From: "sender", Marker: "PROGRESS", Needs: "ack", Body: body, Refs: []string{"https://example.test/check"},
		ProtocolFields: map[string]any{"priority": 2.0, "reviewed": true, "undefined-field": "allowed"},
	}
	if err := EnforceBundle(bundle, &accepted); err != nil {
		t.Fatalf("valid message rejected: %v", err)
	}
	for _, tc := range []struct {
		name, message string
		change        func(*envelope.Envelope)
	}{
		{"wrong enum", "allowed enum", func(e *envelope.Envelope) { e.ProtocolFields = map[string]any{"priority": 3} }},
		{"wrong field type", "match type", func(e *envelope.Envelope) { e.ProtocolFields = map[string]any{"priority": "2"} }},
		{"missing field", "requires fields", func(e *envelope.Envelope) { e.ProtocolFields = nil }},
		{"missing refs", "requires refs", func(e *envelope.Envelope) { e.Refs = nil }},
		{"wrong needs", "requires needs", func(e *envelope.Envelope) { e.Needs = "none" }},
		{"missing pull request", "requires machine.pr", func(e *envelope.Envelope) { e.Body = strings.Replace(e.Body, " pr=5", "", 1) }},
		{"missing head", "requires machine.head", func(e *envelope.Envelope) { e.Body = strings.Replace(e.Body, " head=abc1234", "", 1) }},
		{"missing tracking field", "requires machine.jira", func(e *envelope.Envelope) { e.Body = strings.Replace(e.Body, " jira=42", "", 1) }},
		{"wrong sender", "matching", func(e *envelope.Envelope) { e.From = "different" }},
		{"missing machine line", "machine line", func(e *envelope.Envelope) { e.Body = "No header" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := accepted
			tc.change(&candidate)
			if err := EnforceBundle(bundle, &candidate); !buserr.HasCode(err, "protocol_rule") || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("EnforceBundle = %v, want %q", err, tc.message)
			}
		})
	}
}
