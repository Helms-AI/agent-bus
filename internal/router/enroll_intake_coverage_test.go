package router

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestRouterRejectsUnsolicitedNonApproverGrants(t *testing.T) {
	ctx := t.Context()
	makeGrant := func(id, from string) *envelope.Envelope {
		t.Helper()
		env, err := envelope.CreateEnvelope(envelope.CreateInput{
			ID: id, From: from, To: "recipient", Marker: "ENROLL-GRANT", Subject: "Fixture grant",
		})
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	trusted := makeGrant("trusted-grant", "approver")
	unsolicited := makeGrant("unsolicited-grant", "unlisted")
	history := &inboxHistoryFixture{
		Adapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "recipient"}),
		history: []adapters.InboundMessage{{Cursor: "01", Envelope: trusted}, {Cursor: "02", Envelope: unsolicited}},
	}
	router := New(Options{Self: "recipient", State: state.NewFileState(t.TempDir()),
		Routes: []string{"fixture"}, Adapters: map[string]adapters.Adapter{"fixture": history},
		RawConfig: map[string]any{"registry": map[string]any{"approvers": []string{"approver"}}}})
	page, err := router.Receive(ctx, ReceiveFilter{DryRun: true, IncludeHandled: true})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].Envelope.ID != trusted.ID ||
		len(page.Rejected) != 1 || page.Rejected[0].ID != unsolicited.ID || page.Rejected[0].Reason != "not_approver" {
		t.Fatalf("unexpected enrollment policy result: %+v, %v", page, err)
	}
	request := SendRequest{To: "approver", Marker: "ENROLL-GRANT", Subject: "Cannot grant", Enroll: true}
	if _, err := router.Send(ctx, request); !buserr.HasCode(err, "not_approver") {
		t.Fatalf("non-approver could send a grant: %v", err)
	}
}
