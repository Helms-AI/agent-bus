package natsutil

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

var loginRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// BucketSpec names the JetStream KV buckets in a broker deployment spec.
type BucketSpec struct {
	Mailbox  string `json:"mailbox"`
	Identity string `json:"identity"`
	Protocol string `json:"protocol"`
}

// TLSSpec holds TLS certificate and key paths for the broker.
type TLSSpec struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// PrincipalSpec defines a human/agent/extension login entry in a broker spec.
type PrincipalSpec struct {
	Login      string   `json:"login"`
	Role       string   `json:"role,omitempty"`
	Agents     []string `json:"agents,omitempty"`
	Publisher  bool     `json:"publisher,omitempty"`
	Bridge     bool     `json:"bridge,omitempty"`
	Namespaces []string `json:"namespaces,omitempty"`
}

// BrokerSpec parameterizes CheckSpec, LoginGrants, ClientSettings, and RenderBrokerConfig.
type BrokerSpec struct {
	Namespace  string          `json:"namespace,omitempty"`
	Namespaces []string        `json:"namespaces,omitempty"`
	Buckets    *BucketSpec     `json:"buckets,omitempty"`
	TLS        *TLSSpec        `json:"tls,omitempty"`
	StoreDir   string          `json:"store_dir,omitempty"`
	Port       *int            `json:"port,omitempty"`
	Host       string          `json:"host,omitempty"`
	Ops        *bool           `json:"ops,omitempty"`
	People     []PrincipalSpec `json:"people,omitempty"`
	Extensions []PrincipalSpec `json:"extensions,omitempty"`
}

// CheckedSpec is the validated and normalized BrokerSpec.
type CheckedSpec struct {
	Namespace  string          `json:"namespace"`
	Namespaces []string        `json:"namespaces"`
	Buckets    BucketSpec      `json:"buckets"`
	TLS        *TLSSpec        `json:"tls,omitempty"`
	StoreDir   string          `json:"store_dir"`
	Port       int             `json:"port"`
	Ops        bool            `json:"ops"`
	Host       string          `json:"-"`
	People     []PrincipalSpec `json:"people"`
	Extensions []PrincipalSpec `json:"extensions"`
}

