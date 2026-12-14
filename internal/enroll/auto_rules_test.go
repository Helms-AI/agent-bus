package enroll

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestStandingRuleValidationRejectsInvalidPolicyFields(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		field string
		value any
		want  string
	}{
		{"unknown", true, "unknown key"},
		{"agent", 1, "agent must be"},
		{"agent", "*", "matches every agent"},
		{"identity", nil, "needs an identity"},
		{"identity", "fixture", "identity must be"},
		{"identity", []any{}, "empty list"},
		{"identity", []any{true}, "identity must be"},
		{"identity", map[string]any{"source": "Mixed", "id": "fixture"}, "identity.source"},
		{"identity", map[string]any{"source": "github", "id": " "}, "identity.id is empty"},
		{"identity", map[string]any{"source": "github", "id": "*"}, "identity.id may not contain"},
		{"identity", map[string]any{"source": "github", "id": "two words"}, "identity.id has characters"},
		{"adapters", []string{}, "needs adapters"},
		{"adapters", []string{"two words"}, "adapter names"},
		{"role", 12, "role must be"},
		{"may_send", true, "may_send must be"},
		{"may_send", []string{"bad marker"}, "may_send must be"},
		{"ticket_pattern", strings.Repeat("x", 201), "at most 200"},
		{"ticket_pattern", "[", "not a valid regular expression"},
		{"channel", true, "channel must be"},
		{"channel", []string{}, "channel must be"},
		{"channel", "", "channel must be"},
		{"max_age_s", "30", "whole number"},
		{"max_per_day", 0, "whole number"},
		{"max_total_per_day", 1001, "whole number"},
		{"expires", 7, "must be a date"},
		{"expires", "soon", "must be a date"},
		{"expires", "2030-01-01", "days away"},
	}
	valid := func() map[string]any {
		return map[string]any{
			"agent": "team-*", "identity": map[string]any{"source": "github", "id": "fixture"},
			"adapters": []string{"nats"}, "may_send": []string{"ACK"}, "role": "reviewer",
			"ticket_pattern": "^review", "channel": []string{"engineering"},
			"max_age_s": 300, "max_per_day": 2, "max_total_per_day": 5, "expires": "2026-07-01",
		}
	}
	if err := ValidateRules([]map[string]any{valid()}, now); err != nil {
		t.Fatalf("valid rule rejected: %v", err)
	}
	if err := ValidateRule(nil, 0, now); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("nil policy: %v", err)
	}
	for _, tc := range tests {
		t.Run(tc.field+"/"+tc.want, func(t *testing.T) {
			invalid := valid()
			invalid[tc.field] = tc.value
			err := ValidateRules([]map[string]any{valid(), invalid}, now)
			if !buserr.HasCode(err, "bad_config") || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "auto_approve[1]") {
				t.Fatalf("expected indexed validation error containing %q, got %v", tc.want, err)
			}
		})
	}

	for _, identities := range [][]AuthIdentity{
		{{Source: "github", ID: "first"}},
		{{Source: "github", ID: "first"}, {Source: "github", ID: "second"}},
	} {
		rule, err := RuleTemplate("team-*", identities, []string{"nats"}, "reviewer", "7d", now)
		if err != nil || rule["expires"] != "2026-06-08" || rule["role"] != "reviewer" {
			t.Fatalf("unexpected renewable rule template: %v, %v", rule, err)
		}
	}
	if rule, err := RuleTemplate("*", nil, nil, "", "", now); rule != nil || !buserr.HasCode(err, "bad_config") {
		t.Fatalf("invalid rule template returned a policy: %v, %v", rule, err)
	}
}

func TestAutoStateQuotaRollbackAndAuditTail(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	state := NewAutoState(dir, func() time.Time { return now })
	if rows := state.LastAudit(10); len(rows) != 0 {
		t.Fatalf("new state has audit entries: %v", rows)
	}
	const rule = "fixture"
	first, full := state.Reserve(rule, "first", 1, 1)
	if len(first) != 2 || full != "" || state.UsedToday(rule, "first") != 1 || state.UsedTodayByRule(rule) != 1 {
		t.Fatalf("initial reservation: %v, %q", first, full)
	}
	if slots, full := state.Reserve(rule, "second", 1, 1); len(slots) != 0 || full != "total" ||
		state.UsedToday(rule, "second") != 0 {
		t.Fatalf("rule-wide rejection retained a per-agent slot: %v, %q", slots, full)
	}
	state.Release(first)
	if slots, full := state.Reserve(rule, "second", 1, 1); len(slots) != 2 || full != "" {
		t.Fatalf("released rule did not make room: %v, %q", slots, full)
	}
	now = now.Add(24 * time.Hour)
	if state.UsedToday(rule, "second") != 0 || state.UsedTodayByRule(rule) != 0 {
		t.Fatal("previous day's quota carried over")
	}

	state.Audit(map[string]any{"result": "before"})
	state.Audit(map[string]any{"result": "after"})
	state.LogRelease(map[string]any{"agent": "first"})
	state.Attempt(map[string]any{"agent": "second"})
	if err := os.WriteFile(filepath.Join(dir, "audit.jsonl"), []byte("{\"result\":\"after\"}\ncorrupt\nnull\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rows := state.LastAudit(0); len(rows) != 1 || rows[0]["result"] != "after" {
		t.Fatalf("audit tail accepted corrupt records or lost valid data: %v", rows)
	}
	if rows := state.LastReleases(0); len(rows) != 1 || rows[0]["agent"] != "first" {
		t.Fatalf("release tail: %v", rows)
	}
	if rows := state.RecentAttempts(0); len(rows) != 1 || rows[0]["agent"] != "second" {
		t.Fatalf("attempt tail: %v", rows)
	}
}
