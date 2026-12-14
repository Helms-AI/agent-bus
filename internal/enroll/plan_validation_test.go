package enroll

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestGrantPlanValidationPrecedesJournalAndCredentialWrites(t *testing.T) {
	const credentialField = "credentials"
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	_, requester, _, store, configPath, registryPath := newTestEnrollerPair(t, func() time.Time { return now })
	transaction := filepath.Join(t.TempDir(), "pending.json")
	makePlan := func() (map[string]any, map[string]any, map[string]any) {
		credentials := map[string]any{"API_TOKEN": "fixture-value"}
		adapter := map[string]any{
			"type": "fake", credentialField: credentials, "config": map[string]any{"channel": "fixture"},
		}
		plan := map[string]any{
			"v": 1, "agent": "agent-new", "approver": "owner", "role": "worker",
			"adapters": map[string]any{"chat": adapter},
			"registry": map[string]any{"agents": map[string]any{"agent-new": map[string]any{"may_send": []string{"ACK"}}}},
		}
		return plan, adapter, credentials
	}
	for _, tc := range []struct {
		name string
		edit func(plan, adapter, credentials map[string]any)
	}{
		{"unknown version", func(plan, _, _ map[string]any) { plan["v"] = 0 }},
		{"wrong identity", func(plan, _, _ map[string]any) { plan["agent"] = "other" }},
		{"adapter differs from approved list", func(plan, _, _ map[string]any) { plan["adapters"] = map[string]any{} }},
		{"invalid role", func(plan, _, _ map[string]any) { plan["role"] = "not a role" }},
		{"type missing", func(_, adapter, _ map[string]any) { delete(adapter, "type") }},
		{"credentials not an object", func(_, adapter, _ map[string]any) { adapter["credentials"] = "fixture" }},
		{"required credential omitted", func(_, _, credentials map[string]any) { delete(credentials, "API_TOKEN") }},
		{"unrecognized credential", func(_, _, credentials map[string]any) { credentials["OTHER_VALUE"] = "fixture" }},
		{"credential not a string", func(_, _, credentials map[string]any) { credentials["API_TOKEN"] = false }},
		{"credential too long", func(_, _, credentials map[string]any) { credentials["API_TOKEN"] = strings.Repeat("x", MaxCredBytes+1) }},
		{"registry missing", func(plan, _, _ map[string]any) { delete(plan, "registry") }},
		{"registry has wrong principal", func(plan, _, _ map[string]any) {
			plan["registry"] = map[string]any{"agents": map[string]any{"other": map[string]any{}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, adapter, credentials := makePlan()
			tc.edit(plan, adapter, credentials)
			result, err := requester.applyGrant(t.Context(), plan, "owner", "fixture-grant",
				[]string{"chat"}, "", true, transaction, "fixture-digest")
			if result != nil || !buserr.HasCode(err, "grant_malformed") {
				t.Fatalf("malformed plan reached installation: %v, %v", result, err)
			}
			for _, file := range []string{transaction, configPath, registryPath} {
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Fatalf("malformed plan wrote state: %v", err)
				}
			}
			if _, found, err := store.Get("chat/API_TOKEN"); found || err != nil {
				t.Fatalf("malformed plan wrote a credential: found=%v err=%v", found, err)
			}
		})
	}
}
