package spi

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestStaticDiscoveryDerivesHomesOnlyFromUsableConfigPaths(t *testing.T) {
	home := t.TempDir()
	driver := &StaticTransportDriver{}
	desc := ProviderDescriptor{ID: "portable-fixture", Contract: ContractHarnessDiscovery, Transport: "hybrid"}
	input := TransportInvokeInput{Descriptor: desc, Op: "resolve-homes", Env: map[string]string{"HOME": home}}
	if out := driver.Invoke(t.Context(), input); out.OK || out.Error == nil || out.Error.Code != ErrUnavailable {
		t.Fatalf("unconfigured transport = %+v", out)
	}
	desc.Transports = &ProviderTransports{Static: json.RawMessage(`{
		"detect":{"harnesses":{"portable":{"configDir":"~/config"},"blank":{"configDir":""},"unspecified":{}}}
	}`)}
	input.Descriptor = desc
	out := driver.Invoke(t.Context(), input)
	var homes DiscoveryResolveHomesResult
	if !out.OK || json.Unmarshal(out.Result, &homes) != nil || len(homes.Homes) != 1 ||
		homes.Homes["portable"] != filepath.Join(home, "config") {
		t.Fatalf("derived homes = %+v from %+v", homes, out)
	}
	input.Op = "unsupported"
	if out := driver.Invoke(t.Context(), input); out.OK || out.Error == nil || out.Error.Code != ErrUnsupportedOp {
		t.Fatalf("unsupported operation = %+v", out)
	}
	input.Op = "resolve-homes"
	input.Descriptor.Static = json.RawMessage(`{"detect":false}`)
	if out := driver.Invoke(t.Context(), input); out.OK || out.Error == nil || out.Error.Code != ErrUnsupportedOp {
		t.Fatalf("malformed static detection = %+v", out)
	}
	input.Descriptor.Static = json.RawMessage(`false`)
	if out := driver.Invoke(t.Context(), input); out.OK || out.Error == nil || out.Error.Code != ErrSchemaMismatch {
		t.Fatalf("malformed static configuration = %+v", out)
	}
}

func TestPublicScanPayloadDoesNotSkipInstalledScanner(t *testing.T) {
	f := newDLPFixture(t)
	f.stage(t, "unavailable", RawWireResponse{Error: &WireError{Code: ErrTimeout}})
	f.bind(t, ContractBinding{Provider: "unavailable"})
	verdict, ok := f.consumer.ScanPayload(t.Context(), map[string]string{"body": "Fixture payload"})
	if !ok || verdict.Decision != PolicyDeny || len(verdict.Findings) != 1 || verdict.Findings[0].RuleID != "DLP_STAGE_UNAVAILABLE" || len(f.driver.called) != 1 ||
		f.driver.called[0] != "unavailable" {
		t.Fatalf("public scan ignored configured provider: %+v, %v, %v", verdict, ok, f.driver.called)
	}
}
