package spi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestStateDiscoveryProjectionMergesWorkspaceAndExpandsPaths(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	env := map[string]string{"HOME": home, "HARNESS_SPI_HOME": t.TempDir()}
	config := "~/project-config"
	globalPath := filepath.Join(home, "registry.json")
	wsDir := filepath.Join(home, "projects")
	desc := ProviderDescriptor{
		SPIVersion: SPIVersion, Contract: ContractHarnessDiscovery, ContractVersion: "1.0.0",
		ID: "fixture-registry", Name: "Fixture", Version: "1.0.0", Transport: "state",
		State: &StateTransportConfig{RegistryFile: "~/registry.json", WorkspacesDir: "~/projects"},
	}
	if _, err := RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(globalPath, DiscoveryDetectResult{DetectedIDs: []string{"global"}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(wsDir, workspaceHash(workspace)+".json"), DiscoveryDetectResult{
		DetectedIDs: []string{"global", "workspace"},
		Harnesses: map[string]DiscoveredHarness{
			"workspace": {ConfigDir: &config},
			"no-path":   {},
		},
	}); err != nil {
		t.Fatal(err)
	}
	discovery := NewDiscoveryConsumer(NewContainer(ContainerOptions{Env: env}))
	project, tier, provider := discovery.Detect(t.Context(), "project", &workspace, nil)
	if tier == TierFallback || provider != desc.ID || !slices.Equal(project.DetectedIDs, []string{"global", "workspace"}) {
		t.Fatalf("project resolution = %+v, %s, %s", project, tier, provider)
	}
	if dir := project.Harnesses["workspace"].ConfigDir; dir == nil || *dir != filepath.Join(home, "project-config") {
		t.Fatalf("workspace path was not expanded: %+v", project.Harnesses)
	}
	globalConfig, empty := "~/global-config", ""
	if err := WriteJSONAtomic(globalPath, DiscoveryDetectResult{
		DetectedIDs: []string{"global"},
		Harnesses: map[string]DiscoveredHarness{
			"global": {ConfigDir: &globalConfig}, "empty": {ConfigDir: &empty}, "missing": {},
		},
	}); err != nil {
		t.Fatal(err)
	}
	homes, tier, _ := discovery.ResolveHomes(t.Context(), nil)
	if tier == TierFallback || len(homes) != 1 || homes["global"] != filepath.Join(home, "global-config") {
		t.Fatalf("global path projection = %+v, %s", homes, tier)
	}
	missing := filepath.Join(workspace, "unregistered")
	fallback, _, _ := discovery.Detect(t.Context(), "project", &missing, nil)
	if !slices.Equal(fallback.DetectedIDs, []string{"global"}) {
		t.Fatalf("absent project did not retain global values: %+v", fallback)
	}
}

func TestStateTransportRejectsUnreadableAndStaleFiles(t *testing.T) {
	file := filepath.Join(t.TempDir(), "registry.json")
	desc := ProviderDescriptor{ID: "state-fixture", Contract: ContractHarnessDiscovery, Transport: "hybrid"}
	driver := &StateTransportDriver{}
	check := func(want WireErrorCode, retryable bool) {
		t.Helper()
		got := driver.Invoke(t.Context(), TransportInvokeInput{Descriptor: desc, Op: "detect"})
		if got.OK || got.Error == nil || got.Error.Code != want || got.Error.Retryable != retryable {
			t.Fatalf("state error = %+v, want %s retryable=%v", got, want, retryable)
		}
	}
	check(ErrUnavailable, false)
	desc.Transports = &ProviderTransports{State: &StateTransportConfig{RegistryFile: file, MaxStalenessMs: 10}}
	check(ErrUnavailable, true)
	if err := os.WriteFile(file, []byte("bad-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	desc.Transports.State.MaxStalenessMs = 0
	check(ErrInternal, false)
	if err := WriteJSONAtomic(file, DiscoveryDetectResult{DetectedIDs: []string{"local"}}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, past, past); err != nil {
		t.Fatal(err)
	}
	desc.Transports.State.MaxStalenessMs = 20
	check(ErrUnavailable, true)
	desc.Transport = "state"
	got := driver.Invoke(t.Context(), TransportInvokeInput{Descriptor: desc, Op: "detect"})
	if !got.OK {
		t.Fatalf("pure state transport should still return persisted snapshot: %+v", got)
	}
	desc.Contract = ContractContextProvider
	if err := WriteJSONAtomic(file, map[string]json.RawMessage{"collect": json.RawMessage(`{"label":"value"}`)}); err != nil {
		t.Fatal(err)
	}
	got = driver.Invoke(t.Context(), TransportInvokeInput{Descriptor: desc, Op: "collect"})
	var projected dispatchFixtureResult
	if !got.OK || json.Unmarshal(got.Result, &projected) != nil || projected.Label != "value" || driver.RequiresStrictPermissions() {
		t.Fatalf("operation projection = %+v", got)
	}
	check(ErrUnsupportedOp, false)
}
