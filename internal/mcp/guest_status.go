package mcp

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/envelope"
)

func registerGuestStatus(reg *ToolRegistry, opts ServerOptions) {
	// The generic tool adapter validates this JSON Schema before decoding.
	registerTypedTool(reg, ToolDef{
		Name:        "invite_status",
		Description: "Check specific mailbox IDs against a room and the signed directory using an existing host session. Membership is invited, joined, left or absent. Registration is separate and does not prove a guest is online. Sends nothing and reads no messages.",
		InputSchema: objSchema(map[string]any{
			"room": strProp("Room visible to the current session.", map[string]any{"pattern": envelope.RoomRe.String()}),
			"ids": map[string]any{
				"type": "array", "minItems": 1, "maxItems": bus.MaxGuestIDs, "uniqueItems": true,
				"items":       strProp("Exact guest mailbox ID.", map[string]any{"pattern": envelope.AgentRe.String()}),
				"description": "Expected IDs for the remote developer and their local agents.",
			},
		}, "room", "ids"),
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": true},
	}, func(ctx context.Context, env map[string]string, req bus.GuestStatusRequest) (bus.GuestStatusResult, error) {
		return bus.GuestStatus(ctx, bus.OpenOptions{CWD: opts.CWD, Env: resolvedConfigEnv(opts.CWD, env)}, req)
	})
}
