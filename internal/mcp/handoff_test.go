package mcp

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/enroll"
)

func TestOperatorHandoffIsStaticAndReadOnly(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"HOME": dir, "AGENT_BUS_AGENT": "private-local-agent"}
	srv := NewServer(ServerOptions{CWD: dir, Env: env})
	def, ok := srv.Tools.Get("operator_handoff")
	if !ok || def.Annotations["readOnlyHint"] != true {
		t.Fatal("missing read-only operator_handoff")
	}
	for operation, guide := range operatorGuides {
		raw, failed, rpcErr := callToolJSON(t, srv, env, "operator_handoff", map[string]any{"operation": operation})
		var got handoffResult
		got.Executed = true // Check that the response explicitly declares non-execution.
		if rpcErr != nil || failed || json.Unmarshal([]byte(raw), &got) != nil {
			t.Fatalf("%s: %s %+v", operation, raw, rpcErr)
		}
		if got.Executed || got.Operation != operation || got.handoffGuide != guide ||
			!strings.HasPrefix(got.Usage, "agent-bus "+operation) || got.Prerequisite == "" ||
			strings.Contains(raw, env["AGENT_BUS_AGENT"]) {
			t.Fatalf("unexpected handoff for %q: %s", operation, raw)
		}
	}
	for _, args := range []map[string]any{
		{},
		{"operation": "enroll approve --force"},
		{"operation": "enroll approve", "words": "untrusted input"},
		{"operation": "enroll exec", "command": "anything"},
		{"operation": "identity export-binding", "path": dir},
		{"operation": "spi serve", "socket": dir},
	} {
		if _, _, rpcErr := callToolJSON(t, srv, env, "operator_handoff", args); rpcErr == nil {
			t.Errorf("handoff accepted unexpected arguments %+v", args)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("expected no local state, got %v, %v", files, err)
	}
}

func TestEnrollmentRulePreviewOnly(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"HOME": dir}
	srv := NewServer(ServerOptions{CWD: dir, Env: env})
	args := map[string]any{
		"agent": "review-*", "adapters": []any{"nats"},
		"identities": []any{"github:reviewer"}, "role": "reviewer", "expires": "7d",
	}
	for _, identities := range [][]any{{"github:reviewer"}, {"github:reviewer", "github:backup"}} {
		args["identities"] = identities
		raw, failed, rpcErr := callToolJSON(t, srv, env, "enroll_auto_rule_template", args)
		var preview ruleTemplateResult
		preview.Applied = true
		if failed || rpcErr != nil || json.Unmarshal([]byte(raw), &preview) != nil || preview.Applied {
			t.Fatalf("expected inactive rule preview, got %s, %+v", raw, rpcErr)
		}
		if preview.Rule.Agent != "review-*" || preview.Rule.Role != "reviewer" ||
			len(preview.Rule.Identity) != len(identities) || preview.Rule.Identity[0].ID != "reviewer" {
			t.Fatalf("unexpected rule: %+v", preview.Rule)
		}
		var wire struct {
			Rule map[string]any `json:"rule"`
		}
		if err := json.Unmarshal([]byte(raw), &wire); err != nil {
			t.Fatal(err)
		}
		if err := enroll.ValidateRule(wire.Rule, 0, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]any{
		"agent": "*", "adapters": []any{}, "identities": []any{"github:*"},
		"expires": "999d", "apply": true,
	} {
		bad := maps.Clone(args)
		bad[k] = v
		if _, failed, rpcErr := callToolJSON(t, srv, env, "enroll_auto_rule_template", bad); !failed && rpcErr == nil {
			t.Errorf("expected rejection for %s", k)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("preview changed local state: %v, %v", files, err)
	}
}

func TestEnrollmentPauseCannotResume(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	for range 2 {
		raw, failed, rpcErr := callToolJSON(t, srv, env, "enroll_auto_pause", map[string]any{})
		var state pauseEnrollmentResult
		if failed || rpcErr != nil || json.Unmarshal([]byte(raw), &state) != nil || !state.Paused {
			t.Fatalf("expected persisted pause, got %s, %+v", raw, rpcErr)
		}
	}
	if _, _, rpcErr := callToolJSON(t, srv, env, "enroll_auto_pause", map[string]any{"paused": false}); rpcErr == nil {
		t.Fatal("pause tool accepted a resume option")
	}
	if _, failed, rpcErr := callToolJSON(t, srv, env, "operator_handoff", map[string]any{"operation": "enroll auto --resume"}); failed || rpcErr != nil {
		t.Fatalf("resume guidance unavailable: %+v", rpcErr)
	}
	raw, failed, rpcErr := callToolJSON(t, srv, env, "enroll_auto_status", map[string]any{})
	var state pauseEnrollmentResult
	if failed || rpcErr != nil || json.Unmarshal([]byte(raw), &state) != nil || !state.Paused {
		t.Fatalf("approvals resumed unexpectedly: %s, %+v", raw, rpcErr)
	}
}
