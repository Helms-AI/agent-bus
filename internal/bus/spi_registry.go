package bus

import "github.com/ryanhelms/agent-bus/internal/spi"

// UnregisterDefaultSPIProviders removes only Agent Bus provider descriptors.
func UnregisterDefaultSPIProviders(env map[string]string) (spi.Removal, error) {
	removed := []string{}
	for _, pair := range []struct{ contract, id string }{
		{spi.ContractAgentMessaging, "agent-bus"},
		{spi.ContractContextProvider, "agent-bus"},
		{spi.ContractPolicyGuard, "agent-bus-guard"},
		{spi.ContractDLPSanitizer, "agent-bus-dlp"},
	} {
		ok, err := spi.UnregisterProvider(pair.contract, pair.id, env)
		if err != nil {
			return spi.Removal{}, err
		}
		if ok {
			removed = append(removed, pair.contract+"/"+pair.id)
		}
	}

	return spi.Removal{OK: true, Removed: removed}, nil
}
