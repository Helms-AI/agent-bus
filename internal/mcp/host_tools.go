package mcp

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"slices"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/onboarding/host"
)

type provisionInput struct {
	Namespace string   `json:"namespace"`
	Room      string   `json:"room"`
	Login     string   `json:"login"`
	Agents    []string `json:"agents"`
	Confirm   bool     `json:"confirm,omitempty"`
}
type provisionResult struct {
	State       string   `json:"state"`
	Invitation  string   `json:"invitation"`
	Mailboxes   []string `json:"mailboxes"`
	Provisioned bool     `json:"provisioned"`
	Sent        bool     `json:"sent"`
}

type pinnedHost struct {
	config    string
	additions bool
}

func (p pinnedHost) load() (host.Config, error) {
	if !filepath.IsAbs(p.config) {
		return host.Config{}, buserr.New("usage", "launch a dedicated operator connection with AGENT_BUS_HOST_CONFIG set to an absolute host descriptor")
	}
	return host.Load(p.config)
}

func (p pinnedHost) provision(ctx context.Context, in provisionInput) (provisionResult, error) {
	var result provisionResult
	c, e := p.load()
	if e != nil {
		return result, e
	}
	if c.Room != in.Room || c.Namespace != in.Namespace {
		return result, buserr.New("usage", "namespace or room differs from the configured host")
	}
	if in.Confirm && !p.additions {
		return result, buserr.New("forbidden", "host provisioning is disabled on this connection")
	}
	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return result, err
	}
	doc, err := invitation.Create(invitation.CreateOptions{Server: "tls://" + net.JoinHostPort(c.ServerName, port), Room: c.Room, Namespace: c.Namespace})
	if err != nil {
		return result, err
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return result, err
	}
	target := host.Guest{Login: in.Login, Agents: append([]string{in.Login}, in.Agents...)}
	status, e := c.AddGuest(ctx, target, in.Confirm)
	if e != nil {
		return result, e
	}
	confirmed := status.State == "unchanged" || status.State == "applied"
	return provisionResult{State: status.State, Mailboxes: slices.Clone(target.Agents), Invitation: string(body), Provisioned: confirmed}, nil
}

// Both switches are read from the launcher's environment exactly once. Never
// let an MCP request name a descriptor, a credential file or a network bind.
func registerHostTools(reg *ToolRegistry, opts ServerOptions) {
	p := pinnedHost{config: opts.Env["AGENT_BUS_HOST_CONFIG"], additions: opts.Env["AGENT_BUS_HOST_INVITES"] == "1"}
	registerTypedTool(reg, ToolDef{
		Name: "host_status", Description: "Read the operator-selected private project host, its readiness and provisioned IDs. Check actual room membership separately with invite_status.",
		InputSchema: objSchema(nil), Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
	}, func(context.Context, map[string]string, noArguments) (host.Status, error) {
		cfg, err := p.load()
		if err != nil {
			return host.Status{}, err
		}
		return cfg.Inspect()
	})
	id := strProp("Mailbox ID", map[string]any{"pattern": "^[a-z][a-z0-9_-]{0,31}$"})
	registerTypedTool(reg, ToolDef{
		Name: "invite_provision", Description: "Plan a guest and their agent mailboxes on the already running private host. Use confirm only with explicit operator consent and an enabled host. Applying may briefly reconnect clients. Provisioning never sends a DM or authorizes a device.",
		InputSchema: objSchema(map[string]any{
			"namespace": strProp("Exact host namespace", nil), "room": strProp("Exact private room", nil), "login": id,
			"agents":  map[string]any{"type": "array", "items": id, "maxItems": 31, "description": "Only additional mailbox IDs, excluding the human login."},
			"confirm": boolProp("Apply this exact plan after operator approval. Defaults to a read-only preview."),
		}, "namespace", "room", "login", "agents"),
		Annotations: map[string]any{"destructiveHint": true, "idempotentHint": true, "openWorldHint": false},
	}, func(ctx context.Context, _ map[string]string, in provisionInput) (provisionResult, error) {
		return p.provision(ctx, in)
	})
}