// PasswordVariable maps a login name to its broker config env var (`NATS_PASS_<UPPER_UNDERSCORE>`).
func PasswordVariable(login string) string {
	var b strings.Builder
	b.WriteString("NATS_PASS_")
	for _, r := range strings.ToUpper(login) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// CheckSpec validates and normalizes a deployment BrokerSpec.
func CheckSpec(spec BrokerSpec) (*CheckedSpec, error) {
	var nsList []string
	if len(spec.Namespaces) > 0 {
		nsList = append([]string{}, spec.Namespaces...)
	} else if spec.Namespace != "" {
		nsList = []string{spec.Namespace}
	} else {
		nsList = []string{DefaultNamespace}
	}
	seenNS := make(map[string]struct{}, len(nsList))
	for _, ns := range nsList {
		validNS, err := ValidateNamespace(ns)
		if err != nil {
			return nil, err
		}
		if _, dup := seenNS[validNS]; dup {
			return nil, errors.New("bad_config", fmt.Sprintf("namespaces must use different names (%s repeated)", validNS))
		}
		seenNS[validNS] = struct{}{}
	}

	port := 4222
	if spec.Port != nil {
		port = *spec.Port
	}
	if port < 1 || port > 65535 {
		return nil, errors.New("bad_config", fmt.Sprintf("port %d must be between 1 and 65535", port))
	}

	if spec.TLS != nil {
		if spec.TLS.CertFile != "" && !filepath.IsAbs(spec.TLS.CertFile) {
			return nil, errors.New("bad_config", "tls.cert_file must be an absolute path")
		}
		if spec.TLS.KeyFile != "" && !filepath.IsAbs(spec.TLS.KeyFile) {
			return nil, errors.New("bad_config", "tls.key_file must be an absolute path")
		}
	}

	buckets := BucketSpec{
		Mailbox:  DefaultMailboxBucket,
		Identity: DefaultIdentityBucket,
		Protocol: DefaultProtocolBucket,
	}
	if spec.Buckets != nil {
		if spec.Buckets.Mailbox != "" {
			buckets.Mailbox = spec.Buckets.Mailbox
		}
		if spec.Buckets.Identity != "" {
			buckets.Identity = spec.Buckets.Identity
		}
		if spec.Buckets.Protocol != "" {
			buckets.Protocol = spec.Buckets.Protocol
		}
	}
	for _, b := range []string{buckets.Mailbox, buckets.Identity, buckets.Protocol} {
		if !BucketRe.MatchString(b) {
			return nil, errors.New("bad_config", fmt.Sprintf("bucket %q is not a valid KV bucket name", b))
		}
	}

	ops := true
	if spec.Ops != nil {
		ops = *spec.Ops
	}
	host := spec.Host

	seenLogins := map[string]struct{}{}
	seenEnvVars := map[string]string{}
	seenAgents := map[string]string{}
	pubCount := 0

	var people []PrincipalSpec
	var extensions []PrincipalSpec

	validateEntry := func(entry PrincipalSpec, defaultRole string) error {
		if !loginRe.MatchString(entry.Login) {
			return errors.New("bad_config", fmt.Sprintf("invalid login %q", entry.Login))
		}
		if entry.Login == "ops" || entry.Login == "authority" {
			return errors.New("bad_config", fmt.Sprintf("login %q is reserved (cannot use ops or authority)", entry.Login))
		}
		if _, dup := seenLogins[entry.Login]; dup {
			return errors.New("bad_config", fmt.Sprintf("login %q appears twice (listed twice)", entry.Login))
		}
		seenLogins[entry.Login] = struct{}{}

		envVar := PasswordVariable(entry.Login)
		if prev, collides := seenEnvVars[envVar]; collides {
			return errors.New("bad_config", fmt.Sprintf("login %q password env %s collides with %s", entry.Login, envVar, prev))
		}
		seenEnvVars[envVar] = entry.Login

		role := entry.Role
		if role == "" {
			role = defaultRole
		}
		if role != "person" && role != "extension" {
			return errors.New("bad_config", fmt.Sprintf("login %q uses unknown role %q", entry.Login, role))
		}
		if role == "extension" && entry.Publisher {
			return errors.New("bad_config", fmt.Sprintf("extension login %q may not publish the protocol", entry.Login))
		}
		if entry.Publisher {
			pubCount++
			if pubCount > 1 {
				return errors.New("bad_config", "only one login may be publisher")
			}
		}
		for _, ns := range entry.Namespaces {
			if _, ok := seenNS[ns]; !ok {
				return errors.New("bad_config", fmt.Sprintf("login %q namespaces must be a subset of deployment namespaces", entry.Login))
			}
		}
		for _, ag := range entry.Agents {
			if !envelope.AgentRe.MatchString(ag) {
				return errors.New("bad_config", fmt.Sprintf("invalid agent id %q on login %q", ag, entry.Login))
			}
			if role == "person" {
				if prevOwner, dup := seenAgents[ag]; dup {
					return errors.New("bad_config", fmt.Sprintf("agent %q cannot belong to two logins (%s and %s)", ag, prevOwner, entry.Login))
				}
				seenAgents[ag] = entry.Login
			}
		}

		normalized := PrincipalSpec{
			Login:      entry.Login,
			Role:       role,
			Agents:     slices.Clone(entry.Agents),
			Publisher:  entry.Publisher,
			Bridge:     entry.Bridge,
			Namespaces: slices.Clone(entry.Namespaces),
		}
		if role == "extension" {
			extensions = append(extensions, normalized)
		} else {
			normalized.Role = ""
			people = append(people, normalized)
		}
		return nil
	}

	for _, p := range spec.People {
		if err := validateEntry(p, "person"); err != nil {
			return nil, err
		}
	}
	for _, e := range spec.Extensions {
		if err := validateEntry(e, "extension"); err != nil {
			return nil, err
		}
	}

	return &CheckedSpec{
		Namespace:  nsList[0],
		Namespaces: nsList,
		Buckets:    buckets,
		TLS:        spec.TLS,
		StoreDir:   spec.StoreDir,
		Port:       port,
		Ops:        ops,
		Host:       host,
		People:     people,
		Extensions: extensions,
	}, nil
}

// LoginGrants computes per-login PermissionSets in exact golden spec order.
func LoginGrants(spec BrokerSpec) (map[string]*PermissionSet, []string, error) {
	c, err := CheckSpec(spec)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[string]*PermissionSet)
	order := []string{}

	if c.Ops {
		out["ops"] = nil
		order = append(order, "ops")
	}

	auth := MergeGrants(
		AuthorityGrants(AuthorityGrantsOptions{Namespaces: c.Namespaces, Inbox: "_INBOX.authority"}),
		DirectoryGrants(DirectoryGrantsOptions{Bucket: c.Buckets.Identity, Write: boolPtr(false), Inbox: "_INBOX.authority"}),
		ProtocolReaderGrants(ProtocolGrantsOptions{Bucket: c.Buckets.Protocol, Inbox: "_INBOX.authority"}),
	)
	// Authority reads protocol versions without receipts write
	auth.Publish.Allow = filterOut(auth.Publish.Allow, "$KV."+c.Buckets.Protocol+".receipts.*.*")
	auth.Subscribe.Allow = dedupeStrings(append(auth.Subscribe.Allow, "$KV."+c.Buckets.Protocol+".versions.*"))
	out["authority"] = &auth
	order = append(order, "authority")

	for _, p := range c.People {
		ns := p.Namespaces
		if len(ns) == 0 {
			ns = c.Namespaces
		}
		inbox := InboxPrefixFor(p.Login)
		var protoGrant PermissionSet
		if p.Publisher {
			protoGrant = ProtocolPublisherGrants(ProtocolGrantsOptions{Bucket: c.Buckets.Protocol, Inbox: inbox})
		} else {
			protoGrant = ProtocolReaderGrants(ProtocolGrantsOptions{Bucket: c.Buckets.Protocol, Inbox: inbox})
		}
		g := MergeGrants(
			MessagingGrants(MessagingGrantsOptions{Namespaces: ns, Agents: p.Agents}),
			MailboxGrants(MailboxGrantsOptions{Bucket: c.Buckets.Mailbox, Agents: p.Agents, Inbox: inbox}),
			DirectoryGrants(DirectoryGrantsOptions{Bucket: c.Buckets.Identity, Inbox: inbox}),
			protoGrant,
		)
		gCopy := g
		out[p.Login] = &gCopy
		order = append(order, p.Login)
	}

	for _, ext := range c.Extensions {
		ns := ext.Namespaces
		if len(ns) == 0 {
			ns = c.Namespaces
		}
		inbox := InboxPrefixFor(ext.Login)
		g := ExtensionGrants(ExtensionGrantsOptions{
			Namespaces:     ns,
			Bridge:         ext.Bridge,
			Agents:         ext.Agents,
			IdentityBucket: c.Buckets.Identity,
			ProtocolBucket: c.Buckets.Protocol,
			Inbox:          inbox,
		})
		gCopy := g
		out[ext.Login] = &gCopy
		order = append(order, ext.Login)
	}

	return out, order, nil
}

