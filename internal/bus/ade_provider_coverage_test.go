package bus

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/spi"
)

type adeProviderParameters interface {
	spi.PolicyEvaluateNetworkParams | spi.PolicyEvaluateFileWriteParams | spi.PolicyEvaluateCommandParams | spi.DLPScanPayloadParams | spi.DLPRedactPayloadParams
}
type adeProviderResult interface {
	spi.PolicyVerdict | spi.DLPRedactResult | spi.DLPScanResult
}

func adeProviderCall[P adeProviderParameters](t *testing.T, h *MultiContractSPIHandler, contract, op string, params P) spi.RawWireResponse {
	t.Helper()
	encoded, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	req := spi.WireRequestEnvelope{SPI: spi.SPIVersion, ID: "case-" + op, Contract: contract, Op: op, Params: encoded}
	result := h.HandleEnvelope(t.Context(), req)
	if result.ID != req.ID {
		t.Fatalf("mismatched response ID %q for %q", result.ID, op)
	}
	return result
}

func adeProviderDecode[R adeProviderResult](t *testing.T, response spi.RawWireResponse) R {
	t.Helper()
	if !response.OK || response.Error != nil {
		t.Fatalf("provider failed for %s: %v", response.ID, response.Error)
	}
	var result R
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func adeProviderFixture(t *testing.T) *MultiContractSPIHandler {
	t.Helper()
	root := t.TempDir()
	return NewMultiContractSPIHandler(SPIProviderOptions{CWD: root, Env: map[string]string{"HOME": root, "HARNESS_SPI_HOME": filepath.Join(root, "spi")}})
}

func TestADEProviderInvalidParameters(t *testing.T) {
	h := adeProviderFixture(t)
	for _, resp := range []spi.RawWireResponse{
		adeProviderCall(t, h, spi.ContractPolicyGuard, "evaluate-command", spi.PolicyEvaluateCommandParams{Command: "   "}),
		adeProviderCall(t, h, spi.ContractPolicyGuard, "evaluate-network", spi.PolicyEvaluateNetworkParams{}),
		adeProviderCall(t, h, spi.ContractPolicyGuard, "evaluate-file-write", spi.PolicyEvaluateFileWriteParams{}),
		adeProviderCall(t, h, spi.ContractDLPSanitizer, "scan-payload", spi.DLPScanPayloadParams{Payload: json.RawMessage("[]")}),
		adeProviderCall(t, h, spi.ContractDLPSanitizer, "redact-payload", spi.DLPRedactPayloadParams{Payload: json.RawMessage("1")}),
		adeProviderCall(t, h, spi.ContractDLPSanitizer, "redact-payload", spi.DLPRedactPayloadParams{Payload: json.RawMessage("null")}),
	} {
		if resp.OK || resp.Error == nil || resp.Error.Code != spi.ErrInvalidParams {
			t.Fatalf("expected invalid parameters for %s, got %v", resp.ID, resp.Error)
		}
	}
}

func TestADEProviderPolicyDecisions(t *testing.T) {
	h := adeProviderFixture(t)
	verify := func(v spi.PolicyVerdict, want spi.PolicyDecision, rule string) {
		t.Helper()
		if v.Decision != want || !v.FailClosed || v.Provider == nil || *v.Provider != "agent-bus-guard" || v.Reason == nil || *v.Reason == "" || v.RuleID == nil || !strings.HasPrefix(*v.RuleID, "agent-bus-"+rule) {
			t.Fatalf("unexpected policy response for %s: %+v", rule, v)
		}
	}
	verify(evaluateNetworkTarget(" "), spi.PolicyDeny, "invalid-network-target")
	verify(evaluateFileWriteTarget(" "), spi.PolicyDeny, "invalid-file-path")
	network := func(url string, decision spi.PolicyDecision, rule string) {
		t.Helper()
		response := adeProviderCall(t, h, spi.ContractPolicyGuard, "evaluate-network", spi.PolicyEvaluateNetworkParams{URL: url})
		verify(adeProviderDecode[spi.PolicyVerdict](t, response), decision, rule)
	}
	for _, url := range []string{"https://[invalid", "review", "https:///missing"} {
		network(url, spi.PolicyDeny, "invalid-network-target")
	}
	network("https://guest@example.org/docs", spi.PolicyDeny, "url-embedded-credentials")
	query := url.Values{"token": {strings.Repeat("x", 16)}}
	network("https://example.org/docs?"+query.Encode(), spi.PolicyDeny, "dlp-")
	network("http://example.org", spi.PolicyAsk, "plaintext-http")
	for _, url := range []string{"http://localhost", "http://127.0.0.1", "http://[::1]", "https://example.org"} {
		network(url, spi.PolicyAllow, "network-clean")
	}
	files := func(paths []string, decision spi.PolicyDecision, rule string) {
		t.Helper()
		for _, path := range paths {
			response := adeProviderCall(t, h, spi.ContractPolicyGuard, "evaluate-file-write", spi.PolicyEvaluateFileWriteParams{Path: path})
			verify(adeProviderDecode[spi.PolicyVerdict](t, response), decision, rule)
		}
	}
	files([]string{".ssh/config", "project/.ssh/config", ".aws/credentials", "project/.aws/credentials", ".git/hooks/test", "demo/.git/hooks/test", ".git/config", "demo/.git/config"}, spi.PolicyDeny, "sensitive-system-path")
	files([]string{".env.stage", ".npmrc", "file.pem", "demo.KEY", "archive.p12", "cert.pfx"}, spi.PolicyDeny, "secret-file-write")
	files([]string{".mcp.json", "example/settings.json", "settings.local.json"}, spi.PolicyAsk, "harness-config-write")
	files([]string{"example/settings.json.bak"}, spi.PolicyAllow, "file-write-clean")
}

func TestADEProviderFindingCategories(t *testing.T) {
	for name, want := range map[string]dlpRuleDescriptor{
		"nats-nkey-seed": {"private-key", "critical"}, "cloud-account-key": {"cloud-credential", "critical"},
		"enroll-bundle": {"secret-bundle", "critical"}, "llm-api-key": {"api-token", "high"},
		"basic-auth": {"auth-credential", "high"}, "registered-secret": {"credential", "high"}, "new-rule": {"secret", "high"},
	} {
		if got := classifyDLPRule(name); got != want {
			t.Fatal(name, got, want)
		}
	}
	for level, want := range map[string]int{" CRITICAL ": 4, "high": 3, "Medium": 2, "low": 1, "unknown": 3} {
		if got := dlpSeverityRank(level); got != want {
			t.Fatal(level, got, want)
		}
	}
	if maskPreviewString("short") != "***" || maskPreviewString(" abc12345678 ") != "abc***78" {
		t.Fatal("incorrect preview mask")
	}
	for _, name := range []string{"credential-assignment", "nonexistent", "github-token"} {
		if preview := extractRulePreview(name, "demo"); preview == nil || *preview != "***" {
			t.Fatal("unmasked preview", name)
		}
	}
	if value, changed := redactTextValue("example [redacted]", ""); !changed || value != "example [REDACTED]" {
		t.Fatal(value, changed)
	}
}

func TestADEProviderNestedRedaction(t *testing.T) {
	h := adeProviderFixture(t)
	payload := json.RawMessage(fmt.Sprintf(`{"z":{"privateKey":false},"a":[{%q:"sample"},{"privateKey":"[redacted:fixture]"},{"privateKey":null},"plain",17],%q:"[REDACTED]"}`, "private_key", "credentials"))
	result := adeProviderDecode[spi.DLPScanResult](t, adeProviderCall(t, h, spi.ContractDLPSanitizer, "scan-payload", spi.DLPScanPayloadParams{Payload: payload}))
	if result.Clean || !result.FailClosed || result.Decision != spi.PolicyDeny || result.FindingCount != 2 || len(result.Findings) != 2 {
		t.Fatal(result)
	}
	for i, path := range []string{"payload.a[0].private_key", "payload.z.privateKey"} {
		f := result.Findings[i]
		if f.Path == nil || *f.Path != path || f.MatchPreview == nil || *f.MatchPreview != "***" {
			t.Fatal(f)
		}
	}
	redact := func(raw json.RawMessage) spi.DLPRedactResult {
		t.Helper()
		return adeProviderDecode[spi.DLPRedactResult](t, adeProviderCall(t, h, spi.ContractDLPSanitizer, "redact-payload", spi.DLPRedactPayloadParams{Payload: raw, Replacement: "<removed>"}))
	}
	first := redact(payload)
	expected := fmt.Sprintf(`{"a":[{%q:"<removed>"},{"privateKey":"[redacted:fixture]"},{"privateKey":null},"plain",17],%q:"[REDACTED]","z":{"privateKey":"<removed>"}}`, "private_key", "credentials")
	var canonical json.RawMessage
	if err := json.Unmarshal([]byte(expected), &canonical); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(canonical)
	if err != nil || !first.Changed || first.FindingCount != 2 || string(first.RedactedPayload) != string(encoded) {
		t.Fatal(first.Changed, first.FindingCount, string(first.RedactedPayload), err)
	}
	second := redact(first.RedactedPayload)
	if second.Changed || !second.Clean || second.FindingCount != 0 || !slices.Equal(first.RedactedPayload, second.RedactedPayload) {
		t.Fatal("repeat pass changed payload")
	}
}

func TestADEProviderLegacyFieldsAndThreshold(t *testing.T) {
	h := adeProviderFixture(t)
	synthetic := "Bearer " + strings.Repeat("x", 24)
	fields := map[string]string{"z": synthetic, "a": synthetic}
	result := adeProviderDecode[spi.DLPScanResult](t, adeProviderCall(t, h, spi.ContractDLPSanitizer, "scan-payload", spi.DLPScanPayloadParams{Fields: fields, FailOnSeverity: "critical"}))
	if result.Decision != spi.PolicyAsk || result.Clean || result.FindingCount != 2 || len(result.Findings) != 2 || result.Reason == nil {
		t.Fatal(result.Decision, result.FindingCount)
	}
	for i, f := range result.Findings {
		if f.Path == nil || *f.Path != []string{"fields.a", "fields.z"}[i] || f.MatchPreview == nil || *f.MatchPreview != "Bea***xx" {
			t.Fatal("unexpected legacy field diagnostic", i)
		}
	}
	clean := "status text"
	reply := adeProviderDecode[spi.DLPRedactResult](t, adeProviderCall(t, h, spi.ContractDLPSanitizer, "redact-payload", spi.DLPRedactPayloadParams{Text: &clean}))
	if !reply.Clean || reply.Changed || reply.RedactedText == nil || *reply.RedactedText != clean || reply.RedactedPayload != nil {
		t.Fatal(reply)
	}
}

func TestADEProviderRegistryIsolation(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "registry")
	env := map[string]string{"HOME": root, "HARNESS_SPI_HOME": registry, "HARNESS_SPI_NO_REGISTER": "1"}
	if files, err := RegisterDefaultSPIProviders(env, "", nil, ""); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	if _, err := os.Stat(registry); !os.IsNotExist(err) {
		t.Fatal("disabled registry was created")
	}
	delete(env, "HARNESS_SPI_NO_REGISTER")
	files, err := RegisterDefaultSPIProviders(env, "", nil, "")
	if err != nil || len(files) != 4 {
		t.Fatal(files, err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	contracts := []string{spi.ContractAgentMessaging, spi.ContractContextProvider, spi.ContractPolicyGuard, spi.ContractDLPSanitizer}
	for i, path := range files {
		if rel, err := filepath.Rel(registry, path); err != nil || !filepath.IsLocal(rel) {
			t.Fatal("descriptor outside fixture registry")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var desc spi.ProviderDescriptor
		if err := json.Unmarshal(data, &desc); err != nil {
			t.Fatal(err)
		}
		launch := desc.Exec
		if desc.Contract == spi.ContractAgentMessaging {
			if desc.Transport != "hybrid" || desc.Transports == nil || desc.Transports.IPC == nil || !desc.Transports.IPC.SessionBound {
				t.Fatal("missing session-bound IPC")
			}
			launch = desc.Transports.Exec
		}
		if desc.Contract != contracts[i] || launch == nil || launch.Command != exe || !slices.Equal(launch.Args, []string{"spi", "exec"}) {
			t.Fatal("invalid default descriptor", desc.Contract, desc.Transport)
		}
	}
	blocked := filepath.Join(root, "blocked")
	if err := os.WriteFile(blocked, nil, 0600); err != nil {
		t.Fatal(err)
	}
	env["HARNESS_SPI_HOME"] = blocked
	if paths, err := RegisterDefaultSPIProviders(env, exe, nil, exe); err == nil || len(paths) != 0 {
		t.Fatal("unwritable registry reported success", paths, err)
	}
}

func TestADEProviderUnboundIPC(t *testing.T) {
	root := t.TempDir()
	opts := SPIProviderOptions{CWD: root, Env: map[string]string{"HOME": root, "HARNESS_SPI_HOME": root}}
	for _, path := range []string{"", filepath.Join(root, "fixture.sock")} {
		if err := ServeSPIUnixSocket(t.Context(), opts, path); err == nil {
			t.Fatal("unbound server accepted")
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("unexpected socket or state", entries, err)
	}
}
