package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

type registry struct {
	Agents map[string]struct{} `json:"agents"`
}
type authorityProfile struct {
	Agent     string                           `json:"agent"`
	Root      string                           `json:"root"`
	Scope     string                           `json:"project_scope"`
	Routes    []string                         `json:"routes"`
	Adapters  map[string]invitation.Connection `json:"adapters"`
	Directory invitation.Connection            `json:"directory"`
	Registry  registry                         `json:"registry"`
}

const passwordEnv = "AGENT_BUS_INVITE_PASSWORD"

func (s inventory) profiles() error {
	c := s.Host
	doc, e := invitation.Create(invitation.CreateOptions{Server: "tls://" + c.Listen, Namespace: c.Namespace, Room: c.Room})
	if e != nil {
		return e
	}
	peers := []string{}
	allowed := registry{Agents: make(map[string]struct{})}
	for _, p := range s.principals() {
		for _, id := range p.Agents {
			peers = append(peers, id)
			allowed.Agents[id] = struct{}{}
		}
	}
	if e = privateDir(c.file("profiles"), true); e != nil {
		return e
	}
	for _, id := range s.Host.local() {
		home := c.file("profiles", id)
		if e = privateDir(home, true); e != nil {
			return e
		}
		p, e := invitation.BuildProfile(map[string]string{"HOME": home}, invitation.JoinOptions{Invite: doc, Profile: id, TrustServer: doc.Server, Login: id, PasswordEnv: passwordEnv, Agent: id, Peers: peers, CAFile: c.file("certs", "ca.pem")})
		if e != nil {
			return e
		}
		p.Operator = &identity.OperatorInfo{Handle: c.Owner, Name: c.Owner, Source: "explicit"}
		if e = save(c.file("profiles", id, "config.json"), p); e != nil {
			return e
		}
	}
	if e = privateDir(c.file("profiles", "authority"), true); e != nil {
		return e
	}
	conn := invitation.Connection{Type: "nats", Servers: []string{doc.Server}, Namespace: c.Namespace, User: "authority", PasswordEnv: passwordEnv, InboxPrefix: natsutil.InboxPrefixFor("authority"), TLS: natsutil.TLSClientConfig{CAFile: c.file("certs", "ca.pem")}}
	return save(c.file("profiles", "authority", "config.json"), authorityProfile{Agent: "authority", Root: c.file("profiles", "authority", "state"), Scope: "global", Routes: []string{"nats"}, Adapters: map[string]invitation.Connection{"nats": conn}, Directory: conn, Registry: allowed})
}

type client struct {
	config         Config
	secrets        credentials
	binary         string
	hostDescriptor string
}

func (c client) command(ctx context.Context, id string, args ...string) *exec.Cmd {
	operatorMCP := id == c.config.Owner && len(args) == 1 && args[0] == "mcp"
	if id == c.config.Owner {
		args = append([]string{"--as-operator", "--agent", id}, args...)
	}
	cmd := exec.CommandContext(ctx, c.binary, args...)
	cmd.Dir = c.config.file("profiles", id)
	cmd.Env = []string{
		"HOME=" + cmd.Dir,
		"AGENT_BUS_CONFIG=" + c.config.file("profiles", id, "config.json"),
		"AGENT_BUS_HOST=cli",
		"AGENT_BUS_SESSION_ID=host-" + id,
		passwordEnv + "=" + c.secrets[id],
		"AGENT_BUS_INVITE_SERVER=tls://" + c.config.Listen,
	}
	// Only the explicit local operator session can see its host descriptor.
	// Never inherit a different descriptor or the caller's entire environment.
	if operatorMCP && c.hostDescriptor != "" {
		cmd.Env = append(cmd.Env, "AGENT_BUS_HOST_CONFIG="+c.hostDescriptor)
		if os.Getenv("AGENT_BUS_HOST_INVITES") == "1" {
			cmd.Env = append(cmd.Env, "AGENT_BUS_HOST_INVITES=1")
		}
	}
	return cmd
}

