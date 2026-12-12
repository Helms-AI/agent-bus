package invitation

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// Connection keeps provisioning explicitly false even for clients that default to creating
// missing buckets. Only operators should provision remote resources.
type Connection struct {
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
	Registry Connection `json:"registry"`
}

type inviteIdentity struct {
	CollisionPolicy string `json:"collision_policy"`
}

type invitePeer struct {
	Devices []string `json:"identity_devices,omitempty"`
}

// Trusted names and optional device fingerprints come from the local caller.
// A bare name relies on the broker's per-principal ACLs.
type inviteRegistry struct {
	Agents map[string]invitePeer `json:"agents"`
}

func trustedInvitePeers(agent string, peers []string) (inviteRegistry, error) {
	registry := inviteRegistry{Agents: make(map[string]invitePeer)}
	for _, item := range peers {
		name, device, pinned := strings.Cut(strings.TrimSpace(item), "=")
		if !envelope.AgentRe.MatchString(name) || canonical.UnsafeKeys[name] || (pinned && !envelope.Hex64Re.MatchString(device)) {
			return inviteRegistry{}, buserr.New("usage", "peers must be IDs or ID=DEVICE_SHA256 pairs")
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
	// An empty registry permits all senders. Keep at least the local agent
	// so omitting peers leaves the remote allowlist closed.
	if _, exists := registry.Agents[agent]; !exists {
		registry.Agents[agent] = invitePeer{}
	}
	return registry, nil
}

// Profile contains only the trusted client configuration created by Join.
type Profile struct {
	Isolated     bool                   `json:"isolated"`
	ProjectScope string                 `json:"project_scope"`
	Agent        string                 `json:"agent"`
	Root         string                 `json:"root"`
	Routes       []string               `json:"routes"`
	Adapters     map[string]Connection  `json:"adapters"`
	Identity     inviteIdentity         `json:"identity"`
	Operator     *identity.OperatorInfo `json:"operator,omitempty"`
	Registry     inviteRegistry         `json:"registry"`
	Directory    Connection             `json:"directory"`
	Mailbox      Connection             `json:"mailbox"`
	Protocol     inviteProtocol         `json:"protocol"`
}

var inviteEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func personalLogin(login string) bool {
	return envelope.AgentRe.MatchString(login) && !canonical.UnsafeKeys[login] && login != "ops" && login != "authority"
}

// JoinOptions keeps locally supplied trust settings separate from an untrusted invitation.
type JoinOptions struct {
	Invite      Document
	Profile     string
	TrustServer string
	Login       string
	PasswordEnv string
	Agent       string
	Peers       []string
	CAFile      string
}

// Join installs a new, isolated client profile offline. It does not read the
// password, provision a login, verify connectivity or join a private room.
func Join(env map[string]string, opts JoinOptions) (Result, error) {
	doc, err := BuildProfile(env, opts)
	if err != nil {
		return Result{}, err
	}
	target, err := config.TargetUserConfigPath(env, opts.Profile)
	if err != nil {
		return Result{}, err
	}
	base := filepath.Dir(filepath.Dir(target))
	if err := os.MkdirAll(base, 0o700); err != nil {
		return Result{}, err
	}
	if err := writeInviteFile(base, filepath.Join("profiles", filepath.Base(target)), doc); err != nil {
		return Result{}, err
	}
	return Result{Document: opts.Invite, Path: target, Profile: opts.Profile, Agent: doc.Agent}, nil
}

// BuildProfile validates a local profile without writing files or connecting.
func BuildProfile(env map[string]string, opts JoinOptions) (Profile, error) {
	invite := opts.Invite
	if err := invite.validate(); err != nil {
		return Profile{}, err
	}
	if opts.TrustServer != invite.Server {
		return Profile{}, buserr.New("usage", "broker mismatch, verify the TLS server independently with your administrator")
	}
	if !config.ProfileRe.MatchString(opts.Profile) {
		return Profile{}, buserr.New("usage", "provide a new local profile name")
	}
	login, pwEnv := opts.Login, opts.PasswordEnv
	if !personalLogin(login) || !inviteEnvName.MatchString(pwEnv) {
		return Profile{}, buserr.New("usage", "provide a personal login and a variable name for the password")
	}
	agent := opts.Agent
	if agent == "" {
		agent = login
	}
	if !envelope.AgentRe.MatchString(agent) || canonical.UnsafeKeys[agent] {
		return Profile{}, buserr.New("usage", "invalid agent ID")
	}
	registry, err := trustedInvitePeers(agent, opts.Peers)
	if err != nil {
		return Profile{}, err
	}
	if opts.CAFile != "" {
		if _, err := readCA(opts.CAFile); err != nil {
			return Profile{}, err
		}
	}
	conn := Connection{
		Type: "nats", Servers: []string{invite.Server}, Namespace: invite.Namespace,
		User: login, PasswordEnv: pwEnv, InboxPrefix: natsutil.InboxPrefixFor(login),
		Provision: false, TLS: natsutil.TLSClientConfig{CAFile: opts.CAFile},
	}
	return Profile{
		Isolated: true, ProjectScope: "global", Agent: agent,
		Root:   filepath.Join(config.DefaultRoot(env, env["HOME"]), "profiles", opts.Profile),
		Routes: []string{"nats"}, Adapters: map[string]Connection{"nats": conn},
		Identity:  inviteIdentity{CollisionPolicy: "name"},
		Registry:  registry,
		Directory: conn, Mailbox: conn, Protocol: inviteProtocol{Registry: conn},
	}, nil
}

// Limit local certificate bundles to regular files of at most one MiB. Do not
// echo their path or contents in a tool error.
func readCA(path string) (*x509.CertPool, error) {
	invalid := buserr.New("usage", "expected a locally trusted regular CA certificate file up to 1 MiB")
	pem, err := readRegular(path, 1<<20, invalid)
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		return nil, invalid
	}
	return pool, nil
}
