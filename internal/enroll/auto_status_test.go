package enroll

import (
	"slices"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestAutoStatusSeparatesCoveredUncoveredAndRefusedAgents(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	enroller, _, _, _, _, _ := newTestEnrollerPair(t, func() time.Time { return now })
	registry := enroller.router.RawConfig["registry"].(map[string]any)
	registry["agents"] = map[string]any{
		"owner":       map[string]string{"kind": "person"},
		"team-worker": map[string]string{"kind": "agent"},
		"unmapped":    map[string]string{"kind": "agent"},
	}
	rule := map[string]any{
		"agent": "team-*", "identity": map[string]any{"source": "github", "id": "fixture"},
		"adapters": []string{"chat"}, "expires": "2026-05-30",
	}
	registry["auto_approve"] = []any{rule}
	normalized := NormalizeRule(rule, 0)
	if slots, full := enroller.auto.Reserve(normalized.ID, "team-worker", 1, 1); len(slots) != 2 || full != "" {
		t.Fatalf("fixture could not reserve quota: %v, %q", slots, full)
	}
	for sequence := range 21 {
		enroller.auto.Attempt(map[string]any{"agent": "unmapped", "outcome": "refused", "sequence": sequence})
	}
	enroller.auto.Attempt(map[string]any{"agent": "team-worker", "outcome": "approved"})
	if err := enroller.auto.SetPaused(true); err != nil {
		t.Fatal(err)
	}

	status, err := enroller.AutoStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rules, ok := status["rules"].([]map[string]any)
	if !ok || len(rules) != 1 || rules[0]["used_today"] != 1 || rules[0]["expired"] != true ||
		!slices.Equal(rules[0]["covers_known"].([]string), []string{"team-worker"}) ||
		status["paused"] != true {
		t.Fatalf("unexpected standing policy summary: %v", status)
	}
	uncovered, ok := status["uncovered"].([]map[string]any)
	if !ok || len(uncovered) != 1 || uncovered[0]["agent"] != "unmapped" ||
		!slices.Equal(uncovered[0]["seen_as"].([]string), []string{"recent attempt", "registry"}) {
		t.Fatalf("unexpected uncovered agents: %v", uncovered)
	}
	refusals, ok := status["last_refusals"].([]map[string]any)
	if !ok || len(refusals) != 20 || refusals[0]["sequence"] != float64(1) || refusals[19]["sequence"] != float64(20) {
		t.Fatalf("expected newest twenty refusals: %v", refusals)
	}
	registry["auto_approve"] = []map[string]any{{"agent": "*"}}
	if _, err := enroller.AutoStatus(t.Context()); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("invalid policy in status: %v", err)
	}
}
