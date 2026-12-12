package spi

import (
	"context"
	"strings"
)

// DiscoveryConsumer wraps harness-discovery@1 SPI lookup with a fail-open fallback.
type DiscoveryConsumer struct {
	container *Container
}

// NewDiscoveryConsumer creates a DiscoveryConsumer backed by container.
func NewDiscoveryConsumer(container *Container) *DiscoveryConsumer {
	return &DiscoveryConsumer{container: container}
}

// Detect queries harness-discovery@1 SPI providers (honoring bindings.json, HARNESS_SPI_HOME, ^1.0.0)
// and invokes fallbackFn if no eligible SPI provider responds successfully.
func (d *DiscoveryConsumer) Detect(
	ctx context.Context,
	scope string,
	repoRoot *string,
	fallbackFn func() DiscoveryDetectResult,
) (DiscoveryDetectResult, ResolutionTier, string) {
	if scope == "" {
		scope = "global"
	}
	if d != nil && d.container != nil {
		res, err := InvokeSingleton[DiscoveryDetectParams, DiscoveryDetectResult](
			ctx,
			d.container,
			ContractHarnessDiscovery,
			"detect",
			DiscoveryDetectParams{Scope: scope, RepoRoot: repoRoot},
			InvokeOptions{
				ContractRange:    ContractHarnessDiscoveryRange,
				RequiredFeatures: []string{"detect", "resolve-homes"},
			},
		)
		if err == nil && res.OK {
			if res.Result.Harnesses == nil {
				res.Result.Harnesses = map[string]DiscoveredHarness{}
			}
			if res.Result.DetectedIDs == nil {
				res.Result.DetectedIDs = []string{}
			}
			return res.Result, res.Tier, res.Provider
		}
	}
	if fallbackFn != nil {
		fb := fallbackFn()
		if fb.Harnesses == nil {
			fb.Harnesses = map[string]DiscoveredHarness{}
		}
		if fb.DetectedIDs == nil {
			fb.DetectedIDs = []string{}
		}
		return fb, TierFallback, "builtin"
	}
	return DiscoveryDetectResult{
		DetectedIDs: []string{},
		Harnesses:   map[string]DiscoveredHarness{},
	}, TierFallback, "builtin"
}

// ResolveHomes queries harness-discovery@1 resolve-homes with fail-open fallback.
func (d *DiscoveryConsumer) ResolveHomes(
	ctx context.Context,
	fallbackFn func() map[string]string,
) (map[string]string, ResolutionTier, string) {
	if d != nil && d.container != nil {
		res, err := InvokeSingleton[DiscoveryResolveHomesParams, DiscoveryResolveHomesResult](
			ctx,
			d.container,
			ContractHarnessDiscovery,
			"resolve-homes",
			DiscoveryResolveHomesParams{},
			InvokeOptions{
				ContractRange:    ContractHarnessDiscoveryRange,
				RequiredFeatures: []string{"detect", "resolve-homes"},
			},
		)
		if err == nil && res.OK && res.Result.Homes != nil {
			return res.Result.Homes, res.Tier, res.Provider
		}
	}
	if fallbackFn != nil {
		return fallbackFn(), TierFallback, "builtin"
	}
	return map[string]string{}, TierFallback, "builtin"
}

// VoiceProfileConsumer wraps voice-profile@0.1 SPI lookup with a fail-open fallback.
type VoiceProfileConsumer struct {
	container *Container
}

// NewVoiceProfileConsumer creates a VoiceProfileConsumer backed by container.
func NewVoiceProfileConsumer(container *Container) *VoiceProfileConsumer {
	return &VoiceProfileConsumer{container: container}
}

// GetProfile queries voice-profile@0.1 get-profile and falls back cleanly if unavailable.
func (v *VoiceProfileConsumer) GetProfile(
	ctx context.Context,
	fallbackFn func() VoiceProfileSpec,
) (VoiceProfileSpec, ResolutionTier, string) {
	if v != nil && v.container != nil {
		res, err := InvokeSingleton[VoiceProfileGetParams, VoiceProfileSpec](
			ctx,
			v.container,
			ContractVoiceProfile,
			"get-profile",
			VoiceProfileGetParams{},
			InvokeOptions{
				ContractRange:    ContractVoiceProfileRange,
				RequiredFeatures: []string{"get-profile", "render-directives"},
			},
		)
		if err == nil && res.OK && strings.TrimSpace(res.Result.ProfileID) != "" {
			return res.Result, res.Tier, res.Provider
		}
	}
	if fallbackFn != nil {
		return fallbackFn(), TierFallback, "builtin"
	}
	return VoiceProfileSpec{}, TierFallback, "builtin"
}

// RenderDirectives queries voice-profile@0.1 render-directives and falls back cleanly if unavailable.
func (v *VoiceProfileConsumer) RenderDirectives(
	ctx context.Context,
	params VoiceRenderDirectivesParams,
	fallbackFn func() VoiceDirectivesResult,
) (VoiceDirectivesResult, ResolutionTier, string) {
	if v != nil && v.container != nil {
		res, err := InvokeSingleton[VoiceRenderDirectivesParams, VoiceDirectivesResult](
			ctx,
			v.container,
			ContractVoiceProfile,
			"render-directives",
			params,
			InvokeOptions{
				ContractRange:    ContractVoiceProfileRange,
				RequiredFeatures: []string{"get-profile", "render-directives"},
			},
		)
		if err == nil && res.OK && strings.TrimSpace(res.Result.SystemPrompt) != "" {
			return res.Result, res.Tier, res.Provider
		}
	}
	if fallbackFn != nil {
		return fallbackFn(), TierFallback, "builtin"
	}
	return VoiceDirectivesResult{}, TierFallback, "builtin"
}

// AuditText queries voice-profile@0.1 audit-text when advertised by the active provider.
// Returns ok=false when no SPI provider implements audit-text so the caller uses its built-in fallback.
func (v *VoiceProfileConsumer) AuditText(
	ctx context.Context,
	params VoiceAuditTextParams,
) (VoiceAuditResult, ResolutionTier, string, bool) {
	if v == nil || v.container == nil {
		return VoiceAuditResult{}, TierFallback, "builtin", false
	}
	res, err := InvokeSingleton[VoiceAuditTextParams, VoiceAuditResult](
		ctx,
		v.container,
		ContractVoiceProfile,
		"audit-text",
		params,
		InvokeOptions{
			ContractRange:    ContractVoiceProfileRange,
			RequiredFeatures: []string{"get-profile", "render-directives", "audit-text"},
		},
	)
	if err == nil && res.OK {
		return res.Result, res.Tier, res.Provider, true
	}
	return VoiceAuditResult{}, TierFallback, "builtin", false
}
