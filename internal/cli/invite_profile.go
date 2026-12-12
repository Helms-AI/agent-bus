package cli

import (
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// Keep provisioning explicitly false even for clients that default to creating
// missing buckets. Only operators should provision remote resources.
type inviteConnection struct {
	Type        string                   `json:"type"`
	Servers     []string                 `json:"servers"`
	Namespace   string                   `json:"namespace"`
	User        string                   `json:"user"`
	PasswordEnv string                   `json:"password_env"`
	InboxPrefix string                   `json:"inbox_prefix"`
	Provision   bool                     `json:"provision"`
	TLS         natsutil.TLSClientConfig `json:"tls"`
}

type inviteProtocol struct {
	Registry inviteConnection `json:"registry"`
}

type inviteIdentity struct {
	CollisionPolicy string `json:"collision_policy"`
}

type invitePeer struct {
	Devices []string `json:"identity_devices,omitempty"`
}

// Trusted names and optional device fingerprints come solely from the local
// command line. A bare name relies on the broker's per-principal ACLs.
type inviteRegistry struct {
	Agents map[string]invitePeer `json:"agents"`
}

func trustedInvitePeers(agent, list string) (inviteRegistry, error) {
	registry := inviteRegistry{Agents: make(map[string]invitePeer)}
	if list == "" {
		return registry, nil
	}
	for item := range strings.SplitSeq(list, ",") {
		name, device, pinned := strings.Cut(strings.TrimSpace(item), "=")
		if !envelope.AgentRe.MatchString(name) || canonical.UnsafeKeys[name] || (pinned && !envelope.Hex64Re.MatchString(device)) {
			return inviteRegistry{}, buserr.New("usage", "--peers requires comma-separated IDs or ID=DEVICE_SHA256 pairs")
		}
		peer, exists := registry.Agents[name]
		if exists && (!pinned || len(peer.Devices) == 0) {
			return inviteRegistry{}, buserr.New("usage", "a repeated peer must specify a device for each entry")
		}
		if pinned {
			peer.Devices = append(peer.Devices, device)
		}
		registry.Agents[name] = peer
	}
	if _, exists := registry.Agents[agent]; !exists {
		registry.Agents[agent] = invitePeer{}
	}
	return registry, nil
}

type inviteProfile struct {
	Isolated     bool                        `json:"isolated"`
	ProjectScope string                      `json:"project_scope"`
	Agent        string                      `json:"agent"`
	Root         string                      `json:"root"`
	Routes       []string                    `json:"routes"`
	Adapters     map[string]inviteConnection `json:"adapters"`
	Identity     inviteIdentity              `json:"identity"`
	Registry     inviteRegistry              `json:"registry"`
	Directory    inviteConnection            `json:"directory"`
	Mailbox      inviteConnection            `json:"mailbox"`
	Protocol     inviteProtocol              `json:"protocol"`
}

func joinInvite(rt *Runtime, flags ParsedFlags) error {
	profile, login, pwEnv := flags.Str("profile"), flags.Str("login"), flags.Str("password-env")
	if flags.Str("in") == "" || profile == "" || flags.Str("trust-server") == "" {
		return buserr.New("usage", "invite join requires --in FILE --profile NEW --trust-server tls://HOST:PORT")
	}
	if !envelope.AgentRe.MatchString(login) || login == "ops" || login == "authority" || !inviteEnvName.MatchString(pwEnv) {
		return buserr.New("usage", "provide a personal --login and the variable name in --password-env")
	}
	agent := flags.Str("agent")
	if agent == "" {
		agent = login
	}
	if !envelope.AgentRe.MatchString(agent) || canonical.UnsafeKeys[agent] {
		return buserr.New("usage", "invalid --agent ID")
	}
	registry, err := trustedInvitePeers(agent, flags.Str("peers"))
	if err != nil {
		return err
	}
	invite, err := readInvite(invitePath(rt.CWD, flags.Str("in")))
	if err != nil {
		return err
	}
	if flags.Str("trust-server") != invite.Server {
		return buserr.New("usage", "broker mismatch, verify --trust-server independently with your administrator")
	}
	ca := flags.Str("ca-file")
	if ca != "" {
		ca = invitePath(rt.CWD, ca)
		if info, err := os.Stat(ca); err != nil || !info.Mode().IsRegular() {
			return buserr.New("usage", "--ca-file requires a locally trusted PEM file")
		}
		pem, err := os.ReadFile(ca)
		if err != nil || !x509.NewCertPool().AppendCertsFromPEM(pem) {
			return buserr.New("usage", "invalid --ca-file certificate PEM")
		}
	}

	env := copyEnv(rt.Env)
	if flags.Has("config") {
		env["AGENT_BUS_CONFIG"] = invitePath(rt.CWD, flags.Str("config"))
	}
	target, err := config.TargetUserConfigPath(env, profile)
	if err != nil {
		return err
	}
	base := filepath.Dir(filepath.Dir(target))
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	conn := inviteConnection{
		Type: "nats", Servers: []string{invite.Server}, Namespace: invite.Namespace,
		User: login, PasswordEnv: pwEnv, InboxPrefix: natsutil.InboxPrefixFor(login),
		Provision: false, TLS: natsutil.TLSClientConfig{CAFile: ca},
	}
	doc := inviteProfile{
		Isolated: true, ProjectScope: "global", Agent: agent,
		Root:   filepath.Join(config.DefaultRoot(env, env["HOME"]), "profiles", profile),
		Routes: []string{"nats"}, Adapters: map[string]inviteConnection{"nats": conn},
		Identity:  inviteIdentity{CollisionPolicy: "name"},
		Registry:  registry,
		Directory: conn, Mailbox: conn, Protocol: inviteProtocol{Registry: conn},
	}
	if err := writeInviteFile(base, filepath.Join("profiles", filepath.Base(target)), doc); err != nil {
		return err
	}

	msg := fmt.Sprintf("Created local profile %s for %s on %s (%s).\nSet %s through your secret manager, then run agent-bus --profile %s status.",
		profile, agent, invite.Server, invite.Namespace, pwEnv, profile)
	if !flags.Has("peers") {
		msg += "\nNo remote senders are trusted yet. Verify their IDs and add them to registry.agents in this profile before reading messages."
	}
	if invite.Room != "" {
		msg += fmt.Sprintf("\nAfter the room owner grants access, run agent-bus --profile %s room join %s.", profile, invite.Room)
	}
	rt.print(flags, inviteResult{brokerInvite: invite, Path: target, Profile: profile, Agent: agent}, msg)
	return nil
}
