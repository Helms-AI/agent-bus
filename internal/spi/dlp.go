package spi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

// PolicyGuardConsumer applies the built-in scanner and the configured DLP stages.
type PolicyGuardConsumer struct {
	container *Container
}

func NewPolicyGuardConsumer(container *Container) *PolicyGuardConsumer {
	return &PolicyGuardConsumer{container: container}
}

// MessageFields is the common egress boundary for the router and the authority.
type MessageFields struct {
	Subject string
	Body    string
	Refs    []string
}

// AdmissionFailure is the typed detail on an AdmitMessage error.
type AdmissionFailure struct {
	Rule string `json:"rule"`
}

// AdmitMessage blocks a message that contains a finding or could not be scanned.
// Both fail closed. Only the first is a secret_detected; a scanner that did not
// answer is a retryable dlp_unavailable.
func (p *PolicyGuardConsumer) AdmitMessage(ctx context.Context, msg MessageFields) error {
	rule, failure := p.inspectMessage(ctx, msg)
	switch {
	case rule == "":
		return nil
	case failure != "":
		return buserr.New("dlp_unavailable", "message not sent: the secret scan did not finish ("+rule+", "+failure+"). Retry when the scanner is available", AdmissionFailure{Rule: rule})
	default:
		return buserr.New("secret_detected", "message blocked: secret pattern "+rule, AdmissionFailure{Rule: rule})
	}
}

// MatchMessage returns the first blocking rule. Discarding the preview, message
// and payload avoids including provider diagnostics in the public bus trace.
func (p *PolicyGuardConsumer) MatchMessage(ctx context.Context, msg MessageFields) string {
	rule, _ := p.inspectMessage(ctx, msg)
	return rule
}

func (p *PolicyGuardConsumer) inspectMessage(ctx context.Context, msg MessageFields) (rule, failure string) {
	fields := map[string]string{"subject": msg.Subject, "body": msg.Body, "refs": strings.Join(msg.Refs, " ")}
	if hits := secrets.ScanStringFields(fields); len(hits) != 0 {
		return hits[0].Rule, ""
	}
	// Keep the original per-reference checks as well as the provider's joined representation.
	if len(msg.Refs) > 1 {
		for _, ref := range msg.Refs {
			if hits := secrets.Scan(ref); len(hits) != 0 {
				return hits[0], ""
			}
		}
	}
	if verdict, handled := p.scanPayload(ctx, fields, true); handled && verdict.Decision == PolicyDeny {
		if len(verdict.Findings) > 0 && safeRuleID.MatchString(verdict.Findings[0].RuleID) {
			return verdict.Findings[0].RuleID, verdict.failure
		}
		return "DLP_DENIED", verdict.failure
	}
	return "", ""
}

