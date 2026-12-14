package protocol

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestHistoricalAdmissionAppliesReferencedRulesAfterPolicyChange(t *testing.T) {
	ctx := t.Context()
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: NewMemoryProtocolStore(nil)})
	rt := OpenRuntime(r)
	opts := PublishOptions{Actor: "publisher"}
	first := BuiltinProtocol()
	first.Rules = map[string]RuleSpec{"PROGRESS": {Needs: "ack", Required: []string{"body"}}}
	old, err := r.Publish(ctx, first, opts)
	if err != nil {
		t.Fatal(err)
	}
	message, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "sender", To: "reader", Marker: "PROGRESS", Subject: "Old update", Body: "Progress report", Needs: "ack",
	})
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := rt.Prepare(ctx, message)
	if err != nil {
		t.Fatal(err)
	}
	next := first.Clone()
	next.Rules["PROGRESS"] = RuleSpec{Needs: "answer", Required: []string{"refs"}}
	head, err := r.Publish(ctx, next, opts)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := rt.Accept(ctx, stamped); err != nil || accepted.Revision != old.Revision {
		t.Fatalf("active rule change retroactively rejected an admitted message: %+v, %v", accepted, err)
	}
	noBody := *stamped
	noBody.Body = ""
	if _, err := rt.Accept(ctx, &noBody); !buserr.HasCode(err, "protocol_rule") {
		t.Fatalf("historical validation ignored rule requirements: %v", err)
	}
	if _, err := rt.Prepare(ctx, message); !buserr.HasCode(err, "protocol_rule") {
		t.Fatalf("new admission reused outdated requirements: %v", err)
	}
	unrelated := *stamped
	ref := *stamped.Protocol
	ref.Revision = head.Digest
	unrelated.Protocol = &ref
	if _, err := rt.Accept(ctx, &unrelated); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("historical acceptance trusted an unregistered revision: %v", err)
	}
}
