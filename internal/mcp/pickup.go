package mcp

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

type pickupInput struct {
	invitation.CheckOptions
	Confirm bool `json:"confirm"`
}

func registerPickup(reg *ToolRegistry, opts ServerOptions) {
	// Schema descriptors are the registry's validated JSON-RPC boundary.
	registerTypedTool(reg, ToolDef{
		Name:        "invite_pickup",
		Description: "Only on the guest's explicit request, redeem a one-time device claim for an accepted guest profile. Requires a host-pinned TLS server and trusted local private CA. Saves only to private credential storage. Never ask for or display the password.",
		InputSchema: objSchema(map[string]any{
			"profile":      strProp("An isolated profile created by invite_accept.", map[string]any{"pattern": config.ProfileRe.String()}),
			"trust_server": strProp("Independently verified broker matching AGENT_BUS_INVITE_SERVER.", map[string]any{"minLength": 1, "maxLength": 265}),
			"password_env": strProp("Dedicated invitation password variable name, never a password.", map[string]any{"pattern": invitation.PasswordName.String()}),
			"confirm":      boolProp("True only when this guest authorizes redeeming their one-use claim."),
		}, "profile", "trust_server", "password_env", "confirm"),
		Annotations: map[string]any{"readOnlyHint": false, "openWorldHint": true, "destructiveHint": true, "idempotentHint": false},
	}, func(ctx context.Context, env map[string]string, input pickupInput) (invitation.PickupResult, error) {
		if !input.Confirm {
			return invitation.PickupResult{}, buserr.New("usage", "confirm the one-time claim with the guest before redeeming")
		}
		return invitation.Pickup(ctx, resolvedConfigEnv(opts.CWD, env), input.CheckOptions)
	})
}