var safeRuleID = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,96}$`)

// isLocalDLP matches only our own native registration. An unrelated provider
// using the same ID or a different binary must still execute its policy.
func isLocalDLP(sp SelectedProvider) bool {
	d := sp.Descriptor
	if d.ID != "agent-bus-dlp" || d.Transport != "exec" || d.Exec == nil ||
		len(d.Exec.Env) != 0 || !slices.Equal(d.Exec.Args, []string{"spi", "exec"}) || !filepath.IsAbs(d.Exec.Command) {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	current, err := os.Stat(exe)
	if err != nil {
		return false
	}
	target, err := os.Stat(d.Exec.Command)
	return err == nil && os.SameFile(current, target)
}

// ScanPayload consults the configured DLP stages without assuming a previous local scan.
func (p *PolicyGuardConsumer) ScanPayload(ctx context.Context, fields map[string]string) (DLPScanResult, bool) {
	return p.scanPayload(ctx, fields, false)
}

func (p *PolicyGuardConsumer) scanPayload(ctx context.Context, fields map[string]string, localChecked bool) (DLPScanResult, bool) {
	if p == nil || p.container == nil {
		return DLPScanResult{}, false
	}
	plan := p.container.ResolveCandidates(ContractDLPSanitizer, ResolveOptions{ContractRange: ContractDLPSanitizerRange})
	// DLP is optional by default. A named provider must not silently resolve to
	// another scanner, and only the user's own binding may relax error handling.
	binding := plan.userBinding
	pin := strings.TrimSpace(p.container.env[ContractBindEnvVar(ContractDLPSanitizer)])
	if pin == "" {
		pin = binding.Provider
	}
	if pin == "builtin" || pin == "disabled" {
		return DLPScanResult{}, false
	}
	named := pin != "" && pin != "auto"
	if named && (len(plan.Selected) != 1 || plan.Selected[0].Descriptor.ID != pin) {
		return stageDenied("DLP_REQUIRED_PROVIDER_MISSING"), true
	}
	if len(plan.Selected) == 0 {
		if binding.FailMode == "fail-closed" {
			return stageDenied("DLP_REQUIRED_PROVIDER_MISSING"), true
		}
		return DLPScanResult{}, false
	}
	if localChecked {
		plan.Selected = slices.DeleteFunc(plan.Selected, isLocalDLP)
		if len(plan.Selected) == 0 {
			return DLPScanResult{}, false
		}
	}
	optional := !named && binding.FailMode == "fail-open" && CheckDescriptorPermissions(BindingsPath(p.container.env)).OK
	rawPayload, err := json.Marshal(fields)
	if err != nil {
		return stageDenied("DLP_MARSHAL_ERROR"), true
	}
	channel := "agent-bus"
	res, err := invokeResolvedPipeline(ctx, p.container, plan, "scan-payload", DLPScanPayloadParams{
		Payload: rawPayload, Direction: "egress", Channel: &channel, FailOnSeverity: "high",
	}, PipelineOptions[DLPScanResult]{
		FailClosed:     true,
		DecodeResultFn: decodeVerdict,
		IgnoreErrorFn: func(e *WireError) bool {
			return optional && ctx.Err() == nil && e != nil && (e.Code == ErrUnavailable || e.Code == ErrTimeout)
		},
		ShouldStopFn: func(r DLPScanResult) bool { return r.Decision == PolicyDeny },
		OnStageErrFn: func(provider string, err *WireError) DLPScanResult {
			rule, code := "DLP_STAGE_UNAVAILABLE", ErrUnavailable
			if err != nil {
				code = err.Code
				if err.Code == ErrSchemaMismatch {
					rule = "DLP_INVALID_VERDICT"
				}
			}
			denied := stageDenied(rule)
			// Name the stage and its code. The provider's own text stays private.
			if safeRuleID.MatchString(provider) && safeRuleID.MatchString(string(code)) {
				denied.failure = "provider " + provider + ": " + string(code)
			}
			return denied
		},
	})
	if err != nil {
		return stageDenied("DLP_PIPELINE_ERROR"), true
	}
	return res.Final, res.Final.Decision != ""
}

func stageDenied(rule string) DLPScanResult {
	return DLPScanResult{
		Decision: PolicyDeny, FailClosed: true, FindingCount: 1,
		Findings: []DLPFinding{{RuleID: rule, Category: "security", Severity: "critical"}},
		failure:  "scanner unavailable",
	}
}

// Decode mandatory members explicitly. JSON null and absent values otherwise
// turn into Go zero values and could be mistaken for a clean payload.
func decodeVerdict(raw json.RawMessage) (DLPScanResult, error) {
	type wireVerdict struct {
		DLPScanResult
		Clean *bool `json:"clean"`
		Count *int  `json:"findingCount"`
	}
	var wire wireVerdict
	if err := json.Unmarshal(raw, &wire); err != nil {
		return DLPScanResult{}, err
	}
	if wire.Clean == nil || wire.Count == nil || wire.Findings == nil || *wire.Count != len(wire.Findings) ||
		(wire.Decision != PolicyAllow && wire.Decision != PolicyAsk && wire.Decision != PolicyDeny) {
		return DLPScanResult{}, errors.New("invalid DLP verdict")
	}
	for _, f := range wire.Findings {
		if f.RuleID == "" || f.Category == "" ||
			(f.Severity != "low" && f.Severity != "medium" && f.Severity != "high" && f.Severity != "critical") {
			return DLPScanResult{}, errors.New("invalid DLP finding")
		}
	}
	verdict := wire.DLPScanResult
	verdict.Clean, verdict.FindingCount = *wire.Clean, *wire.Count
	return verdict, nil
}