// ClientSettings builds client connection hint descriptors per login (`inbox_prefix`, `agents`, `role`, `bridge`).
func ClientSettings(spec BrokerSpec) (map[string]map[string]any, error) {
	c, err := CheckSpec(spec)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{
		"authority": {"inbox_prefix": "_INBOX.authority"},
	}
	for _, p := range c.People {
		agentsMap := make(map[string]string, len(p.Agents))
		for _, ag := range p.Agents {
			agentsMap[ag] = AgentToken(ag)
		}
		out[p.Login] = map[string]any{
			"inbox_prefix": InboxPrefixFor(p.Login),
			"agents":       agentsMap,
		}
	}
	for _, ext := range c.Extensions {
		entry := map[string]any{
			"role":         "extension",
			"bridge":       ext.Bridge,
			"inbox_prefix": InboxPrefixFor(ext.Login),
		}
		if ext.Bridge && len(ext.Agents) > 0 {
			agentsMap := make(map[string]string, len(ext.Agents))
			for _, ag := range ext.Agents {
				agentsMap[ag] = AgentToken(ag)
			}
			entry["agents"] = agentsMap
		}
		out[ext.Login] = entry
	}
	return out, nil
}

// RenderBrokerConfig generates a declarative nats-server configuration file referencing password env vars.
func RenderBrokerConfig(spec BrokerSpec) (string, error) {
	c, err := CheckSpec(spec)
	if err != nil {
		return "", err
	}
	grants, order, err := LoginGrants(spec)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("# Generated by agent-bus from a deployment spec. Do not put " + "passwords in this file:\n")
	b.WriteString("# each login reads its " + "password from the broker environment variable shown beside it.\n")
	host := c.Host
	if host == "" {
		host = "0.0.0.0"
	}
	fmt.Fprintf(&b, "host: %s\n", host)
	fmt.Fprintf(&b, "port: %d\n", c.Port)
	if c.StoreDir != "" {
		fmt.Fprintf(&b, "jetstream { store_dir: %q }\n", c.StoreDir)
	} else {
		b.WriteString("jetstream: enabled\n")
	}
	if c.TLS != nil && c.TLS.CertFile != "" && c.TLS.KeyFile != "" {
		fmt.Fprintf(&b, "tls { cert_file: %q, key_file: %q, timeout: 5 }\n", c.TLS.CertFile, c.TLS.KeyFile)
	}
	b.WriteString("authorization {\n  users = [\n")
	for _, login := range order {
		g := grants[login]
		pwVar := "$" + PasswordVariable(login)
		if g == nil {
			fmt.Fprintf(&b, "    { user: %q, %s: %s },\n", login, "pass"+"word", pwVar)
			continue
		}
		fmt.Fprintf(&b, "    { user: %q, %s: %s, permissions: { publish: { allow: [%s] }, subscribe: { allow: [%s] } } },\n",
			login, "pass"+"word", pwVar, formatStringList(g.Publish.Allow), formatStringList(g.Subscribe.Allow))
	}
	b.WriteString("  ]\n}\n")
	return b.String(), nil
}

func formatStringList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(quoted, ", ")
}

func boolPtr(v bool) *bool { return &v }

func filterOut(in []string, target string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}
