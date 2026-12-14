package spi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolveCandidatesExplainsRejectionsAndBindingPrecedence(t *testing.T) {
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "HOME": t.TempDir()}
	root := t.TempDir()
	contract := ContractHarnessDiscovery
	c := NewContainer(ContainerOptions{Env: env, WorkspaceRoot: root})
	enabled := false
	for _, fixture := range []struct {
		id, version string
		features    []string
		enabled     *bool
	}{
		{"alpha", "1.2.0", []string{"detect"}, nil},
		{"beta", "1.2.0", nil, nil},
		{"gamma", "1.2.0", []string{"detect"}, nil},
		{"defaulted", "", nil, nil},
		{"old", "1.0.1", nil, nil},
		{"wrong-epoch", "2.0.0", nil, nil},
		{"disabled", "1.2.0", nil, &enabled},
		{"bound-off", "1.2.0", nil, nil},
		{"missing-feature", "1.2.0", []string{"resolve-homes"}, nil},
	} {
		desc := ProviderDescriptor{
			SPIVersion: SPIVersion, Contract: contract, ContractVersion: fixture.version, Version: "1.0.0",
			ID: fixture.id, Name: fixture.id, Features: fixture.features, Enabled: fixture.enabled,
			Transport: "static", Static: json.RawMessage(`{"detect":{}}`),
		}
		// Keep the intentionally incompatible descriptor in the registry as an installed artifact.
		path := filepath.Join(ContractProvidersDir(contract, env), fixture.id+".json")
		if err := WriteJSONAtomic(path, desc); err != nil {
			t.Fatal(err)
		}
	}
	registry := ContractProvidersDir(contract, env)
	if err := os.WriteFile(filepath.Join(registry, "bad.json"), []byte("{invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(registry, "ignored.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	bindUser := func(binding ContractBinding) {
		t.Helper()
		if err := WriteJSONAtomic(BindingsPath(env), BindingsFile{Contracts: map[string]ContractBinding{contract: binding}}); err != nil {
			t.Fatal(err)
		}
	}
	bindWorkspace := func(binding ContractBinding) {
		t.Helper()
		if err := WriteJSONAtomic(filepath.Join(root, ".harness-spi.json"),
			WorkspaceBindingsFile{Bindings: map[string]ContractBinding{contract: binding}}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(plan ResolutionPlan, tier ResolutionTier, directive string, ids ...string) {
		t.Helper()
		var got []string
		for _, provider := range plan.Selected {
			got = append(got, provider.Descriptor.ID)
		}
		if !slices.Equal(got, ids) || plan.Tier != tier || plan.Directive != directive {
			t.Fatalf("resolution selected %v, %s %q; want %v, %s %q", got, plan.Tier, plan.Directive, ids, tier, directive)
		}
	}
	bindUser(ContractBinding{Order: []string{"beta", "gamma"}, Disabled: []string{"bound-off"}})
	opts := ResolveOptions{ContractRange: ">=1.1.0 <2.0.0", RequiredFeatures: []string{"detect"}}
	plan := c.ResolveCandidates(contract, opts)
	expect(plan, TierUserBinding, "ordered", "beta", "gamma", "alpha")
	gotReasons := make(map[string]string)
	for _, candidate := range plan.Candidates {
		gotReasons[candidate.ID] = candidate.Reason
	}
	for id, reason := range map[string]string{
		"old": "version-mismatch", "defaulted": "version-mismatch", "disabled": "disabled-in-descriptor",
		"bound-off": "disabled-by-binding", "wrong-epoch": "invalid-contract-version", "missing-feature": "missing-feature",
	} {
		if gotReasons[id] != reason {
			t.Errorf("candidate %s reason %q, want %q", id, gotReasons[id], reason)
		}
	}
	bindWorkspace(ContractBinding{Order: []string{"gamma", "alpha"}, Disabled: []string{"beta"}})
	expect(c.ResolveCandidates(contract, opts), TierWorkspace, "ordered", "gamma", "alpha")
	bindWorkspace(ContractBinding{Preferred: []string{"absent", "gamma"}})
	expect(c.ResolveCandidates(contract, opts), TierWorkspace, "gamma", "gamma")
	bindWorkspace(ContractBinding{Provider: "gamma"})
	expect(c.ResolveCandidates(contract, opts), TierWorkspace, "gamma", "gamma")
	envKey := ContractBindEnvVar(contract)
	env[envKey] = "alpha"
	expect(c.ResolveCandidates(contract, opts), TierEnv, "alpha", "alpha")
	env[envKey] = "disabled"
	expect(c.ResolveCandidates(contract, opts), TierEnv, "disabled")
	delete(env, envKey)
	bindWorkspace(ContractBinding{Provider: "builtin"})
	expect(c.ResolveCandidates(contract, opts), TierWorkspace, "builtin")
	bindWorkspace(ContractBinding{})
	bindUser(ContractBinding{Provider: "builtin"})
	expect(c.ResolveCandidates(contract, opts), TierUserBinding, "builtin")
	bindUser(ContractBinding{Preferred: []string{"absent", "beta"}})
	expect(c.ResolveCandidates(contract, opts), TierUserBinding, "beta", "beta")
	expect(c.ResolveCandidates("bad contract", opts), TierFallback, "invalid-contract")
	expect(c.ResolveCandidates(contract, ResolveOptions{ContractRange: ">9.0.0"}), TierFallback, "no-eligible-providers")
}
