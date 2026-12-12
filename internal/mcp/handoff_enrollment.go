package mcp

import (
	"context"
	"time"

	"github.com/ryanhelms/agent-bus/internal/enroll"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

type ruleTemplateInput struct {
	Agent      string   `json:"agent"`
	Identities []string `json:"identities"`
	Adapters   []string `json:"adapters"`
	Role       string   `json:"role,omitempty"`
	Expires    string   `json:"expires,omitempty"`
}

// Use the registry's list form even when the rule covers one identity.
type enrollmentRule struct {
	Agent     string                `json:"agent"`
	Identity  []enroll.AuthIdentity `json:"identity"`
	Adapters  []string              `json:"adapters"`
	Role      string                `json:"role,omitempty"`
	Expires   string                `json:"expires"`
	MaxAgeS   int                   `json:"max_age_s"`
	MaxPerDay int                   `json:"max_per_day"`
}

type ruleTemplateResult struct {
	Applied bool           `json:"applied"`
	Rule    enrollmentRule `json:"rule"`
}

type pauseEnrollmentInput struct{}

type pauseEnrollmentResult struct {
	Paused bool `json:"paused"`
}

func registerEnrollmentControls(reg *ToolRegistry, opts ServerOptions) {
	registerTypedTool(reg, ToolDef{
		Name:        "enroll_auto_rule_template",
		Description: "Preview a validated standing enrollment rule for human review. Never saves, activates or approves it.",
		InputSchema: objSchema(map[string]any{
			"agent": strProp("Agent ID or constrained agent glob.", map[string]any{"minLength": 1, "maxLength": 64}),
			"identities": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 32,
				"items": strProp("Authenticated source:id.", map[string]any{"minLength": 3, "maxLength": 161}),
			},
			"adapters": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 16,
				"items": strProp("Permitted adapter name.", map[string]any{"minLength": 1, "maxLength": 32}),
			},
			"role": strProp("Optional role name.", map[string]any{"minLength": 1, "maxLength": 64}),
			"expires": strProp("Expiry date or duration in days. Defaults to 90d.", map[string]any{
				"pattern": `^([1-9][0-9]{0,2}d|[0-9]{4}-[0-9]{2}-[0-9]{2}(T.{1,25})?)$`,
			}),
		}, "agent", "identities", "adapters"),
		Annotations: map[string]any{"readOnlyHint": true},
	}, previewEnrollmentRule)

	// The local safety stop requires no approver. Resuming automatic approvals
	// requires the approver's CLI and cannot be requested through this tool.
	registerTypedTool(reg, ToolDef{
		Name:        "enroll_auto_pause",
		Description: "Pause automatic enrollment approvals locally. Existing grants remain in effect. Only a local approver can resume.",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": false, "idempotentHint": true},
	}, func(ctx context.Context, env map[string]string, _ pauseEnrollmentInput) (pauseEnrollmentResult, error) {
		enroller, _, bc, err := openMCPEnroller(ctx, opts, env, "", false, true)
		if err != nil {
			return pauseEnrollmentResult{}, err
		}
		defer bc.Close()
		state, err := enroller.SetAutoPaused(true)
		if err != nil {
			return pauseEnrollmentResult{}, err
		}
		if state["paused"] != true {
			return pauseEnrollmentResult{}, buserr.New("pause_failed", "could not confirm the enrollment pause")
		}
		return pauseEnrollmentResult{Paused: true}, nil
	})
}

func previewEnrollmentRule(_ context.Context, _ map[string]string, in ruleTemplateInput) (ruleTemplateResult, error) {
	identities := make([]enroll.AuthIdentity, 0, len(in.Identities))
	for _, name := range in.Identities {
		id, err := enroll.ParseIdentity(name)
		if err != nil {
			return ruleTemplateResult{}, err
		}
		identities = append(identities, id)
	}
	rule, err := enroll.RuleTemplate(in.Agent, identities, in.Adapters, in.Role, in.Expires, time.Now())
	if err != nil {
		return ruleTemplateResult{}, err
	}
	expires, ok := rule["expires"].(string)
	if !ok {
		return ruleTemplateResult{}, buserr.New("bad_config", "missing enrollment expiry")
	}
	return ruleTemplateResult{Rule: enrollmentRule{
		Agent: in.Agent, Identity: identities, Adapters: in.Adapters, Role: in.Role,
		Expires: expires, MaxAgeS: enroll.DefaultMaxAgeS, MaxPerDay: enroll.DefaultMaxPerDay,
	}}, nil
}
