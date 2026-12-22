package identity

import (
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestMailboxPolicyContracts(t *testing.T) {
	candidate := PolicyResolveInput{
		Principal: "fixture", SessionID: "new", Address: "new-address", Alias: "review-agent",
		Active: []SessionData{{ID: "existing", Principal: "fixture", Address: "existing-address", Alias: "review-agent", Mailbox: "existing-mail"}},
	}
	for _, tc := range []struct {
		policy          string
		mailbox         string
		namedJoin       bool
		claims          bool
		needsName       bool
		allowsPrincipal bool
	}{
		{"separate", "new-address", false, false, false, false},
		{"shared", "existing-mail", true, true, false, true},
		{"ask", "new-address", false, false, true, false},
		{"name", "fixture", false, true, false, true},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			policy, err := GetCollisionPolicy(tc.policy)
			if err != nil {
				t.Fatal(err)
			}
			if policy.Name() != tc.policy || policy.RequiresAckClaims() != tc.claims ||
				policy.AllowsNamedJoin() != tc.namedJoin || !policy.AllowsTakeover() ||
				policy.ValidMailbox(candidate.Principal, candidate.Principal) != tc.allowsPrincipal ||
				policy.ValidMailbox("", "") {
				t.Fatalf("policy capability mismatch for %s", tc.policy)
			}
			resolved, err := policy.ResolveCandidate(candidate)
			if err != nil || resolved.Mailbox != tc.mailbox || resolved.NeedsName != tc.needsName ||
				resolved.Address != candidate.Address {
				t.Fatalf("unexpected default resolution: %+v, %v", resolved, err)
			}
			join := candidate
			join.ExplicitJoin = "Review Agent"
			resolved, err = policy.ResolveCandidate(join)
			if tc.namedJoin {
				if err != nil || resolved.Mailbox != "existing-mail" {
					t.Fatalf("named join did not resolve existing alias: %+v, %v", resolved, err)
				}
				join.ExplicitJoin = "missing"
				if _, err := policy.ResolveCandidate(join); !buserr.HasCode(err, "not_found") {
					t.Fatalf("missing shared mailbox: %v", err)
				}
			} else if !buserr.HasCode(err, "shared_forbidden") {
				t.Fatalf("policy did not reject a manual shared mailbox: %v", err)
			}
		})
	}
	standalone := candidate
	standalone.Principal = ""
	standalone.Rename = "Local Review"
	policy, err := GetCollisionPolicy("name")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := policy.ResolveCandidate(standalone)
	if err != nil || resolved.Policy != "separate" || resolved.Mailbox != candidate.Address || resolved.Alias != "local-review" {
		t.Fatalf("anonymous name policy did not stay isolated: %+v, %v", resolved, err)
	}

	standalone = PolicyResolveInput{Principal: "fixture", SessionID: "new", Standalone: true, Existing: &SessionData{Address: "retained", Alias: "original", Legacy: true}}
	policy, err = GetCollisionPolicy()
	if err != nil {
		t.Fatal(err)
	}
	resolved, err = policy.ResolveCandidate(standalone)
	if err != nil || !resolved.Legacy || resolved.Address != "retained" || resolved.Alias != "original" {
		t.Fatalf("legacy isolated session did not retain its own identity: %+v, %v", resolved, err)
	}
	standalone.Active = candidate.Active
	if resolved, err = policy.ResolveCandidate(standalone); err != nil || !resolved.Legacy {
		t.Fatalf("another session moved an assigned mailbox: %+v, %v", resolved, err)
	}
	standalone.Existing = nil
	standalone.Active = []SessionData{{ID: "first", Principal: "fixture", Legacy: true}}
	resolved, err = policy.ResolveCandidate(standalone)
	if err != nil || resolved.Legacy {
		t.Fatalf("colliding standalone sessions entered legacy mode: %+v, %v", resolved, err)
	}
}
