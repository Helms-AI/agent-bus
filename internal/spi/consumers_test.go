package spi

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestDiscoveryConsumerUsesProviderAndNormalizesEmptyResults(t *testing.T) {
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "HOME": t.TempDir()}
	desc := ProviderDescriptor{
		SPIVersion: SPIVersion, Contract: ContractHarnessDiscovery, ContractVersion: "1.0.0",
		ID: "discovery-fixture", Name: "Discovery", Version: "1.0.0",
		Features: []string{"detect", "resolve-homes"}, Transport: "static",
		Static: json.RawMessage(`{"detect":{},"resolve-homes":{"homes":{"fixture":"sandbox"}}}`),
	}
	if _, err := RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	discovery := NewDiscoveryConsumer(NewContainer(ContainerOptions{Env: env}))
	detected, tier, provider := discovery.Detect(t.Context(), "", nil, func() DiscoveryDetectResult {
		t.Fatal("valid provider should satisfy detect")
		return DiscoveryDetectResult{}
	})
	if detected.DetectedIDs == nil || len(detected.DetectedIDs) != 0 || detected.Harnesses == nil || provider != desc.ID || tier == TierFallback {
		t.Fatalf("unexpected detection result: %+v, %s, %s", detected, tier, provider)
	}
	homes, tier, provider := discovery.ResolveHomes(t.Context(), nil)
	if homes["fixture"] != "sandbox" || provider != desc.ID || tier == TierFallback {
		t.Fatalf("unexpected homes: %+v, %s, %s", homes, tier, provider)
	}

	var missing *DiscoveryConsumer
	fallback, tier, provider := missing.Detect(t.Context(), "workspace", nil, func() DiscoveryDetectResult {
		return DiscoveryDetectResult{DetectedIDs: []string{"built-in"}}
	})
	if !slices.Equal(fallback.DetectedIDs, []string{"built-in"}) || fallback.Harnesses == nil || tier != TierFallback || provider != "builtin" {
		t.Fatalf("unexpected detection fallback: %+v, %s, %s", fallback, tier, provider)
	}
	empty, _, _ := missing.Detect(t.Context(), "", nil, nil)
	if empty.DetectedIDs == nil || empty.Harnesses == nil {
		t.Fatalf("empty fallback should contain an empty list and map: %+v", empty)
	}
	homes, tier, provider = missing.ResolveHomes(t.Context(), func() map[string]string { return map[string]string{"local": "workspace"} })
	if homes["local"] != "workspace" || tier != TierFallback || provider != "builtin" {
		t.Fatalf("unexpected homes fallback: %+v, %s, %s", homes, tier, provider)
	}
	homes, _, _ = missing.ResolveHomes(t.Context(), nil)
	if homes == nil || len(homes) != 0 {
		t.Fatalf("expected a usable empty map: %+v", homes)
	}
}

