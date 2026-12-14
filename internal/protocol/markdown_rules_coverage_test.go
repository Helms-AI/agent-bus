package protocol

import (
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestProtocolRulesYAMLUsesBlockSequencesAndQuotedScalarValues(t *testing.T) {
	rules := strings.Join([]string{
		"# leading comment",
		"id: fixture-yaml # trailing comment",
		"allow_other_markers: false",
		"capabilities:",
		"  - message-rules-v1",
		"  - 'routes-v1'",
		"routes:",
		"  - nats",
		"fields:",
		"  status: {type: string, enum: [\"pass # confirmed\", 'needs owner''s review']}",
		"  count:",
		"    type: integer",
		"    enum:",
		"      - 0",
		"      - 2",
		"  optional: {type: boolean, enum: [true, false]}",
		"rules:",
		"  PROGRESS:",
		"    needs: ack",
		"    required:",
		"      - body",
		"      - fields.count",
	}, "\n")
	const instructions = "Instruction text stays outside the rules block."
	md := instructions + "\n\n## Agent Bus rules\n\n~~~yaml\n" + rules + "\n~~~\n"
	result, err := ParseProtocolMarkdown(md, MarkdownCompileOptions{Title: "Protocol document"})
	if err != nil || !result.HasRulesBlock || result.Format != "yaml" || result.Bundle.ID != "fixture-yaml" ||
		result.Bundle.AllowOtherMarkers || !slices.Equal(result.Bundle.Routes, []string{"nats"}) || result.Bundle.Instructions != instructions {
		t.Fatalf("unexpected Markdown rules: %+v, %v", result, err)
	}
	rule := result.Bundle.Rules["PROGRESS"]
	status, count := result.Bundle.Fields["status"], result.Bundle.Fields["count"]
	if rule.Needs != "ack" || !slices.Equal(rule.Required, []string{"body", "fields.count"}) ||
		!slices.Equal(status.Enum, []any{"pass # confirmed", "needs owner's review"}) || !slices.Equal(count.Enum, []any{0.0, 2.0}) {
		t.Fatalf("lost typed sequence or quoted literal: %+v, %+v, %+v", rule, status, count)
	}
}

func TestProtocolRulesMarkdownRejectsAmbiguousOrMalformedBlocks(t *testing.T) {
	block := func(language, content string) string {
		return "## Agent Bus rules\n\n~~~" + language + "\n" + content + "\n~~~\n"
	}
	for _, tc := range []struct{ name, source, message string }{
		{"duplicate", block("yaml", "id: valid") + "\n" + block("json", "{}"), "more than one"},
		{"forbidden key", block("json", `{"title":"override"}`), "may only set"},
		{"JSON syntax", block("json", "{invalid"), "not valid JSON"},
		{"JSON list", block("json", `[]`), "JSON object"},
		{"YAML alias", block("yaml", "fields:\n  *elsewhere"), "Unsupported YAML"},
		{"YAML indentation", block("yaml", "id: valid\n  unexpected: entry"), "indentation"},
		{"YAML tab", block("yaml", "fields:\n\tstatus: string"), "Tabs"},
		{"YAML object", block("yaml", "- nats"), "parse to an object"},
		{"YAML mapping", block("yaml", "invalid entry"), "Invalid YAML mapping"},
		{"YAML malformed flow", block("yaml", "fields: {invalid}"), "inline YAML map"},
		{"YAML nested invalid entry", block("yaml", "routes:\n  - {invalid}"), "inline YAML map"},
		{"backup syntax", "## Agent Bus backup\n\n~~~json\n{invalid\n~~~\n", "backup block is not valid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseProtocolMarkdown(tc.source, MarkdownCompileOptions{Title: "Fixture"}); !buserr.HasCode(err, "invalid_protocol") || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("compile returned %v, want %q", err, tc.message)
			}
		})
	}
}

func TestProtocolRulesFenceWithoutLanguageInfersFormat(t *testing.T) {
	const instructions = "Report status in plain language."
	for _, tc := range []struct{ name, rules, format string }{
		{"JSON", `{"id":"inferred","routes":["nats"]}`, "json"},
		{"YAML", "id: inferred\nroutes: [nats]", "yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markdown := instructions + "\n\n## Agent Bus rules\n\n~~~\n" + tc.rules + "\n~~~\n"
			result, err := ParseProtocolMarkdown(markdown, MarkdownCompileOptions{Title: "Status rules"})
			if err != nil || !result.HasRulesBlock || result.Format != tc.format || result.Bundle.ID != "inferred" ||
				!slices.Equal(result.Bundle.Routes, []string{"nats"}) || result.Bundle.Instructions != instructions {
				t.Fatalf("inferred rules = %+v, %v", result, err)
			}
		})
	}
	invalid := "## Agent Bus rules\n\n~~~\n{invalid\n~~~\n"
	if _, err := ParseProtocolMarkdown(invalid, MarkdownCompileOptions{Title: "Status rules"}); !buserr.HasCode(err, "invalid_protocol") {
		t.Fatalf("malformed inferred JSON returned %v", err)
	}
}
