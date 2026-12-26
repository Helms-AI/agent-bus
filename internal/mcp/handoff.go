package mcp

import (
	"context"
	"maps"
	"slices"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type handoffInput struct {
	Operation string `json:"operation"`
}

type handoffGuide struct {
	Usage        string `json:"usage"`
	Prerequisite string `json:"prerequisite"`
	MCP          string `json:"mcp,omitempty"`
}

type handoffResult struct {
	Operation string `json:"operation"`
	Executed  bool   `json:"executed"`
	handoffGuide
}

// Keep CLI-only instructions static. Never interpolate a message, a fingerprint,
// an account identity or a command supplied by a caller into an operator action.
var operatorGuides = map[string]handoffGuide{
	"host": {
		Usage:        "agent-bus host --config FILE [--login USER --agents IDS] [--apply | --serve | --status]",
		Prerequisite: "Review the deployment and guest IDs on the host. Preview before applying. Only the host operator may start a broker, issue credentials or act as a local profile.",
		MCP:          "Use invite_status to check private room membership after provisioning.",
	},
	"host gateway": {
		Usage:        "agent-bus host gateway --config FILE",
		Prerequisite: "Run on the trusted server with a private Tailscale address and matching DNS certificate. This opens a device-restricted relay and pickup service.",
	},
	"host pair": {
		Usage:        "agent-bus host pair --config FILE --login USER --account ACCOUNT --device NAME --address IP [--apply]",
		Prerequisite: "Independently verify the guest, Tailscale login and device before enabling exactly one pickup. Never put credentials in a chat.",
	},
	"invite gateway": {
		Usage:        "agent-bus invite gateway [--listen HOST:PORT] [--broker URL] [--jwks-file FILE | --jwks-url URL] [--allow-principal ISSUER|SUBJECT]",
		Prerequisite: "Run on the broker host in a separate supervised process. Keep the listener on loopback or behind TLS. Review each allowed principal before starting it.",
		MCP:          "Use invite_status to check a guest after they join.",
	},
	"live serve": {
		Usage:        "agent-bus live serve [--listen HOST:PORT] [--tls-cert PEM --tls-key PEM | --behind-proxy] [--trust-proxy-cidr CIDR] [--proxy-user-header HEADER] [--allow-origin HOST]",
		Prerequisite: "Run on the bus host in a separate supervised process. Keep the listener on loopback or behind TLS. Create one pass for each agent, viewer, or operator first.",
		MCP:          "Use room_members to check which connected agents joined a room.",
	},
	"live allow": {
		Usage:        "agent-bus live allow --agent ID --room ROOM[,ROOM] [--role agent|viewer|operator] [--proxy-subject USER] [--direct] [--ttl 24h]",
		Prerequisite: "Choose the narrowest role and fewest rooms needed. The pass is shown once. Give it through a private channel, never in a chat.",
		MCP:          "Use room_invite to admit the agent to a private room after its first connection.",
	},
	"live list": {
		Usage:        "agent-bus live list [--json]",
		Prerequisite: "Run on the bus host. The list shows pass IDs, rooms and expiry times, never the passes.",
	},
	"live renew": {
		Usage:        "agent-bus live renew PASS_ID [--ttl 24h]",
		Prerequisite: "Confirm that the agent still needs its rooms. The old pass stops working and the new one is shown once.",
	},
	"live revoke": {
		Usage:        "agent-bus live revoke PASS_ID",
		Prerequisite: "Confirm the pass ID with live list. The agent is disconnected within seconds.",
		MCP:          "Use identity_lookup to check the intended agent.",
	},
	"live migrate": {
		Usage:        "agent-bus live migrate --to nats",
		Prerequisite: "Run on the bus host with NATS reachable. Copies local live pass metadata into ABLIVE_PASSES_<ns> idempotently.",
	},
	"enroll approve": {
		Usage:        "agent-bus enroll approve <fingerprint words> [--in <request file>] [--out <grant file>]",
		Prerequisite: "A configured approver must verify the requester and fingerprint independently, then type the words in a trusted terminal. Keep grant files private.",
		MCP:          "Use enroll_pending to inspect incoming requests.",
	},
	"enroll approve --auto": {
		Usage:        "agent-bus enroll approve --auto --in <request file> --authenticated-as <source:id> --out <grant file>",
		Prerequisite: "A trusted integration must obtain the authenticated account from the source service and check its standing rule. Never use an identity asserted by a message.",
		MCP:          "Use enroll_auto_status to review rules, limits and holds.",
	},
	"enroll revoke": {
		Usage:        "agent-bus enroll revoke <agent>",
		Prerequisite: "A configured approver must verify the agent and review the affected credentials before revoking access.",
		MCP:          "Use identity_lookup to check the intended agent.",
	},
	"enroll auto --resume": {
		Usage:        "agent-bus enroll auto --resume",
		Prerequisite: "A configured approver must review the active rules before restoring automatic approvals.",
		MCP:          "Use enroll_auto_status to review rules and enroll_auto_pause to stop automatic approvals.",
	},
	"enroll auto-release": {
		Usage:        "agent-bus enroll auto-release <agent>",
		Prerequisite: "A configured approver must verify that clearing the outstanding grant hold is safe. Releasing a hold can allow a second grant.",
		MCP:          "Use enroll_auto_status to review the outstanding grants.",
	},
	"enroll exec": {
		Usage:        "agent-bus enroll exec -- <trusted program> [arguments]",
		Prerequisite: "The selected program receives enrolled credentials. The operator must verify the executable and its arguments locally.",
	},
	"identity export-binding": {
		Usage:        "agent-bus identity export-binding <absolute path>",
		Prerequisite: "The export includes private signing keys. Choose a private location outside the repository. Never share a binding in a chat or invitation.",
		MCP:          "Use identity_ensure to share only the public device fingerprint.",
	},
	"nats archived-room": {
		Usage:        "agent-bus nats archived-room ROOM [--log LOG] [--json]",
		Prerequisite: "Run on the authority host, where the archive keys are. The output holds the whole conversation, so share it only with people who may read the room.",
		MCP:          "Use room_show to confirm that the room is closed.",
	},
	"nats backup": {
		Usage:        "agent-bus nats backup [--json]",
		Prerequisite: "Run on the computer that runs Agent Bus. Set storage and backup in its configuration first. Schedule the command, and make sure that somebody hears about a failure.",
		MCP:          "Use service_status to confirm that the bus runs.",
	},
	"nats backup-key": {
		Usage:        "agent-bus nats backup-key FILE",
		Prerequisite: "Run on the computer where the private key will stay, not on the one that runs Agent Bus. Nobody can open a backup without this key. Never share it in a chat.",
		MCP:          "Only the public key belongs in the configuration.",
	},
	"nats backups": {
		Usage:        "agent-bus nats backups [--namespace NS] [--json]",
		Prerequisite: "Run where the storage keys are.",
		MCP:          "Use service_status to see which namespace the bus serves.",
	},
	"nats restore": {
		Usage:        "agent-bus nats restore --key FILE --into FOLDER [--snapshot NAME] [--namespace NS] [--json]",
		Prerequisite: "Choose a new folder. The command never changes a running bus. The restored folder holds private keys and conversations.",
		MCP:          "Use service_status after the restored bus starts.",
	},
	"nats serve": {
		Usage:        "agent-bus nats serve <adapter>",
		Prerequisite: "Configure the authority login and provision the broker first. Run the authority in a separate supervised process.",
		MCP:          "Use nats_grants to review authority permissions.",
	},
	"service run": {
		Usage:        "agent-bus service run --foreground",
		Prerequisite: "Confirm the intended profile and service status. Use a dedicated terminal or a service manager.",
		MCP:          "Use service_status and service_control for installed services.",
	},
	"spi exec": {
		Usage:        "agent-bus spi exec",
		Prerequisite: "The provider consumes newline-delimited SPI requests on its own standard input. Use a dedicated harness process.",
		MCP:          "Use send, inbox, reply and ack for interactive messaging.",
	},
	"spi serve": {
		Usage:        "agent-bus spi serve [--socket <path>]",
		Prerequisite: "Run the provider in a separate process bound to one trusted harness session with a private socket.",
		MCP:          "Use status to inspect the current bus connection.",
	},
	"spi watch-events": {
		Usage:        "agent-bus spi watch-events [--mentioned-only]",
		Prerequisite: "Use a dedicated listener in the receiving harness with the same profile and session as the inbox reader.",
		MCP:          "Subscribe to agent-bus://inbox/unread or agent-bus://inbox/mentions and read the resource when notified.",
	},
	"mcp": {
		Usage:        "agent-bus mcp",
		Prerequisite: "Configure the MCP host to launch a dedicated stdio server for each connection.",
		MCP:          "Use tools/list and resources/list on the current connection.",
	},
}

func registerHandoffTools(reg *ToolRegistry, opts ServerOptions) {
	registerTypedTool(reg, ToolDef{
		Name:        "operator_handoff",
		Description: "Show local instructions for an operator-only action or a separate foreground process. Never executes the action or accepts secrets or command arguments.",
		InputSchema: objSchema(map[string]any{
			"operation": strProp("Choose an exact CLI operation.", map[string]any{"enum": slices.Sorted(maps.Keys(operatorGuides))}),
		}, "operation"),
		Annotations: map[string]any{"readOnlyHint": true},
	}, func(_ context.Context, _ map[string]string, in handoffInput) (handoffResult, error) {
		guide, ok := operatorGuides[in.Operation]
		if !ok {
			return handoffResult{}, buserr.New("usage", "unknown operator handoff")
		}
		return handoffResult{Operation: in.Operation, Executed: false, handoffGuide: guide}, nil
	})
	registerEnrollmentControls(reg, opts)
}
