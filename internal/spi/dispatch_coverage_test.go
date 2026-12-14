package spi

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type dispatchFixtureParams struct {
	Reject bool
}

func (p dispatchFixtureParams) MarshalJSON() ([]byte, error) {
	if p.Reject {
		return nil, errors.New("fixture parameters cannot be serialized")
	}
	return []byte(`{}`), nil
}

type dispatchFixtureResult struct {
	Label string `json:"label"`
}

func TestCollectionAndPipelineIsolateMalformedStages(t *testing.T) {
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "HOME": t.TempDir()}
	container := NewContainer(ContainerOptions{Env: env, WorkspaceRoot: t.TempDir()})
	type providerFixture struct {
		name string
		data json.RawMessage
	}
	for i, provider := range []providerFixture{
		{"no-operation", json.RawMessage(`{}`)},
		{"malformed", json.RawMessage(`{"collect":{"label":true}}`)},
		{"accepted", json.RawMessage(`{"collect":{"label":"done"}}`)},
		{"lower-priority", json.RawMessage(`{"collect":{"label":"ignored when short circuiting"}}`)},
	} {
		desc := ProviderDescriptor{
			SPIVersion: SPIVersion, Contract: ContractContextProvider, ContractVersion: ContractContextProviderVer,
			ID: provider.name, Name: provider.name, Version: "1.0.0", Priority: 100 - i, Transport: "static", Static: provider.data,
		}
		if _, err := RegisterProvider(desc, env); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	results, err := InvokeCollection[dispatchFixtureParams, dispatchFixtureResult](
		ctx, container, ContractContextProvider, "collect", dispatchFixtureParams{}, InvokeOptions{},
	)
	if err != nil || len(results) != 4 {
		t.Fatalf("collection = %+v, error %v", results, err)
	}
	if results[0].Provider != "no-operation" || results[0].OK || results[0].Error == nil || results[0].Error.Code != ErrUnsupportedOp {
		t.Fatalf("expected isolated operation failure: %+v", results[0])
	}
	if results[1].Provider != "malformed" || results[1].OK || results[1].Error == nil || results[1].Error.Code != ErrSchemaMismatch {
		t.Fatalf("expected isolated schema failure: %+v", results[1])
	}
	if !results[2].OK || results[2].Result.Label != "done" || !results[3].OK {
		t.Fatalf("collection lost valid stages: %+v", results)
	}
	if _, err := InvokeCollection[dispatchFixtureParams, dispatchFixtureResult](
		ctx, nil, ContractContextProvider, "collect", dispatchFixtureParams{}, InvokeOptions{},
	); err == nil {
		t.Fatal("nil container accepted")
	}
	if _, err := InvokeCollection[dispatchFixtureParams, dispatchFixtureResult](
		ctx, container, ContractContextProvider, "collect", dispatchFixtureParams{Reject: true}, InvokeOptions{},
	); err == nil {
		t.Fatal("collection accepted invalid parameters")
	}
	if none, err := InvokeCollection[dispatchFixtureParams, dispatchFixtureResult](
		ctx, container, ContractPolicyGuard, "collect", dispatchFixtureParams{}, InvokeOptions{},
	); err != nil || len(none) != 0 {
		t.Fatalf("unbound collection = %+v, %v", none, err)
	}

	pipeline, err := InvokePipeline(ctx, container, ContractContextProvider, "collect", dispatchFixtureParams{},
		PipelineOptions[dispatchFixtureResult]{
			IgnoreErrorFn: func(wire *WireError) bool { return wire != nil && wire.Code == ErrUnsupportedOp },
			OnStageErrFn: func(provider string, _ *WireError) dispatchFixtureResult {
				return dispatchFixtureResult{Label: provider}
			},
			ShouldStopFn: func(result dispatchFixtureResult) bool { return result.Label == "done" },
		},
	)
	if err != nil || !pipeline.OK || !pipeline.ShortCirc || len(pipeline.Stages) != 3 || pipeline.Final.Label != "done" {
		t.Fatalf("pipeline = %+v, error %v", pipeline, err)
	}
	if pipeline.Stages[1].OK || pipeline.Stages[1].Result.Label != "malformed" || !pipeline.Stages[2].OK {
		t.Fatalf("pipeline used unexpected fault handling: %+v", pipeline.Stages)
	}
	closed, err := InvokePipeline(ctx, container, ContractContextProvider, "collect", dispatchFixtureParams{},
		PipelineOptions[dispatchFixtureResult]{FailClosed: true})
	if err != nil || closed.OK || !closed.ShortCirc || len(closed.Stages) != 1 {
		t.Fatalf("fail-closed pipeline = %+v, %v", closed, err)
	}
	if _, err := InvokePipeline(ctx, nil, ContractContextProvider, "collect", dispatchFixtureParams{},
		PipelineOptions[dispatchFixtureResult]{}); err == nil {
		t.Fatal("nil pipeline container accepted")
	}
	if _, err := InvokePipeline(ctx, container, ContractContextProvider, "collect", dispatchFixtureParams{Reject: true},
		PipelineOptions[dispatchFixtureResult]{}); err == nil {
		t.Fatal("pipeline accepted invalid parameters")
	}
}

func TestSPIRegistryInspectionAndRemovalUseIsolatedHome(t *testing.T) {
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "HOME": t.TempDir()}
	context := BuildContextProviderDescriptor(DescriptorOptions{Command: "fixture", Args: []string{"marker"}})
	policy := BuildPolicyGuardDescriptor(DescriptorOptions{Version: "3.0.0", Command: "fixture", HealthPath: "health"})
	if context.Health == nil || context.Health.Path != "marker" || context.Contract != ContractContextProvider {
		t.Fatalf("bad context descriptor: %+v", context)
	}
	if policy.Health == nil || policy.Health.Path != "health" || policy.Version != "3.0.0" || policy.Contract != ContractPolicyGuard {
		t.Fatalf("bad policy descriptor: %+v", policy)
	}
	for _, desc := range []ProviderDescriptor{context, policy} {
		if _, err := RegisterProvider(desc, env); err != nil {
			t.Fatal(err)
		}
	}
	status := InspectRegistry(t.TempDir(), env)
	if status.SPIHome != env["HARNESS_SPI_HOME"] || len(status.Contracts) != 6 {
		t.Fatalf("unexpected registry: %+v", status)
	}
	if candidates := status.Contracts[ContractPolicyGuard].Candidates; len(candidates) != 1 || candidates[0].ID != policy.ID {
		t.Fatalf("registered policy omitted: %+v", candidates)
	}
	if removed, err := UnregisterProvider(policy.Contract, policy.ID, env); err != nil || !removed {
		t.Fatalf("registered descriptor could not be removed: %v, %v", removed, err)
	}
	if removed, err := UnregisterProvider(policy.Contract, policy.ID, env); err != nil || removed {
		t.Fatalf("repeated removal = %v, %v", removed, err)
	}
	if _, err := UnregisterProvider(policy.Contract, "../outside", env); err == nil {
		t.Fatal("removal accepted a path instead of a provider ID")
	}
	blocked := filepath.Join(ContractProvidersDir(policy.Contract, env), policy.ID+".json")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "sentinel"), []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := UnregisterProvider(policy.Contract, policy.ID, env); err == nil || removed {
		t.Fatalf("removal hid directory error: %v, %v", removed, err)
	}
}
