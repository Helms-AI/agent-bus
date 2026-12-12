package mcp

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

// The host supplies additional carriers at construction. The tool schema can
// never select a URL, executable or token from untrusted invitation data.
func registerInvitationDelivery(reg *ToolRegistry, opts ServerOptions) {
	registerGuestStatus(reg, opts)
	registerPickup(reg, opts)
	carriers := map[string]invitation.Carrier{"slack": adapters.NewSlackInvitations(opts.Env)}
	for name, carrier := range opts.InvitationCarriers {
		if name != "" && name != invitation.Copy && name != invitation.Connector && name != "slack" && carrier != nil {
			carriers[name] = carrier
		}
	}
	dispatcher := invitation.NewDispatcher(carriers)
	recipient := strProp("Member ID in the selected service. For Slack, use one verified workspace member ID, never a channel or display name.", map[string]any{"pattern": `^[^\s\x00-\x1F\x7F]{1,254}$`})
	label := func(desc string) map[string]any {
		return strProp(desc, map[string]any{"pattern": `^[^\x00-\x1F\x7F]{1,160}$`})
	}
	registerTypedTool(reg, ToolDef{
		Name:        "invite_prepare",
		Description: "Prepare a private namespace and room invitation without sending or granting access. Prefer connector with service, workspace and name. Resolve one exact contact and privately deliver the text through the host connector only if authorized. Copy returns text alone. The built-in slack carrier can look up a workspace and name using the host bot.",
		InputSchema: objSchema(map[string]any{
			"invitation": strProp("Exact invitation JSON from invite_create, including a room.", map[string]any{"minLength": 1, "maxLength": invitation.MaxSize}),
			"via":        strProp("Delivery channel. Copy returns portable plain text only.", map[string]any{"enum": dispatcher.Channels()}),
			"recipient":  recipient,
			"service":    label("Name of the host connector, e.g. Slack. Only for via=connector."),
			"workspace":  label("Exact workspace name for contact lookup."),
			"name":       label("Full name. Requires workspace. Do not combine with recipient."),
		}, "invitation", "via"),
		Annotations: map[string]any{"destructiveHint": false, "openWorldHint": true},
	}, func(ctx context.Context, _ map[string]string, in invitation.PrepareOptions) (invitation.Preview, error) {
		return dispatcher.Prepare(ctx, in)
	})
	registerTypedTool(reg, ToolDef{
		Name:        "invite_send",
		Description: "Send exactly one reviewed invitation with the selected channel. Requires explicit operator authorization. Never retry blindly. Provision broker access separately and use room_invite for authorized identities.",
		InputSchema: objSchema(map[string]any{
			"preview_id": strProp("One-use reference returned by invite_prepare in this connection. Expires after ten minutes.", map[string]any{"minLength": 1, "maxLength": 64}),
			"recipient":  recipient,
			"confirm":    boolProp("True only when the operator has authorized sending to this recipient."),
		}, "preview_id", "recipient", "confirm"),
		Annotations: map[string]any{"openWorldHint": true, "destructiveHint": false, "idempotentHint": false},
	}, func(ctx context.Context, _ map[string]string, in invitation.SendOptions) (invitation.Delivery, error) {
		return dispatcher.Send(ctx, in)
	})
}
