package spi

import (
	"context"
	"slices"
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

// VoiceProfileSelection binds one profile lookup and its optional audit.
// A built-in profile has no provider that can receive text.
type VoiceProfileSelection struct {
	Profile   VoiceProfileSpec
	Tier      ResolutionTier
	Provider  string
	container *Container
	selected  *SelectedProvider
}

// Check required wire fields before allowing a follow-up call with message
// text. A zero reading grade or false active-voice flag can be intentional.
type voiceProfileWire struct {
	ProfileID           string    `json:"profileId"`
	Name                string    `json:"name"`
	Standard            string    `json:"standard"`
	Version             string    `json:"version,omitempty"`
	Tone                string    `json:"tone"`
	Pace                string    `json:"pace"`
	ReadingGradeTarget  *float64  `json:"readingGradeTarget"`
	MaxSentenceWords    *int      `json:"maxSentenceWords"`
	ActiveVoiceRequired *bool     `json:"activeVoiceRequired"`
	JargonPolicy        string    `json:"jargonPolicy"`
	FormattingRules     []*string `json:"formattingRules"`
	Principles          []*string `json:"principles"`
}

// encoding/json otherwise turns null entries into empty strings.
func profileStrings(items []*string) ([]string, bool) {
	if items == nil {
		return nil, false
	}
	values := make([]string, len(items))
	for i, item := range items {
		if item == nil {
			return nil, false
		}
		values[i] = *item
	}
	return values, true
}

func (p voiceProfileWire) profile() (VoiceProfileSpec, bool) {
	for _, field := range []string{p.ProfileID, p.Name, p.Standard, p.Tone, p.Pace, p.JargonPolicy} {
		if strings.TrimSpace(field) == "" {
			return VoiceProfileSpec{}, false
		}
	}
	rules, validRules := profileStrings(p.FormattingRules)
	principles, validPrinciples := profileStrings(p.Principles)
	if p.ReadingGradeTarget == nil || p.MaxSentenceWords == nil || p.ActiveVoiceRequired == nil || !validRules || !validPrinciples {
		return VoiceProfileSpec{}, false
	}
	return VoiceProfileSpec{
		ProfileID: p.ProfileID, Name: p.Name, Standard: p.Standard, Version: p.Version, Tone: p.Tone, Pace: p.Pace,
		ReadingGradeTarget: *p.ReadingGradeTarget, MaxSentenceWords: *p.MaxSentenceWords,
		ActiveVoiceRequired: *p.ActiveVoiceRequired, JargonPolicy: p.JargonPolicy,
		FormattingRules: rules, Principles: principles,
	}, true
}

// SelectProfile retains the successful descriptor for this check only.
func (v *VoiceProfileConsumer) SelectProfile(ctx context.Context) VoiceProfileSelection {
	fallback := VoiceProfileSelection{Tier: TierFallback, Provider: "builtin"}
	if v == nil || v.container == nil {
		return fallback
	}
	plan := v.container.ResolveCandidates(ContractVoiceProfile, ResolveOptions{
		ContractRange:    ContractVoiceProfileRange,
		RequiredFeatures: []string{"get-profile", "render-directives"},
	})
	res, selected, err := invokeResolved[VoiceProfileGetParams, voiceProfileWire](
		ctx, v.container, plan, "get-profile", VoiceProfileGetParams{}, InvokeOptions{},
	)
	profile, valid := res.Result.profile()
	if err != nil || !res.OK || !valid {
		return fallback
	}
	return VoiceProfileSelection{
		Profile: profile, Tier: res.Tier, Provider: res.Provider,
		container: v.container, selected: selected,
	}
}

// GetProfile queries voice-profile@0.1 get-profile and falls back cleanly if unavailable.
func (v *VoiceProfileConsumer) GetProfile(
	ctx context.Context,
	fallbackFn func() VoiceProfileSpec,
) (VoiceProfileSpec, ResolutionTier, string) {
	selection := v.SelectProfile(ctx)
	if selection.Tier == TierFallback && fallbackFn != nil {
		selection.Profile = fallbackFn()
	}
	return selection.Profile, selection.Tier, selection.Provider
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

// AuditText resolves a profile for a standalone audit. Callers that already
// selected a profile should use VoiceProfileSelection.AuditText directly.
func (v *VoiceProfileConsumer) AuditText(
	ctx context.Context,
	params VoiceAuditTextParams,
) (VoiceAuditResult, ResolutionTier, string, bool) {
	return v.SelectProfile(ctx).AuditText(ctx, params)
}

// A missing verdict is not a rejection. Keep required zero-valued fields
// distinct from absent or null values until the response has been checked.
type voiceAuditMetricsWire struct {
	WordCount             *int     `json:"wordCount"`
	SentenceCount         *int     `json:"sentenceCount"`
	AvgSentenceWords      *float64 `json:"avgSentenceWords"`
	MaxSentenceWordsFound *int     `json:"maxSentenceWordsFound"`
	EstimatedGrade        *float64 `json:"estimatedGrade"`
}

type voiceAuditWire struct {
	ProfileID  string                `json:"profileId"`
	Standard   string                `json:"standard"`
	Score      *float64              `json:"score"`
	Passed     *bool                 `json:"passed"`
	Violations []VoiceAuditViolation `json:"violations"`
	Metrics    voiceAuditMetricsWire `json:"metrics"`
}

func (a voiceAuditWire) result(profileID string) (VoiceAuditResult, bool) {
	m := a.Metrics
	if a.ProfileID != profileID || strings.TrimSpace(a.Standard) == "" || a.Score == nil || a.Passed == nil || a.Violations == nil ||
		m.WordCount == nil || m.SentenceCount == nil || m.AvgSentenceWords == nil || m.MaxSentenceWordsFound == nil || m.EstimatedGrade == nil {
		return VoiceAuditResult{}, false
	}
	for _, v := range a.Violations {
		if v.RuleID == "" || v.Message == "" || (v.Severity != "info" && v.Severity != "warn" && v.Severity != "error") {
			return VoiceAuditResult{}, false
		}
	}
	return VoiceAuditResult{
		ProfileID: a.ProfileID, Standard: a.Standard, Score: *a.Score, Passed: *a.Passed, Violations: a.Violations,
		Metrics: VoiceAuditMetrics{
			WordCount: *m.WordCount, SentenceCount: *m.SentenceCount, AvgSentenceWords: *m.AvgSentenceWords,
			MaxSentenceWordsFound: *m.MaxSentenceWordsFound, EstimatedGrade: *m.EstimatedGrade,
		},
	}, true
}

// AuditText sends text only to the selected provider. Legacy descriptors
// without a feature list do not opt in to receiving message bodies.
func (s VoiceProfileSelection) AuditText(
	ctx context.Context,
	params VoiceAuditTextParams,
) (VoiceAuditResult, ResolutionTier, string, bool) {
	if s.selected == nil || !slices.Contains(s.selected.Descriptor.Features, "audit-text") {
		return VoiceAuditResult{}, TierFallback, "builtin", false
	}
	plan := ResolutionPlan{
		Contract: ContractVoiceProfile, Tier: s.Tier, Selected: []SelectedProvider{*s.selected},
	}
	res, _, err := invokeResolved[VoiceAuditTextParams, voiceAuditWire](
		ctx, s.container, plan, "audit-text", params, InvokeOptions{},
	)
	if err == nil && res.OK {
		if audit, ok := res.Result.result(s.Profile.ProfileID); ok {
			return audit, res.Tier, res.Provider, true
		}
	}
	return VoiceAuditResult{}, TierFallback, "builtin", false
}
