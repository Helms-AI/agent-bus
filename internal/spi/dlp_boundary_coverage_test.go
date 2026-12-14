package spi

import (
	"context"
	"encoding/json"
	"testing"
)

func TestDLPProviderOverrideAndCancelledFailOpenScanner(t *testing.T) {
	f := newDLPFixture(t)
	f.stage(t, "scanner", RawWireResponse{Error: &WireError{Code: ErrUnavailable}})
	f.bind(t, ContractBinding{FailMode: "fail-open"})
	binding := ContractBindEnvVar(ContractDLPSanitizer)
	fields := map[string]string{"body": "Fixture text"}
	for _, directive := range []string{"builtin", "disabled"} {
		f.env[binding] = directive
		if verdict, ok := f.consumer.ScanPayload(t.Context(), fields); ok || verdict.Decision != "" || len(f.driver.called) != 0 {
			t.Fatalf("directive %q unexpectedly dispatched a plugin scan: %+v, %t", directive, verdict, ok)
		}
	}
	f.env[binding] = "missing"
	if verdict, ok := f.consumer.ScanPayload(t.Context(), fields); !ok || verdict.Decision != PolicyDeny ||
		len(verdict.Findings) != 1 || verdict.Findings[0].RuleID != "DLP_REQUIRED_PROVIDER_MISSING" {
		t.Fatalf("missing explicit scanner did not fail closed: %+v, %t", verdict, ok)
	}
	delete(f.env, binding)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if verdict, ok := f.consumer.ScanPayload(cancelled, fields); !ok || verdict.Decision != PolicyDeny ||
		len(verdict.Findings) != 1 || verdict.Findings[0].RuleID != "DLP_STAGE_UNAVAILABLE" {
		t.Fatalf("cancelled scan incorrectly fell open: %+v, %t", verdict, ok)
	}
	f.driver.responses["scanner"] = RawWireResponse{OK: true, Result: json.RawMessage(
		`{"decision":"ask","clean":false,"findings":[{"ruleId":"review","category":"fixture","severity":"medium"}],"findingCount":1}`,
	)}
	if verdict, ok := f.consumer.ScanPayload(t.Context(), fields); !ok || verdict.Decision != PolicyAsk ||
		verdict.Clean || verdict.FindingCount != 1 {
		t.Fatalf("valid typed finding changed at the SPI boundary: %+v, %t", verdict, ok)
	}
	var optional *PolicyGuardConsumer
	if _, ok := optional.ScanPayload(t.Context(), fields); ok {
		t.Fatal("missing scanner reported a verdict")
	}
}
