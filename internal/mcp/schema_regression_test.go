package mcp

import (
	"encoding/json"
	"testing"
)

// The schema validator receives dynamically typed JSON only at the RPC boundary.
func TestSchemaValidationWireContract(t *testing.T) {
	tests := []struct {
		name      string
		schema    string
		arguments string
		want      string
	}{
		{"required property", `{"required":["mode"]}`, `{}`, "missing mode"},
		{"null arguments", `{}`, `null`, "arguments must be an object"},
		{"unknown property", `{"properties":{}}`, `{"surprise":0}`, "invalid argument surprise"},
		{"extra property allowed", `{"additionalProperties":true}`, `{"extension":0}`, ""},
		{"explicit deny", `{"additionalProperties":false}`, `{"extension":0}`, "invalid argument extension"},
		{"undefined property schema", `{"properties":{"mode":null}}`, `{"mode":"local"}`, "invalid argument mode"},
		{"unknown type", `{"properties":{"mode":{"type":"unexpected"}}}`, `{"mode":"local"}`, "invalid argument mode"},
		{"array required", `{"properties":{"ids":{"type":"array"}}}`, `{"ids":"item"}`, "invalid argument ids"},
		{"array too short", `{"properties":{"ids":{"type":"array","minItems":1}}}`, `{"ids":[]}`, "invalid argument ids"},
		{"array too long", `{"properties":{"ids":{"type":"array","maxItems":1}}}`, `{"ids":["a","b"]}`, "invalid argument ids"},
		{"array item error", `{"properties":{"ids":{"type":"array","items":{"type":"string"}}}}`, `{"ids":["ok",17]}`, "invalid argument ids[1]"},
		{"array items accepted", `{"properties":{"ids":{"type":"array","minItems":1,"maxItems":2,"items":{"type":"string"}}}}`, `{"ids":["one","two"]}`, ""},
		{"object required", `{"properties":{"labels":{"type":"object"}}}`, `{"labels":null}`, "invalid argument labels"},
		{"object bounded", `{"properties":{"labels":{"type":"object","maxProperties":1}}}`, `{"labels":{"a":1,"b":2}}`, "invalid argument labels"},
		{"map member type", `{"properties":{"labels":{"type":"object","additionalProperties":{"type":"boolean"}}}}`, `{"labels":{"read":"yes"}}`, "invalid argument labels.read"},
		{"map member accepted", `{"properties":{"labels":{"type":"object","additionalProperties":{"type":"boolean"}}}}`, `{"labels":{"read":true}}`, ""},
		{"integer required", `{"properties":{"limit":{"type":"integer","minimum":1}}}`, `{"limit":1.5}`, "invalid argument limit"},
		{"unsafe integer", `{"properties":{"limit":{"type":"integer"}}}`, `{"limit":9007199254740992}`, "invalid argument limit"},
		{"below minimum", `{"properties":{"limit":{"type":"integer","minimum":1}}}`, `{"limit":0}`, "invalid argument limit"},
		{"above maximum", `{"properties":{"limit":{"type":"integer","maximum":3}}}`, `{"limit":4}`, "invalid argument limit"},
		{"integer boundary", `{"properties":{"limit":{"type":"integer","minimum":1,"maximum":3}}}`, `{"limit":3}`, ""},
		{"string required", `{"properties":{"mode":{"type":"string"}}}`, `{"mode":true}`, "invalid argument mode"},
		{"unicode minimum", `{"properties":{"mode":{"type":"string","minLength":2}}}`, `{"mode":"λ"}`, "invalid argument mode"},
		{"unicode maximum", `{"properties":{"mode":{"type":"string","maxLength":1}}}`, `{"mode":"λλ"}`, "invalid argument mode"},
		{"pattern match", `{"properties":{"mode":{"type":"string","pattern":"^[a-z]+$"}}}`, `{"mode":"local"}`, ""},
		{"pattern mismatch", `{"properties":{"mode":{"type":"string","pattern":"^[a-z]+$"}}}`, `{"mode":"LOCAL"}`, "invalid argument mode"},
		{"schema pattern invalid", `{"properties":{"mode":{"type":"string","pattern":"["}}}`, `{"mode":"local"}`, "invalid argument mode"},
		{"wire enum match", `{"properties":{"mode":{"type":"string","enum":["local","nats"]}}}`, `{"mode":"nats"}`, ""},
		{"wire enum mismatch", `{"properties":{"mode":{"type":"string","enum":["local","nats"]}}}`, `{"mode":"slack"}`, "invalid argument mode"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var schema, arguments map[string]any
			if err := json.Unmarshal([]byte(tc.schema), &schema); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.arguments), &arguments); err != nil {
				t.Fatal(err)
			}
			err := validateSchema(schema, arguments)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid request rejected: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSchemaNativeBoundsAndEnums(t *testing.T) {
	if _, ok := numInt(2.5); ok {
		t.Fatal("fractional schema bound was accepted")
	}
	if value, ok := numInt(int64(12)); !ok || value != 12 {
		t.Fatalf("native 64-bit bound = %d, %v", value, ok)
	}
	for _, value := range []int{1, 8} {
		if err := validateValue(intProp(""), int64(value), "count"); err != nil {
			t.Fatalf("boundary %d rejected: %v", value, err)
		}
	}
	const invalid = "invalid argument mode"
	if err := validateValue(needsProp(""), "slack", "mode"); err == nil || err.Error() != invalid {
		t.Fatalf("native enum accepted an unsupported mode: %v", err)
	}
}
