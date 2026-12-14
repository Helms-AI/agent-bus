package protocol

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestRuntimeRestoresLoadedRevisionAndRequiresReloadAcrossBarrier(t *testing.T) {
	ctx := t.Context()
	identity := &hmacReceiptID{addr: "runtime-session", agent: "reader", key: bytes.Repeat([]byte{17}, 32)}
	registry := openProtocolFaultRegistry(t, RegistryOptions{Store: NewMemoryProtocolStore(nil), Identity: identity})
	contents := BuiltinProtocol()
	contents.Title = "First revision"
	contents.Routes = []string{"local"}
	first, err := registry.Publish(ctx, contents, PublishOptions{Actor: "publisher"})
	if err != nil {
		t.Fatal(err)
	}
	runtime := OpenRuntime(registry, identity.Address())
	if runtime.Registry() != registry {
		t.Fatal("runtime lost registry")
	}
	if loaded, err := runtime.Reload(ctx); err != nil || loaded.Revision != first.Revision {
		t.Fatalf("initial reload = %+v, %v", loaded, err)
	}
	plain, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "reader", To: "peer", Marker: "PROGRESS", Subject: "Local fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	old, err := runtime.Prepare(ctx, plain)
	if err != nil || old.Protocol == nil || old.Protocol.Revision != first.Revision {
		t.Fatalf("could not prepare first revision: %+v, %v", old, err)
	}
	contents.Title = "Second revision"
	second, err := registry.Publish(ctx, contents, PublishOptions{Actor: "publisher", ExpectedRevision: first.Revision})
	if err != nil {
		t.Fatal(err)
	}
	reopened := OpenRuntime(registry, identity.Address())
	if current, err := reopened.ReadyForWork(ctx); err != nil || current.Revision != second.Revision || reopened.loaded.Revision != first.Revision {
		t.Fatalf("restart lost the barrier's prior loaded revision: %+v, %v", current, err)
	}
	if _, err := reopened.PrecheckRef(ctx); !buserr.HasCode(err, "protocol_context_required") {
		t.Fatalf("stale restarted runtime was allowed to send: %v", err)
	}
	if _, err := OpenRuntime(registry, identity.Address()).PrecheckRef(ctx); !buserr.HasCode(err, "protocol_context_required") {
		t.Fatalf("outbound path did not consult persisted revision: %v", err)
	}
	if accepted, err := reopened.Accept(ctx, old); err != nil || accepted.Revision != first.Revision {
		t.Fatalf("historical receipt path rejected an admitted old message: %+v, %v", accepted, err)
	}
	if _, err := reopened.Admit(ctx, old); !buserr.HasCode(err, "protocol_stale") {
		t.Fatalf("new admission accepted stale reference: %v", err)
	}
	if _, err := reopened.Accept(ctx, plain); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("accepted unstamped message after activation: %v", err)
	}
	bad := *old
	badRef := *old.Protocol
	badRef.Digest = second.Digest
	bad.Protocol = &badRef
	if _, err := reopened.Accept(ctx, &bad); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("accepted mismatched historical digest: %v", err)
	}
	if _, err := reopened.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if ref, err := reopened.PrecheckRef(ctx); err != nil || ref.Revision != second.Revision {
		t.Fatalf("precheck after reload = %+v, %v", ref, err)
	}
	if routes, err := reopened.Routes(ctx); err != nil || !slices.Equal(routes, []string{"local"}) {
		t.Fatalf("active routes = %v, %v", routes, err)
	}
	versions, err := registry.Versions(ctx)
	if err != nil || len(versions) != 3 {
		t.Fatalf("registry history = %+v, %v", versions, err)
	}
	receipts, err := registry.Receipts(ctx)
	if err != nil || len(receipts) != 2 || receipts[0].Data.Status != "loaded" || receipts[1].Data.Revision != second.Revision {
		t.Fatalf("reload receipts were not synced to each exact revision: %+v, %v", receipts, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if err := OpenRuntime(nil).Close(); err != nil {
		t.Fatal(err)
	}
}

func TestProtocolReceiptRejectsMissingOwnerAndSurfacesStoreFailure(t *testing.T) {
	ctx := t.Context()
	fault := errors.New("fixture receipt listing disconnected")
	store := &protocolFaultStore{Store: NewMemoryProtocolStore(nil)}
	registry := openProtocolFaultRegistry(t, RegistryOptions{Store: store})
	genesis, err := registry.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Receipt(ctx, "session", "reader", genesis.Revision, "loaded"); !buserr.HasCode(err, "protocol_receipt") {
		t.Fatalf("unsigned receipt accepted: %v", err)
	}
	identity := &hmacReceiptID{addr: "session", agent: "reader", key: bytes.Repeat([]byte{19}, 32)}
	registry.identity = identity
	for _, test := range []struct{ session, agent, status string }{
		{"", "reader", "loaded"}, {"other", "reader", "delivered"}, {"session", "", "loaded"},
		{"session", "other", "unsupported"}, {"session", "reader", "unknown"},
	} {
		if _, err := registry.Receipt(ctx, test.session, test.agent, genesis.Revision, test.status); !buserr.HasCode(err, "protocol_receipt") {
			t.Errorf("accepted invalid receipt %+v: %v", test, err)
		}
	}
	if _, err := registry.Receipt(ctx, identity.Address(), identity.AgentName(), "missing", "loaded"); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("receipt accepted unverified activation: %v", err)
	}
	if _, err := registry.Receipt(ctx, identity.Address(), identity.AgentName(), genesis.Revision, "unsupported", "fixture detail"); err != nil {
		t.Fatal(err)
	}
	receipts, err := registry.Receipts(ctx)
	if err != nil || len(receipts) != 1 || receipts[0].Data.Detail == nil || *receipts[0].Data.Detail != "fixture detail" {
		t.Fatalf("receipt detail not retained: %+v, %v", receipts, err)
	}
	store.receiptKeysErr = fault
	if _, err := registry.Receipts(ctx); !errors.Is(err, fault) {
		t.Fatalf("receipt list swallowed backend fault: %v", err)
	}
}
