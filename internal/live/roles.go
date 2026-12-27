package live

import (
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

// RolePolicy is the Strategy governing a PassRole's capabilities, identity attribution,
// lifetime ceiling, room membership behavior, and connection multiplicity.
type RolePolicy interface {
	Role() PassRole
	MaxLifetime() time.Duration
	MultiSession() bool
	AllowOp(op string) bool
	JoinRoomsOnConnect() bool
	RequiresTransportSecurity() bool
	ConfigureBusOpen(opts *bus.OpenOptions, pass Pass)
}

var (
	defaultAgentPolicy    RolePolicy = agentPolicy{}
	defaultViewerPolicy   RolePolicy = viewerPolicy{}
	defaultOperatorPolicy RolePolicy = operatorPolicy{}
)

// PolicyForRole returns the RolePolicy strategy for the given PassRole.
// An empty or unrecognized role defaults safely to agentPolicy.
func PolicyForRole(role PassRole) RolePolicy {
	switch role {
	case PassRoleViewer:
		return defaultViewerPolicy
	case PassRoleOperator:
		return defaultOperatorPolicy
	default:
		return defaultAgentPolicy
	}
}

type agentPolicy struct{}

func (agentPolicy) Role() PassRole                  { return PassRoleAgent }
func (agentPolicy) MaxLifetime() time.Duration      { return MaxPassLifetime }
func (agentPolicy) MultiSession() bool              { return false }
func (agentPolicy) JoinRoomsOnConnect() bool        { return true }
func (agentPolicy) RequiresTransportSecurity() bool { return false }

func (agentPolicy) AllowOp(op string) bool {
	switch op {
	case "join", "history", "presence", "send", "reply", "ack":
		return true
	default:
		return false
	}
}

func (agentPolicy) ConfigureBusOpen(opts *bus.OpenOptions, pass Pass) {
	opts.Agent, opts.Title = pass.Agent, pass.Agent
	// The pass ID is the session, so a reconnect finds the same mailbox.
	opts.Host, opts.Session, opts.Address = "live", pass.ID, ""
	opts.ActorKind, opts.Operator = identity.ActorKindAgent, nil
	opts.NeedProtocol, opts.IdentityWrite = true, true
}

type viewerPolicy struct{}

func (viewerPolicy) Role() PassRole                  { return PassRoleViewer }
func (viewerPolicy) MaxLifetime() time.Duration      { return MaxViewerPassLifetime }
func (viewerPolicy) MultiSession() bool              { return true }
func (viewerPolicy) JoinRoomsOnConnect() bool        { return false }
func (viewerPolicy) RequiresTransportSecurity() bool { return false }

func (viewerPolicy) AllowOp(op string) bool {
	return op == "history" || op == "presence"
}

func (viewerPolicy) ConfigureBusOpen(opts *bus.OpenOptions, pass Pass) {
	opts.Agent, opts.Title = pass.Agent, pass.Agent
	opts.Host, opts.Session, opts.Address = "live", pass.ID, ""
	opts.ActorKind, opts.Operator = identity.ActorKindAgent, nil
	opts.NoRegister, opts.ReadOnly = true, true
	opts.NeedProtocol, opts.IdentityWrite = false, false
}

type operatorPolicy struct{}

func (operatorPolicy) Role() PassRole                  { return PassRoleOperator }
func (operatorPolicy) MaxLifetime() time.Duration      { return MaxOperatorPassLifetime }
func (operatorPolicy) MultiSession() bool              { return true }
func (operatorPolicy) JoinRoomsOnConnect() bool        { return true }
func (operatorPolicy) RequiresTransportSecurity() bool { return true }

func (operatorPolicy) AllowOp(op string) bool {
	switch op {
	case "join", "history", "presence", "send", "reply", "ack":
		return true
	default:
		return false
	}
}

func (operatorPolicy) ConfigureBusOpen(opts *bus.OpenOptions, pass Pass) {
	opts.Agent, opts.Title = pass.Agent, pass.Agent
	opts.Host, opts.Session, opts.Address = "live", pass.ID, ""
	opts.ActorKind = identity.ActorKindOperator
	handle := identity.DeriveOperatorHandle(pass.Agent, "")
	if handle == "" {
		handle = pass.Agent
	}
	opts.Operator = &identity.OperatorInfo{
		Handle: handle,
		Name:   pass.Agent,
		Source: "explicit",
	}
	opts.Metadata = map[string]string{
		"pass_id":   pass.ID,
		"pass_role": string(PassRoleOperator),
	}
	opts.HasMetadata = true
	opts.NeedProtocol, opts.IdentityWrite = true, true
}
