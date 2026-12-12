package spi

type Registration struct {
	OK    bool     `json:"ok"`
	Files []string `json:"files"`
}

type Removal struct {
	OK      bool     `json:"ok"`
	Removed []string `json:"removed"`
}

type ContractStatus struct {
	Tier       ResolutionTier   `json:"tier"`
	Directive  string           `json:"directive"`
	Candidates []CandidateTrace `json:"candidates"`
}

type RegistryStatus struct {
	SPIHome   string                    `json:"spi_home"`
	Contracts map[string]ContractStatus `json:"contracts"`
}

// InspectRegistry reports safe candidate metadata without starting providers.
func InspectRegistry(cwd string, env map[string]string) RegistryStatus {
	container := NewContainer(ContainerOptions{Env: env, WorkspaceRoot: cwd})
	contracts := make(map[string]ContractStatus)
	for _, query := range []struct{ id, versionRange string }{
		{ContractHarnessDiscovery, ContractHarnessDiscoveryRange},
		{ContractVoiceProfile, ContractVoiceProfileRange},
		{ContractAgentMessaging, "^1.0.0"},
		{ContractPolicyGuard, ContractPolicyGuardRange},
		{ContractDLPSanitizer, ContractDLPSanitizerRange},
		{ContractContextProvider, "^1.0.0"},
	} {
		plan := container.ResolveCandidates(query.id, ResolveOptions{ContractRange: query.versionRange})
		contracts[query.id] = ContractStatus{Tier: plan.Tier, Directive: plan.Directive, Candidates: plan.Candidates}
	}
	return RegistryStatus{SPIHome: ResolveSPIHome(env), Contracts: contracts}
}
