// Package natsutil implements canonical NATS subjects, hex agent tokens,
// least-privilege broker ACL grants, deployment configuration rendering,
// JetStream stream provisioning, and pooled TLS-aware NATS clients.
package natsutil

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

const (
	DefaultNamespace       = "bus"
	DefaultMailboxBucket   = "AGENT_BUS_MAILBOX"
	DefaultIdentityBucket  = "AGENT_BUS_IDENTITIES"
	DefaultProtocolBucket  = "AGENT_BUS_PROTOCOL"
	DefaultNonceMaxAgeNS   = int64(90_000_000_000) // 90 seconds
)

var (
	NamespaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	BucketRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	hexRe       = regexp.MustCompile(`^[0-9a-f]+$`)
)

// NamespaceSubjects enumerates canonical NATS subject prefixes and JetStream stream names.
type NamespaceSubjects struct {
	Namespace string `json:"namespace"`
	Stream    string `json:"stream"`
	Events    string `json:"events"`
	RPC       string `json:"rpc"`
	Reply     string `json:"reply"`
	Wake      string `json:"wake"`
	Presence  string `json:"presence"`
}

// ValidateNamespace checks namespace naming rules.
func ValidateNamespace(ns string) (string, error) {
	if ns == "" {
		ns = DefaultNamespace
	}
	if !NamespaceRe.MatchString(ns) {
		return "", errors.New("bad_config", fmt.Sprintf("namespace %q is not a valid name", ns))
	}
	return ns, nil
}

// Subjects computes canonical JetStream stream and core subject prefixes for namespace.
func Subjects(namespace string) (NamespaceSubjects, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return NamespaceSubjects{}, err
	}
	return NamespaceSubjects{
		Namespace: ns,
		Stream:    "ABUS_" + ns,
		Events:    ns + ".events",
		RPC:       ns + ".rpc.",
		Reply:     ns + ".reply.",
		Wake:      ns + ".wake.",
		Presence:  ns + ".presence.",
	}, nil
}

// PresenceSubject returns the ephemeral core-NATS presence subject `<ns>.presence.<room>`.
func PresenceSubject(namespace, room string) (string, error) {
	sub, err := Subjects(namespace)
	if err != nil {
		return "", err
	}
	r := strings.TrimSpace(room)
	if r == "" || len(r) > 80 || strings.ContainsAny(r, " \t\r\n.*>") {
		return "", errors.New("usage", fmt.Sprintf("invalid presence room %q", room))
	}
	return sub.Presence + r, nil
}

// EventStreamConfig returns the canonical `ABUS_<ns>` JetStream stream definition.
func EventStreamConfig(namespace string) (map[string]any, error) {
	sub, err := Subjects(namespace)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"name":              sub.Stream,
		"subjects":          []string{sub.Events},
		"storage":           "file",
		"retention":         "limits",
		"discard":           "new",
		"deny_delete":       true,
		"deny_purge":        true,
		"allow_rollup_hdrs": false,
		"allow_msg_ttl":     false,
	}, nil
}

// NonceStreamConfig returns the canonical `ABNONCE_<ns>` replay-nonce stream definition.
func NonceStreamConfig(namespace string) (map[string]any, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"name":              "ABNONCE_" + ns,
		"subjects":          []string{ns + ".nonces.*"},
		"storage":           "file",
		"max_age_ns":        DefaultNonceMaxAgeNS,
		"retention":         "limits",
		"discard":           "new",
		"deny_delete":       true,
		"deny_purge":        true,
		"allow_rollup_hdrs": false,
		"allow_msg_ttl":     false,
	}, nil
}

// AgentToken encodes an agent/endpoint ID into lowercase UTF-8 hex for safe single-token NATS subjects.
func AgentToken(agent string) string {
	return hex.EncodeToString([]byte(agent))
}

