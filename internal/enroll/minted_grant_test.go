package enroll

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestMintedGrantTracksAndRevokesOnlyTheIssuedAgentCredential(t *testing.T) {
	approver, requester, _, requesterStore, _, _ := newTestEnrollerPair(t, func() time.Time {
		return time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	})
	provider := scriptedApprovalAdapter{
		Adapter: approver.router.Adapters["chat"],
		spec: []adapters.CredentialSpec{
			{Name: "ROLE_KEY", Kind: "key", Env: "FIXTURE_ROLE", Scope: "per-agent", Required: true, Description: "Fixture key"},
		},
		issue: &adapters.IssueResult{Config: map[string]any{"channel": "fixture-room"}},
		mint:  &adapters.IssueResult{Credentials: map[string]string{"ROLE_KEY": "agent-new"}},
	}
	approver.router.Adapters["chat"] = provider
	makeRequester := requester.adapterFactory
	requester.adapterFactory = func(name, kind, agent string) (adapters.Adapter, error) {
		original, err := makeRequester(name, kind, agent)
		if err != nil {
			return nil, err
		}
		return scriptedApprovalAdapter{Adapter: original, spec: provider.spec}, nil
	}
	post := false
	ctx := t.Context()
	request, err := requester.Request(ctx, RequestOptions{To: "owner", Post: &post})
	if err != nil {
		t.Fatal(err)
	}
	raw := request["blob"].(string)
	result, err := approver.Approve(ctx, request["words"].(string), ApproveOptions{
		RequestBlob: &raw, Blob: true, Post: &post, MaySend: []string{"ACK"}, Role: "reviewer",
	})
	if err != nil {
		t.Fatal(err)
	}
	issued := result["adapters"].(map[string]map[string]any)["chat"]
	if got := issued["minted"]; !reflect.DeepEqual(got, []string{"ROLE_KEY"}) {
		t.Fatalf("unexpected minted credential names: %v", got)
	}
	grant := result["blob"].(string)
	accepted, err := requester.Accept(ctx, AcceptOptions{Blob: &grant})
	if err != nil || accepted["agent"] != "agent-new" {
		t.Fatalf("minted grant was not applied: %v", err)
	}
	if value, found, err := requesterStore.Get("chat/ROLE_KEY"); err != nil || !found || value != "agent-new" {
		t.Fatalf("issued fixture login did not land in private store: found=%t, %v", found, err)
	}
	revoke, err := approver.Revoke("agent-new")
	if err != nil {
		t.Fatal(err)
	}
	guidance := revoke["adapters"].(map[string]any)["chat"].(map[string]any)["notes"].([]string)
	if len(guidance) == 0 || !strings.Contains(strings.Join(guidance, "\n"), "ROLE_KEY") {
		t.Fatalf("provider revocation guidance omitted minted credential names: %v", guidance)
	}
	if _, err := approver.Revoke("agent-new"); !buserr.HasCode(err, "unknown_agent") {
		t.Fatalf("agent remained eligible after revocation: %v", err)
	}
}
