package enroll

import (
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestStandingApprovalMatchesEveryPolicyConstraint(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	identity := AuthIdentity{Source: "github", ID: "fixture"}
	ticket := "^review"
	expired := now.Add(-time.Millisecond).UnixMilli()
	valid := NormalizedRule{
		Index: 3, ID: "fixture", Agent: "worker-*", Identities: []AuthIdentity{identity},
		Adapters: []string{"nats", "local"}, TicketPattern: &ticket, Channel: []string{"review-team"},
	}
	for _, tc := range []struct {
		label  string
		edit   func(*NormalizedRule)
		where  string
		wanted string
	}{
		{"agent outside family", func(r *NormalizedRule) { r.Agent = "other-*" }, "review-team", "no_rule"},
		{"identity source mismatch", func(r *NormalizedRule) { r.Identities = []AuthIdentity{{Source: "jira", ID: identity.ID}} }, "review-team", "identity_mismatch"},
		{"identity subject mismatch", func(r *NormalizedRule) { r.Identities = []AuthIdentity{{Source: identity.Source, ID: "other"}} }, "review-team", "identity_mismatch"},
		{"expired rule", func(r *NormalizedRule) { r.ExpiresUnixNano = &expired }, "review-team", "rule_expired"},
		{"not all requested adapters allowed", func(r *NormalizedRule) { r.Adapters = []string{"nats"} }, "review-team", "adapters_not_allowed"},
		{"missing context", func(*NormalizedRule) {}, "", "where_not_allowed"},
		{"only ticket pattern matches", func(*NormalizedRule) {}, "review-other", "where_not_allowed"},
		{"only channel matches", func(r *NormalizedRule) { r.Channel = []string{"general"} }, "general", "where_not_allowed"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			rule := valid
			tc.edit(&rule)
			decision, err := SelectRule([]NormalizedRule{rule}, "worker-one", []string{"nats", "local"}, identity, tc.where, now)
			if decision != nil || !buserr.HasCode(err, tc.wanted) {
				t.Fatalf("expected %s, got %v, %v", tc.wanted, decision, err)
			}
		})
	}
	boundary := now.UnixMilli()
	valid.ExpiresUnixNano = &boundary
	decision, err := SelectRule([]NormalizedRule{valid}, "worker-one", []string{"nats"}, identity, "review-team", now)
	if err != nil || decision == nil || decision.ID != valid.ID {
		t.Fatalf("matched policy rejected at its last valid instant: %v, %v", decision, err)
	}
	second := valid
	second.Index = 4
	second.TicketPattern = nil
	second.Channel = nil
	ambiguous, err := SelectRule([]NormalizedRule{valid, second}, "worker-one", []string{"nats"}, identity, "review-team", now)
	if ambiguous != nil || !buserr.HasCode(err, "ambiguous_rule") || !strings.Contains(err.Error(), "3, 4") {
		t.Fatalf("overlapping policies selected automatically: %v, %v", ambiguous, err)
	}
}
