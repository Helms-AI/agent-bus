package enroll

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type scriptedApprovalAdapter struct {
	adapters.Adapter
	spec     []adapters.CredentialSpec
	issue    *adapters.IssueResult
	issueErr error
	mint     *adapters.IssueResult
	mintErr  error
}

func (a scriptedApprovalAdapter) CredentialSpec() []adapters.CredentialSpec { return a.spec }

func (a scriptedApprovalAdapter) Issue(string, string, func(string) string) (*adapters.IssueResult, error) {
	return a.issue, a.issueErr
}

func (a scriptedApprovalAdapter) Mint(string, string, func(string) string) (*adapters.IssueResult, error) {
	return a.mint, a.mintErr
}

func TestApprovalRejectsInvalidProviderCredentialsBeforePublishing(t *testing.T) {
	approver, requester, _, _, _, _ := newTestEnrollerPair(t, func() time.Time {
		return time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	})
	noPost := false
	request, err := requester.Request(t.Context(), RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost})
	if err != nil {
		t.Fatal(err)
	}
	raw := request["blob"].(string)
	words := request["words"].(string)
	opts := ApproveOptions{RequestBlob: &raw, Post: &noPost, Blob: true}
	variants := []struct {
		name, code string
		update     func(*scriptedApprovalAdapter)
	}{
		{"required credential missing", "credential_missing", func(a *scriptedApprovalAdapter) {}},
		{"unknown credential", "bad_adapter", func(a *scriptedApprovalAdapter) {
			a.mint = &adapters.IssueResult{Credentials: map[string]string{"UNKNOWN": "fixture"}}
		}},
		{"empty credential", "bad_adapter", func(a *scriptedApprovalAdapter) {
			a.mint = &adapters.IssueResult{Credentials: map[string]string{"ROLE_KEY": ""}}
		}},
		{"oversized credential", "bad_adapter", func(a *scriptedApprovalAdapter) {
			a.mint = &adapters.IssueResult{Credentials: map[string]string{"ROLE_KEY": strings.Repeat("x", MaxCredBytes+1)}}
		}},
	}
	spec := []adapters.CredentialSpec{{Name: "ROLE_KEY", Kind: "key", Env: "FIXTURE_ROLE", Scope: "per-agent", Required: true, Description: "A fixture key"}}
	base := approver.router.Adapters["chat"]
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			fake := scriptedApprovalAdapter{Adapter: base, spec: spec}
			tc.update(&fake)
			approver.router.Adapters["chat"] = fake
			given, err := approver.Approve(t.Context(), words, opts)
			if given != nil || !buserr.HasCode(err, tc.code) {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
			if _, err := os.Stat(approver.registryPath); !os.IsNotExist(err) {
				t.Fatalf("failed issuance wrote registry state: %v", err)
			}
		})
	}
	failure := errors.New("fixture provider unavailable")
	for _, fake := range []scriptedApprovalAdapter{
		{Adapter: base, spec: spec, issueErr: failure},
		{Adapter: base, spec: spec, mintErr: failure},
	} {
		approver.router.Adapters["chat"] = fake
		if _, err := approver.Approve(t.Context(), words, opts); !errors.Is(err, failure) {
			t.Fatalf("provider failure was lost: %v", err)
		}
	}
}