func TestVoiceProfileConsumerBindsAuditsToValidatedProfile(t *testing.T) {
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "HOME": t.TempDir()}
	desc := ProviderDescriptor{
		SPIVersion: SPIVersion, Contract: ContractVoiceProfile, ContractVersion: "0.1.0",
		ID: "voice-fixture", Name: "Voice", Version: "1.0.0",
		Features: []string{"get-profile", "render-directives", "audit-text"}, Transport: "static",
		Static: json.RawMessage(`{
			"get-profile":{"profileId":"plain","name":"Plain","standard":"standard","tone":"direct","pace":"steady","readingGradeTarget":0,"maxSentenceWords":12,"activeVoiceRequired":false,"jargonPolicy":"expand","formattingRules":[],"principles":["clear"]},
			"render-directives":{"systemPrompt":"Use plain phrasing."},
			"audit-text":{"profileId":"plain","standard":"standard","score":0,"passed":false,"violations":[{"ruleId":"word-choice","message":"Use a common word","severity":"warn"}],"metrics":{"wordCount":0,"sentenceCount":0,"avgSentenceWords":0,"maxSentenceWordsFound":0,"estimatedGrade":0}}
		}`),
	}
	container := NewContainer(ContainerOptions{Env: env})
	voice := NewVoiceProfileConsumer(container)
	if _, err := RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	profile, tier, provider := voice.GetProfile(t.Context(), nil)
	if profile.ProfileID != "plain" || profile.ActiveVoiceRequired || profile.ReadingGradeTarget != 0 || provider != desc.ID || tier == TierFallback {
		t.Fatalf("unexpected profile: %+v, %s, %s", profile, tier, provider)
	}
	result, tier, provider := voice.RenderDirectives(t.Context(), VoiceRenderDirectivesParams{}, nil)
	if result.SystemPrompt != "Use plain phrasing." || provider != desc.ID || tier == TierFallback {
		t.Fatalf("unexpected directives: %+v, %s, %s", result, tier, provider)
	}
	audit, tier, provider, ok := voice.AuditText(t.Context(), VoiceAuditTextParams{})
	if !ok || audit.Passed || audit.Score != 0 || len(audit.Violations) != 1 || provider != desc.ID || tier == TierFallback {
		t.Fatalf("unexpected audit: %+v, %s, %s, %v", audit, tier, provider, ok)
	}

	selected := voice.SelectProfile(t.Context())
	selected.Profile.ProfileID = "different"
	if _, _, _, ok := selected.AuditText(t.Context(), VoiceAuditTextParams{}); ok {
		t.Fatal("accepted audit for a different profile")
	}
	desc.Features = []string{"get-profile", "render-directives"}
	if _, err := RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := voice.SelectProfile(t.Context()).AuditText(t.Context(), VoiceAuditTextParams{}); ok {
		t.Fatal("accepted audit when the descriptor did not advertise audit-text")
	}
	desc.Static = json.RawMessage(`{"get-profile":{"profileId":"invalid"},"render-directives":{"systemPrompt":" "}}`)
	if _, err := RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	profile, tier, provider = voice.GetProfile(t.Context(), func() VoiceProfileSpec { return VoiceProfileSpec{ProfileID: "local"} })
	if profile.ProfileID != "local" || provider != "builtin" || tier != TierFallback {
		t.Fatalf("malformed provider did not fall back: %+v, %s, %s", profile, tier, provider)
	}
	result, tier, provider = voice.RenderDirectives(t.Context(), VoiceRenderDirectivesParams{}, func() VoiceDirectivesResult {
		return VoiceDirectivesResult{SystemPrompt: "Local style"}
	})
	if result.SystemPrompt != "Local style" || provider != "builtin" || tier != TierFallback {
		t.Fatalf("blank directives did not fall back: %+v, %s, %s", result, tier, provider)
	}
	var missing *VoiceProfileConsumer
	if _, tier, _, ok := missing.AuditText(t.Context(), VoiceAuditTextParams{}); ok || tier != TierFallback {
		t.Fatal("missing provider must not accept an audit")
	}
	result, tier, _ = missing.RenderDirectives(t.Context(), VoiceRenderDirectivesParams{}, nil)
	if result.SystemPrompt != "" || tier != TierFallback {
		t.Fatalf("missing provider must return empty directives: %+v, %s", result, tier)
	}
}

func TestVoiceWireValidationRejectsNullElementsAndBadViolations(t *testing.T) {
	if _, ok := profileStrings([]*string{nil}); ok {
		t.Fatal("accepted null formatting rule")
	}
	zero, grade, passed := 0, 0.0, false
	wire := voiceAuditWire{
		ProfileID: "profile", Standard: "standard", Score: &grade, Passed: &passed,
		Metrics: voiceAuditMetricsWire{WordCount: &zero, SentenceCount: &zero, AvgSentenceWords: &grade,
			MaxSentenceWordsFound: &zero, EstimatedGrade: &grade},
	}
	for _, violation := range []VoiceAuditViolation{
		{Message: "missing rule", Severity: "warn"},
		{RuleID: "missing-message", Severity: "warn"},
		{RuleID: "bad-severity", Message: "missing severity", Severity: "other"},
	} {
		wire.Violations = []VoiceAuditViolation{violation}
		if _, ok := wire.result("profile"); ok {
			t.Fatalf("accepted malformed violation: %+v", violation)
		}
	}
	wire.Violations = nil
	if _, ok := wire.result("profile"); ok {
		t.Fatal("accepted absent violation list")
	}
}
