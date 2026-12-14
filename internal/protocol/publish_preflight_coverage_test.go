package protocol

import (
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestProtocolPublishPreflightNeverStagesInvalidOrUnsupportedBundle(t *testing.T) {
	ctx := t.Context()
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: NewMemoryProtocolStore(nil)})
	head, err := r.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	invalid := BuiltinProtocol()
	invalid.Schema = 2
	unsupported := BuiltinProtocol()
	unsupported.Capabilities = append(unsupported.Capabilities, "fixture-not-supported")
	for _, tc := range []struct {
		name                       string
		bundle                     *Bundle
		expectedRevision, wantCode string
	}{
		{"invalid schema", invalid, head.Revision, "invalid_protocol"},
		{"unsupported runtime capability", unsupported, head.Revision, "unsupported_protocol"},
		{"stale activation", BuiltinProtocol(), "not-current", "protocol_conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := r.Publish(ctx, tc.bundle, PublishOptions{Actor: "publisher", ExpectedRevision: tc.expectedRevision})
			if out != nil || !buserr.HasCode(err, tc.wantCode) {
				t.Fatalf("publish preflight = %+v, %v, want %s", out, err, tc.wantCode)
			}
			if proof, err := r.StagedProof(ctx); proof != nil || err != nil {
				t.Fatalf("failed preflight wrote a staged activation: %+v, %v", proof, err)
			}
			if current, err := r.Current(ctx); err != nil || current.Revision != head.Revision {
				t.Fatalf("failed preflight changed head: %+v, %v", current, err)
			}
		})
	}
	if _, err := r.Rollback(ctx, "missing", PublishOptions{Actor: "publisher"}); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("rollback accepted unknown historical revision: %v", err)
	}
}
