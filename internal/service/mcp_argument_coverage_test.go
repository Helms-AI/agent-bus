package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestMCPServiceAndSetupRejectMalformedArgumentsBeforeControl(t *testing.T) {
	type request struct {
		// The existing MCP interface receives JSON-decoded maps. These cases
		// send malformed JSON field values through the production validators.
		Arguments map[string]any `json:"arguments"`
	}
	badFormat := []struct {
		field string
		value json.RawMessage
	}{
		{"profile", json.RawMessage("17")},
		{"root", json.RawMessage("true")},
		{"external_nats", json.RawMessage("[]")},
		{"host", json.RawMessage("{}")},
		{"port", json.RawMessage("12.5")},
		{"port", json.RawMessage("-1")},
		{"port", json.RawMessage("65536")},
		{"namespace", json.RawMessage("[]")},
		{"ca_file", json.RawMessage("{}")},
		{"token_env", json.RawMessage("false")},
		{"user_env", json.RawMessage("42")},
		{"password_env", json.RawMessage("[]")},
		{"creds_file", json.RawMessage("{}")},
		{"no_tls", json.RawMessage(`"false"`)},
	}
	t.Run("shared fields", func(t *testing.T) {
		for _, tc := range badFormat {
			base := `{"arguments":{"action":"start","mode":"service","` + tc.field + `":` + string(tc.value) + `}}`
			var wire request
			if err := json.Unmarshal([]byte(base), &wire); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if result, err := MCPServiceControl(t.Context(), dir, nil, wire.Arguments); result != nil || !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("control input %s=%s was not rejected with field diagnostic: %v (%v)", tc.field, tc.value, result, err)
			}
			if result, err := MCPSetup(t.Context(), dir, nil, wire.Arguments); result != nil || !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("setup input %s=%s was not rejected with field diagnostic: %v (%v)", tc.field, tc.value, result, err)
			}
		}
	})
	for _, tc := range []struct {
		raw, want string
		setup     bool
	}{
		{`{"arguments":{"action":true}}`, "action", false},
		{`{"arguments":{"action":"unrecognized"}}`, "action", false},
		{`{"arguments":{"action":"start","write_profile":1}}`, "write_profile", false},
		{`{"arguments":{"mode":[]}}`, "mode", true},
		{`{"arguments":{"agent":false}}`, "agent", true},
		{`{"arguments":{"wire_codec":{}}}`, "wire_codec", true},
	} {
		var wire request
		if err := json.Unmarshal([]byte(tc.raw), &wire); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if tc.setup {
			if out, err := MCPSetup(t.Context(), dir, nil, wire.Arguments); out != nil || !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("malformed setup field %s = %v (%v)", tc.want, out, err)
			}
		} else if out, err := MCPServiceControl(t.Context(), dir, nil, wire.Arguments); out != nil || !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("malformed control field %s = %v (%v)", tc.want, out, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if out, err := MCPServiceControl(ctx, t.TempDir(), nil, nil); out != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled control request = %v (%v)", out, err)
	}
}
