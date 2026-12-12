package invitation

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// CheckOptions names an isolated profile and the independently confirmed
// settings to match before making the first live connection.
type CheckOptions struct {
	Profile     string `json:"profile"`
	TrustServer string `json:"trust_server"`
	PasswordEnv string `json:"password_env"`
}

// CheckResult describes the read-only probe. Its connection closes at return.
type CheckResult struct {
	Profile      string   `json:"profile"`
	Agent        string   `json:"agent"`
	Server       string   `json:"server"`
	Namespace    string   `json:"namespace"`
	Connected    bool     `json:"connected"`
	MailboxReady bool     `json:"mailbox_ready"`
	RoomJoined   bool     `json:"room_joined"`
	NextSteps    []string `json:"next_steps"`
}

// PasswordName and CAName narrow the inputs available to remote tool callers.
var (
	PasswordName = regexp.MustCompile(`^AGENT_BUS_INVITE_([A-Z][A-Z0-9_]{0,95}_)?PASSWORD$`)
	CAName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,119}\.(pem|crt)$`)
)

// Check opens only the verified broker, queries metadata for the selected
// mailbox and closes the connection. It never loads workspace config, registers
// a session, provisions resources, polls messages or changes active profiles.
func Check(ctx context.Context, env map[string]string, opts CheckOptions) (CheckResult, error) {
	if err := ctx.Err(); err != nil {
		return CheckResult{}, err
	}
	if !natsutil.ValidTLSServer(opts.TrustServer) || opts.TrustServer != env["AGENT_BUS_INVITE_SERVER"] {
		return CheckResult{}, buserr.New("usage", "set AGENT_BUS_INVITE_SERVER in the trusted MCP host to the independently verified broker address")
	}
	if !PasswordName.MatchString(opts.PasswordEnv) {
		return CheckResult{}, buserr.New("usage", "expected a dedicated invitation password variable name")
	}
	pw := env[opts.PasswordEnv]
	if pw == "" {
		return CheckResult{}, buserr.New("usage", "configure the dedicated invitation password variable in the MCP host through a secret manager")
	}
	doc, err := checkedProfile(env, opts)
	if err != nil {
		return CheckResult{}, err
	}
	conn := doc.Mailbox
	probe := natsutil.MailboxProbe{
		Server: opts.TrustServer, Agent: doc.Agent, User: conn.User, Password: pw,
	}
	if conn.TLS.CAFile != "" {
		probe.RootCAs, err = readCA(conn.TLS.CAFile)
		if err != nil {
			return CheckResult{}, err
		}
	}
	if err := natsutil.ProbeMailbox(ctx, probe); err != nil {
		return CheckResult{}, err
	}
	return CheckResult{
		Profile: opts.Profile, Agent: doc.Agent, Server: opts.TrustServer, Namespace: conn.Namespace,
		Connected: true, MailboxReady: true,
		NextSteps: []string{
			"Reconnect this MCP client with AGENT_BUS_PROFILE=" + opts.Profile + " and run status to verify the selected identity.",
			"After the owner grants this mailbox access with room_invite, use room_join in that session.",
		},
	}, nil
}

func checkedProfile(env map[string]string, opts CheckOptions) (Profile, error) {
	const maxProfileSize = 1 << 20
	invalid := buserr.New("bad_config", "expected an isolated invitation profile matching the verified server and password variable")
	if !config.ProfileRe.MatchString(opts.Profile) {
		return Profile{}, invalid
	}
	userConfig, err := config.TargetUserConfigPath(env, "")
	if err != nil {
		return Profile{}, invalid
	}
	path, err := config.ProfileConfigPath(userConfig, opts.Profile)
	if err != nil {
		return Profile{}, invalid
	}
	data, err := readRegular(path, maxProfileSize, invalid)
	var doc Profile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&doc) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || !doc.validForProbe(opts) {
		return Profile{}, invalid
	}
	if ca := doc.Mailbox.TLS.CAFile; ca != "" {
		name := filepath.Base(ca)
		if !filepath.IsLocal(name) || !CAName.MatchString(name) || ca != filepath.Join(filepath.Dir(userConfig), name) {
			return Profile{}, invalid
		}
	}
	return doc, nil
}

// All four connections must describe the same mailbox owner and TLS peer.
func (p Profile) validForProbe(opts CheckOptions) bool {
	if !p.Isolated || p.ProjectScope != "global" || p.Identity.CollisionPolicy != "name" ||
		!envelope.AgentRe.MatchString(p.Agent) || canonical.UnsafeKeys[p.Agent] ||
		len(p.Adapters) != 1 || !slices.Equal(p.Routes, []string{"nats"}) {
		return false
	}
	c := p.Mailbox
	if !reflect.DeepEqual(c, p.Adapters["nats"]) || !reflect.DeepEqual(c, p.Directory) || !reflect.DeepEqual(c, p.Protocol.Registry) {
		return false
	}
	return c.Type == "nats" && !c.Provision && slices.Equal(c.Servers, []string{opts.TrustServer}) &&
		c.PasswordEnv == opts.PasswordEnv && personalLogin(c.User) && c.InboxPrefix == natsutil.InboxPrefixFor(c.User) &&
		natsutil.NamespaceRe.MatchString(c.Namespace) && !c.TLS.Insecure && c.TLS.CertFile == "" && c.TLS.KeyFile == ""
}
