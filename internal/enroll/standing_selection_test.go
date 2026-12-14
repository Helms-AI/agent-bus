package enroll

import (
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestStandingSelectionRequiresIdentityTimeAdaptersAndChannel(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	operator := AuthIdentity{Source: "github", ID: "fixture"}
	rule := NormalizeRule(map[string]any{
		"agent": "worker-*",
		"identity": []any{
			map[string]any{"source": "jira", "id": "other"},
			map[string]any{"source": operator.Source, "id": operator.ID},
		},
		"adapters": []string{"chat", "local"}, "channel": "review", "ticket_pattern": "^review",
		"expires": "2026-07-01", "may_send": []string{"ACK"}, "role": "reviewer",
	}, 3)
	past := now.Add(-time.Second).UnixMilli()
	for _, tc := range []struct {
		label, where, want string
		edit               func(*NormalizedRule)
	}{
		{"wrong family", "review", "no_rule", func(r *NormalizedRule) { r.Agent = "other-*" }},
		{"wrong identity source", "review", "identity_mismatch", func(r *NormalizedRule) {
			r.Identities = []AuthIdentity{{Source: "jira", ID: operator.ID}}
		}},
		{"wrong account", "review", "identity_mismatch", func(r *NormalizedRule) {
			r.Identities = []AuthIdentity{{Source: operator.Source, ID: "other"}}
		}},
		{"expired", "review", "rule_expired", func(r *NormalizedRule) { r.ExpiresUnixNano = &past }},
		{"missing adapter", "review", "adapters_not_allowed", func(r *NormalizedRule) { r.Adapters = []string{"chat"} }},
		{"no context", "", "where_not_allowed", func(*NormalizedRule) {}},
		{"wrong channel", "review-other", "where_not_allowed", func(*NormalizedRule) {}},
		{"only channel matches", "general", "where_not_allowed", func(r *NormalizedRule) { r.Channel = []string{"general"} }},
	} {
		t.Run(tc.label, func(t *testing.T) {
			candidate := rule
			tc.edit(&candidate)
			match, err := SelectRule([]NormalizedRule{candidate}, "worker-one", []string{"chat", "local"}, operator, tc.where, now)
			if match != nil || !buserr.HasCode(err, tc.want) {
				t.Fatalf("wrong standing decision: %v, %v", match, err)
			}
		})
	}
	match, err := SelectRule([]NormalizedRule{rule}, "worker-one", []string{"chat"}, operator, "review", now)
	if err != nil || match == nil || match.ID != rule.ID {
		t.Fatalf("exact rule not selected: %v, %v", match, err)
	}
	ambiguous := rule
	ambiguous.Index = 4
	ambiguous.Channel, ambiguous.TicketPattern, ambiguous.ExpiresUnixNano = nil, nil, nil
	match, err = SelectRule([]NormalizedRule{rule, ambiguous}, "worker-one", []string{"chat"}, operator, "review", now)
	if match != nil || !buserr.HasCode(err, "ambiguous_rule") || !strings.Contains(err.Error(), "3, 4") {
		t.Fatalf("overlapping rules selected automatically: %v, %v", match, err)
	}
}
