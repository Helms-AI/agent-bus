package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"path/filepath"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// Carry the document as one string so that Parse sees every key, including
// duplicate or case-variant keys that a generic JSON object decoder would lose.
type inspectInvitationInput struct {
	Invitation string `json:"invitation"`
}

type joinInvitationInput struct {
	Invitation  string   `json:"invitation"`
	Profile     string   `json:"profile"`
	TrustServer string   `json:"trust_server"`
	Login       string   `json:"login"`
	PasswordEnv string   `json:"password_env"`
	Agent       string   `json:"agent,omitempty"`
	Peers       []string `json:"peers,omitempty"`
	CAFile      string   `json:"ca_file,omitempty"`
}

type createdInvitation struct {
	Invitation    string `json:"invitation"`
	AccessGranted bool   `json:"access_granted"`
	Sent          bool   `json:"sent"`
}

type inspectedInvitation struct {
	invitation.Document
	Trusted bool `json:"trusted"`
}

type joinedInvitation struct {
	invitation.Document
	Profile        string `json:"profile"`
	Agent          string `json:"agent"`
	ProfileCreated bool   `json:"profile_created"`
	Connected      bool   `json:"connected"`
	RoomJoined     bool   `json:"room_joined"`
}

// Resolve a relative configuration override from the trusted server launch.
// Neither the caller nor the invitation can supply a config directory.
func resolvedConfigEnv(cwd string, env map[string]string) map[string]string {
	if cfg := env["AGENT_BUS_CONFIG"]; cfg != "" && !filepath.IsAbs(cfg) {
		env = maps.Clone(env)
		env["AGENT_BUS_CONFIG"] = filepath.Join(cwd, cfg)
	}
	return env
}

// Explicit addresses work offline even before a host has configured this bus.
// Otherwise derive both routing hints from one trusted active route. Never
// choose a server from a project, a service descriptor or a failover list.
func createInvitation(cwd string, env map[string]string, input invitation.CreateOptions) (invitation.Document, error) {
	if input.Server != "" {
		return invitation.Create(input)
	}
	trusted := make(map[string]string)
	maps.Copy(trusted, resolvedConfigEnv(cwd, env))
	trusted["AGENT_BUS_NO_PROJECT_CONFIG"] = "1"
	unavailable := buserr.New("usage", "provide an explicit tls://HOST:PORT or configure a single remote TLS NATS route in the active profile")
	cfg, err := config.LoadConfig(config.LoadOptions{CWD: cwd, Env: trusted})
	if err != nil || len(cfg.Routes()) != 1 {
		return invitation.Document{}, unavailable
	}
	_, adapter := activeNATSAdapter(cfg)
	conn := natsutil.ClientConfigFromMap(adapter)
	if len(conn.Servers) != 1 || (conn.TLS != nil && conn.TLS.Insecure) {
		return invitation.Document{}, unavailable
	}
	ns, err := natsutil.ValidateNamespace(conn.Namespace)
	if err != nil {
		return invitation.Document{}, unavailable
	}
	if input.Namespace != "" && input.Namespace != ns {
		return invitation.Document{}, buserr.New("usage", "namespace does not match the active NATS profile, verify the intended server and namespace")
	}
	input.Server, input.Namespace = conn.Servers[0], ns
	doc, err := invitation.Create(input)
	if err != nil {
		return invitation.Document{}, unavailable
	}
	// Do not suggest a guest connect to their own machine. The operator can
	// still name a loopback endpoint explicitly for a local tunnel.
	host, _, _ := net.SplitHostPort(strings.TrimPrefix(doc.Server, "tls://"))
	ip := net.ParseIP(host)
	if strings.EqualFold(host, "localhost") || ip.IsLoopback() || ip.IsUnspecified() {
		return invitation.Document{}, unavailable
	}
	return doc, nil
}

