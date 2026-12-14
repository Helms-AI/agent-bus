package spi

import (
	"encoding/json"
	"testing"
)

func TestSPISingletonFailoverPreservesDispatchAndPermissionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, contract, op string
		first              RawWireResponse
		want               WireErrorCode
		secondCalls        int
	}{
		{"read schema mismatch may try another provider", ContractContextProvider, "collect", RawWireResponse{OK: true, Result: json.RawMessage(`{"label":false}`)}, "", 1},
		{"write schema mismatch must not redispatch", ContractAgentMessaging, "send", RawWireResponse{OK: true, Result: json.RawMessage(`{"label":false}`)}, ErrSchemaMismatch, 0},
		{"permission denial must stop selection", ContractContextProvider, "collect", RawWireResponse{Error: &WireError{Code: ErrPermissionDenied}}, ErrPermissionDenied, 0},
		{"unavailable read may try another provider", ContractContextProvider, "collect", RawWireResponse{Error: &WireError{Code: ErrUnavailable}}, "", 1},
		{"no response body is a typed zero", ContractContextProvider, "collect", RawWireResponse{OK: true}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewContainer(ContainerOptions{Env: map[string]string{"HARNESS_SPI_HOME": t.TempDir()}})
			first := &sessionTestDriver{kind: "fixture-first", out: tc.first}
			second := &sessionTestDriver{kind: "fixture-second", out: RawWireResponse{
				OK: true, Provider: "untrusted-label", Result: json.RawMessage(`{"label":"second"}`),
			}}
			c.UseTransport(first)
			c.UseTransport(second)
			plan := ResolutionPlan{Contract: tc.contract, Tier: TierAutoPriority, Selected: []SelectedProvider{
				{Descriptor: ProviderDescriptor{ID: "first", Contract: tc.contract, Transport: first.kind}},
				{Descriptor: ProviderDescriptor{ID: "second", Contract: tc.contract, Transport: second.kind}},
			}}
			got, selected, err := invokeResolved[dispatchFixtureParams, dispatchFixtureResult](
				t.Context(), c, plan, tc.op, dispatchFixtureParams{}, InvokeOptions{},
			)
			if err != nil || first.calls != 1 || second.calls != tc.secondCalls {
				t.Fatalf("unexpected dispatch counts %d/%d, result %+v, error %v", first.calls, second.calls, got, err)
			}
			if tc.want != "" {
				if got.OK || selected != nil || got.Error == nil || got.Error.Code != tc.want {
					t.Fatalf("result %+v, provider %+v, want %s", got, selected, tc.want)
				}
				return
			}
			wantProvider, wantLabel := "first", ""
			if tc.secondCalls != 0 {
				wantProvider, wantLabel = "second", "second"
			}
			if !got.OK || selected == nil || selected.Descriptor.ID != wantProvider || got.Provider != wantProvider || got.Result.Label != wantLabel {
				t.Fatalf("successful provider was not bound to the chosen descriptor: %+v, %+v", got, selected)
			}
		})
	}
}