// TokenAgent decodes a lowercase hex agent token back to UTF-8 string.
func TokenAgent(tok string) (string, bool) {
	if tok == "" || len(tok)%2 != 0 || !hexRe.MatchString(tok) {
		return "", false
	}
	b, err := hex.DecodeString(tok)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// CursorFor formats a numeric JetStream stream sequence into a 16-digit zero-padded cursor.
func CursorFor(seq uint64) string {
	return fmt.Sprintf("%016d", seq)
}

// ParseCursor parses a 16-digit zero-padded cursor into numeric sequence.
func ParseCursor(cursor string) (uint64, bool) {
	if strings.TrimSpace(cursor) == "" {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(cursor); i++ {
		c := cursor[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
	}
	return v, true
}

// MailboxBucketNames holds per-agent mailbox and shared record KV bucket names.
type MailboxBucketNames struct {
	Mailbox string `json:"mailbox"`
	Records string `json:"records"`
}

// MailboxBuckets returns canonical KV bucket names for an agent mailbox.
func MailboxBuckets(baseBucket, agent string) MailboxBucketNames {
	if baseBucket == "" {
		baseBucket = DefaultMailboxBucket
	}
	sum := crypto.SHA256Hex([]byte(agent))[:32]
	return MailboxBucketNames{
		Mailbox: fmt.Sprintf("%s_%s", baseBucket, sum),
		Records: fmt.Sprintf("%s_RECORDS", baseBucket),
	}
}

// ExtensionPackageBucketNames holds JetStream KV and Object Store bucket names
// for persisted deployable extension packages and ExtensionSupervisor coordination.
type ExtensionPackageBucketNames struct {
	Registry   string `json:"registry"`
	Blobs      string `json:"blobs"`
	State      string `json:"state"`
	Leases     string `json:"leases"`
	Checkpoint string `json:"checkpoint"`
	DLQ        string `json:"dlq"`
}

// ExtensionPackageBuckets computes canonical JetStream KV and Object Store bucket names
// (`ABEXT_REGISTRY_<ns>`, `ABEXT_BLOBS_<ns>`, `ABEXT_STATE_<ns>`, `ABEXT_LEASES_<ns>`,
// `ABEXT_CHECKPOINT_<ns>`, `ABEXT_DLQ_<ns>`) for deployable extensions and supervisor state.
func ExtensionPackageBuckets(namespace string) (ExtensionPackageBucketNames, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	return ExtensionPackageBucketNames{
		Registry:   "ABEXT_REGISTRY_" + ns,
		Blobs:      "ABEXT_BLOBS_" + ns,
		State:      "ABEXT_STATE_" + ns,
		Leases:     "ABEXT_LEASES_" + ns,
		Checkpoint: "ABEXT_CHECKPOINT_" + ns,
		DLQ:        "ABEXT_DLQ_" + ns,
	}, nil
}

// ReactionBucket computes the canonical JetStream KV bucket name (`ABREACT_<ns>`)
// storing durable per-envelope Slack-style reactions for namespace.
func ReactionBucket(namespace string) (string, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return "", err
	}
	return "ABREACT_" + ns, nil
}

// LiveBucketNames holds JetStream KV bucket names for distributed live gateway state.
type LiveBucketNames struct {
	Passes    string `json:"passes"`
	Positions string `json:"positions"`
}

// LiveBuckets computes canonical JetStream KV bucket names
// (`ABLIVE_PASSES_<ns>` and `ABLIVE_POS_<ns>`) for the live gateway.
func LiveBuckets(namespace string) (LiveBucketNames, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return LiveBucketNames{}, err
	}
	return LiveBucketNames{
		Passes:    "ABLIVE_PASSES_" + ns,
		Positions: "ABLIVE_POS_" + ns,
	}, nil
}

// ExtensionControlSubject returns the Control Bus Request-Reply subject `<ns>.ext.ctrl.<name>.<op>`.
func ExtensionControlSubject(namespace, name, op string) (string, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return "", err
	}
	n := strings.TrimSpace(name)
	o := strings.TrimSpace(op)
	if n == "" || strings.ContainsAny(n, " \t\r\n.*>") || o == "" || strings.ContainsAny(o, " \t\r\n.*>") {
		return "", errors.New("usage", "invalid extension control subject segment")
	}
	return fmt.Sprintf("%s.ext.ctrl.%s.%s", ns, n, o), nil
}

// ExtensionControlWildcard returns the Control Bus subscription wildcard `<ns>.ext.ctrl.*.*`.
func ExtensionControlWildcard(namespace string) (string, error) {
	ns, err := ValidateNamespace(namespace)
	if err != nil {
		return "", err
	}
	return ns + ".ext.ctrl.*.*", nil
}