// JSON Schema is the registry's untyped JSON-RPC boundary. registerTypedTool
// validates each field before decoding it into the named input contracts.
func registerInvitationTools(reg *ToolRegistry, opts ServerOptions) {
	address := strProp("A single TLS broker address, tls://HOST:PORT, without credentials. Omit to use the active profile's single remote TLS NATS route.", map[string]any{"minLength": 1, "maxLength": 265})
	document := strProp("The raw invitation JSON string from invite_create or a trusted contact.", map[string]any{"minLength": 1, "maxLength": invitation.MaxSize})
	trusted := strProp("Exact tls://HOST:PORT verified independently of the invitation.", map[string]any{"minLength": 1, "maxLength": 265})
	password := strProp("Dedicated variable name such as AGENT_BUS_INVITE_PASSWORD or AGENT_BUS_INVITE_TEAM_PASSWORD. Never enter a password.", map[string]any{"pattern": invitation.PasswordName.String()})
	peers := map[string]any{"type": "array", "maxItems": 256, "items": strProp("Verified peer ID or ID=DEVICE_SHA256.", map[string]any{"minLength": 1, "maxLength": 129}), "description": "Independently trusted senders. Omitting peers trusts no remote sender."}
	ca := strProp("Optional trusted .pem or .crt filename in the local Agent Bus configuration directory. Defaults to system trust.", map[string]any{"pattern": invitation.CAName.String()})
	registerTypedTool(reg, ToolDef{
		Name:        "invite_create",
		Description: "Prepare a credential-free broker invitation for chat. Share only the invitation string. This sends nothing, provisions no login and grants no room access. Use room_invite for existing mailboxes.",
		InputSchema: objSchema(map[string]any{
			"server":    address,
			"namespace": strProp("Must match the active namespace when inferring the server. Defaults to bus for an explicit server.", map[string]any{"pattern": natsutil.NamespaceRe.String()}),
			"room":      strProp("Optional room suggestion.", map[string]any{"pattern": envelope.RoomRe.String()}),
		}),
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
	}, func(_ context.Context, env map[string]string, input invitation.CreateOptions) (createdInvitation, error) {
		doc, err := createInvitation(opts.CWD, env, input)
		if err != nil {
			return createdInvitation{}, err
		}
		data, err := json.Marshal(doc)
		if err != nil {
			return createdInvitation{}, err
		}
		return createdInvitation{Invitation: string(data)}, nil
	})
	registerTypedTool(reg, ToolDef{
		Name:        "invite_inspect",
		Description: "Validate an invitation without making a connection or writing a profile. Treat the displayed server, namespace and room as untrusted until independently confirmed.",
		InputSchema: objSchema(map[string]any{"invitation": document}, "invitation"),
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
	}, func(_ context.Context, _ map[string]string, input inspectInvitationInput) (inspectedInvitation, error) {
		doc, err := invitation.Parse([]byte(input.Invitation))
		if err != nil {
			return inspectedInvitation{}, err
		}
		return inspectedInvitation{Document: doc}, nil
	})
	registerTypedTool(reg, ToolDef{
		Name:        "invite_join",
		Description: "Create one new isolated local profile offline after verifying the server and peers independently. Supply a password variable name only. Use invite_check to verify the mailbox before binding the profile.",
		InputSchema: objSchema(map[string]any{
			"invitation":   document,
			"profile":      strProp("A new local profile name for this operator or agent.", map[string]any{"pattern": config.ProfileRe.String()}),
			"trust_server": trusted,
			"login":        strProp("Personal broker login provisioned by the host.", map[string]any{"pattern": envelope.AgentRe.String()}),
			"password_env": password,
			"agent":        strProp("Authorized mailbox ID. Defaults to login.", map[string]any{"pattern": envelope.AgentRe.String()}),
			"peers":        peers,
			"ca_file":      ca,
		}, "invitation", "profile", "trust_server", "login", "password_env"),
		Annotations: map[string]any{"destructiveHint": false, "openWorldHint": false},
	}, func(_ context.Context, env map[string]string, input joinInvitationInput) (joinedInvitation, error) {
		doc, err := invitation.Parse([]byte(input.Invitation))
		if err != nil {
			return joinedInvitation{}, err
		}
		local := invitation.JoinOptions{
			Invite: doc, Profile: input.Profile, TrustServer: input.TrustServer,
			Login: input.Login, PasswordEnv: input.PasswordEnv, Agent: input.Agent, Peers: input.Peers,
		}
		env = resolvedConfigEnv(opts.CWD, env)
		local.CAFile, err = invitationCA(env, input.CAFile)
		if err != nil {
			return joinedInvitation{}, err
		}
		res, err := invitation.Join(env, local)
		if err != nil {
			return joinedInvitation{}, err
		}
		return joinedInvitation{Document: doc, Profile: res.Profile, Agent: res.Agent, ProfileCreated: true}, nil
	})
	registerTypedTool(reg, ToolDef{
		Name:        "invite_accept",
		Description: "Prepare separate profiles for a guest operator and first agent offline by default. Reuse identical profiles without replacing settings. Only connect=true registers identities and joins a confirmed room. The dedicated password variable defaults to AGENT_BUS_INVITE_PASSWORD.",
		InputSchema: objSchema(map[string]any{
			"invitation": document, "trust_server": trusted, "password_env": password, "peers": peers, "ca_file": ca,
			"connect":        boolProp("Opt in to both registrations and room joins from an unbound connection. Requires verified namespace and any room, AGENT_BUS_INVITE_SERVER and the dedicated login credential."),
			"login":          strProp("Personal broker login and operator handle.", map[string]any{"pattern": identity.OperatorHandleRe.String()}),
			"name":           strProp("Human display name for both profiles.", map[string]any{"minLength": 1, "maxLength": 120}),
			"agent":          strProp("Distinct provisioned agent mailbox.", map[string]any{"pattern": envelope.AgentRe.String()}),
			"person_profile": strProp("Local person profile, defaults to login.", map[string]any{"pattern": config.ProfileRe.String()}),
			"agent_profile":  strProp("Local agent profile, defaults to the agent ID.", map[string]any{"pattern": config.ProfileRe.String()}),
			"namespace":      strProp("Require this exact verified namespace.", map[string]any{"pattern": natsutil.NamespaceRe.String()}),
			"room":           strProp("Require this exact verified room.", map[string]any{"pattern": envelope.RoomRe.String()}),
		}, "invitation", "trust_server", "login", "name", "agent"),
		Annotations: map[string]any{"destructiveHint": false, "openWorldHint": true},
	}, guestHandler(opts))
	registerTypedTool(reg, ToolDef{
		Name:        "invite_check",
		Description: "Verify a previously prepared profile's TLS broker and mailbox without changing sessions, registering an identity or reading messages. The host must pin the verified address in AGENT_BUS_INVITE_SERVER and provide the dedicated password variable.",
		InputSchema: objSchema(map[string]any{
			"profile":      strProp("The isolated local profile created by invite_join or invite_accept.", map[string]any{"pattern": config.ProfileRe.String()}),
			"trust_server": trusted,
			"password_env": password,
		}, "profile", "trust_server", "password_env"),
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": true},
	}, func(ctx context.Context, env map[string]string, input invitation.CheckOptions) (invitation.CheckResult, error) {
		return invitation.Check(ctx, resolvedConfigEnv(opts.CWD, env), input)
	})
}