func (c client) as(ctx context.Context, id string, args []string) error {
	if !slices.Contains(c.config.local(), id) || len(args) == 0 {
		return errors.New("select a configured local identity and command")
	}
	switch args[0] {
	case "inbox", "send", "reply", "requests", "room", "wait", "watch", "timeouts", "ack", "records", "protocol":
	case "identity":
		if len(args) < 2 || !slices.Contains([]string{"show", "list", "status", "ensure", "presence"}, args[1]) {
			return errors.New("unsupported identity operation")
		}
	case "mcp":
		if len(args) != 1 {
			return errors.New("host-managed MCP sessions take no extra flags")
		}
	case "invite":
		if len(args) < 2 || args[1] != "status" {
			return errors.New("only invite status is available through this profile")
		}
	default:
		return errors.New("unsupported local messaging command")
	}
	for _, arg := range args[1:] {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--as-operator", "--agent", "--config", "--profile", "--host", "--session", "--scope", "--actor-kind", "--operator-name", "--operator-email", "--operator-handle":
			return errors.New("cannot override local identity")
		}
	}
	cmd := c.command(ctx, id, args...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	return cmd.Run()
}

func (c client) call(ctx context.Context, id string, args ...string) ([]byte, error) {
	single, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := c.command(single, id, append(args, "--json")...)
	cmd.Stderr = io.Discard
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if e := cmd.Run(); e != nil {
		return nil, errors.New("host messaging operation failed")
	}
	return buf.Bytes(), nil
}

type roomInfo struct {
	Name, Owner, State string
	Private            bool
}
type membership struct{ Address, Status string }

func (c client) ensureRoom(ctx context.Context, data []byte, invite []string) error {
	cfg := c.config
	var rooms []roomInfo
	if json.Unmarshal(data, &rooms) != nil {
		return errors.New("cannot list rooms as operator")
	}
	if !slices.ContainsFunc(rooms, func(r roomInfo) bool { return r.Name == cfg.Room }) {
		if _, e := c.call(ctx, cfg.Owner, "room", "create", cfg.Room, "--private"); e != nil {
			return errors.New("cannot create private room")
		}
	}
	data, e := c.call(ctx, cfg.Owner, "room", "show", cfg.Room)
	var r roomInfo
	if e != nil || json.Unmarshal(data, &r) != nil || r.Name != cfg.Room || r.Owner != cfg.Owner || r.State != "open" || !r.Private {
		return errors.New("room must be private, open and owned by configured operator")
	}
	roster, e := c.roster(ctx)
	if e != nil {
		return e
	}
	var targets []string
	// Restarting a host must not re-invite a former guest or override a
	// member's decision to leave. Only new guests and local agents qualify.
	for _, id := range append(slices.Clone(cfg.LocalAgents), invite...) {
		if roster[id] == "" {
			targets = append(targets, id)
		}
	}
	if len(targets) > 0 {
		args := append([]string{"room", "invite", cfg.Room}, targets...)
		if _, e = c.call(ctx, cfg.Owner, args...); e != nil {
			return errors.New("room invitation failed")
		}
	}
	for _, id := range cfg.LocalAgents {
		if roster[id] != "member" {
			if _, e = c.call(ctx, id, "room", "join", cfg.Room); e != nil {
				return errors.New("local agent could not join room")
			}
		}
	}
	final, e := c.roster(ctx)
	if e != nil {
		return e
	}
	for _, id := range cfg.local() {
		if final[id] != "member" {
			return errors.New("local room membership unconfirmed")
		}
	}
	for _, id := range invite {
		if final[id] != "member" && final[id] != "invited" {
			return errors.New("guest invitation unconfirmed")
		}
	}
	return nil
}

func (c client) roster(ctx context.Context) (map[string]string, error) {
	data, e := c.call(ctx, c.config.Owner, "room", "members", c.config.Room)
	var members []membership
	if e != nil || json.Unmarshal(data, &members) != nil {
		return nil, errors.New("cannot verify room roster")
	}
	result := make(map[string]string)
	for _, m := range members {
		result[m.Address] = m.Status
	}
	return result, nil
}
