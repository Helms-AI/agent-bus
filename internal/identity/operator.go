package identity

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	ActorKindAgent    = "agent"
	ActorKindOperator = "operator"

	PresenceActive  = "active"
	PresenceViewing = "viewing"

	maxOperatorNameRunes = 120
	maxOperatorEmailLen  = 254
)

var (
	// OperatorHandleRe enforces safe, lowercase, URL/slug-safe human operator handles.
	OperatorHandleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// OperatorEmailRe enforces basic structural email validity (opt-in only).
	OperatorEmailRe = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]{2,}$`)
)

// OperatorInfo identifies the human operator behind an operator session or an AI agent session.
// Signed inside SessionData (`DirRowTag`) so peers can cryptographically verify operator identity.
type OperatorInfo struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
	Email  string `json:"email,omitempty"`
	Source string `json:"source,omitempty"` // explicit | git | env
}

// GitOperatorDefaults holds candidate operator defaults inferred from local git configuration.
// These defaults pre-fill interactive setup or `--from-git` explicit opt-in; email is opt-in only.
type GitOperatorDefaults struct {
	Name        string `json:"name,omitempty"`
	Handle      string `json:"handle,omitempty"`
	Email       string `json:"email,omitempty"`
	HasGitName  bool   `json:"has_git_name"`
	HasGitEmail bool   `json:"has_git_email"`
}

// NormalizeActorKind validates and canonicalizes an actor kind (`agent` | `operator`).
func NormalizeActorKind(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", ActorKindAgent:
		return ActorKindAgent, nil
	case ActorKindOperator, "human", "person":
		return ActorKindOperator, nil
	default:
		return "", buserr.New("usage", fmt.Sprintf("invalid actor_kind %q (expected agent or operator)", raw))
	}
}

// NormalizePresence validates and canonicalizes a session presence state (`active` | `viewing`).
func NormalizePresence(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return "", nil
	case PresenceActive:
		return PresenceActive, nil
	case PresenceViewing, "observing", "observer", "watch":
		return PresenceViewing, nil
	default:
		return "", buserr.New("usage", fmt.Sprintf("invalid presence %q (expected active or viewing)", raw))
	}
}

// DeriveOperatorHandle builds a valid lowercase operator handle from a display name or email.
func DeriveOperatorHandle(name, email string) string {
	for _, candidate := range []string{name, emailLocalPart(email)} {
		h := slugifyOperatorHandle(candidate)
		if OperatorHandleRe.MatchString(h) {
			return h
		}
	}
	return ""
}

func emailLocalPart(email string) string {
	email = strings.TrimSpace(email)
	if local, _, ok := strings.Cut(email, "@"); ok {
		return local
	}
	return ""
}

func slugifyOperatorHandle(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevSep = false
		case r == '.' || r == '_' || r == '-':
			if b.Len() > 0 && !prevSep {
				b.WriteRune(r)
				prevSep = true
			}
		default:
			if b.Len() > 0 && !prevSep {
				b.WriteByte('-')
				prevSep = true
			}
		}
	}
	out := strings.Trim(b.String(), "-._")
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-._")
	}
	return out
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidateOperator validates and returns a normalized copy of an OperatorInfo.
// Every configured field must hold a valid value for its data type and contain no secret patterns.
func ValidateOperator(in *OperatorInfo) (*OperatorInfo, error) {
	if in == nil {
		return nil, buserr.New("invalid_operator", "operator identity is required")
	}
	handle := strings.ToLower(strings.TrimSpace(in.Handle))
	if !OperatorHandleRe.MatchString(handle) {
		return nil, buserr.New("invalid_operator", fmt.Sprintf("invalid operator handle %q (must match %s)", in.Handle, OperatorHandleRe.String()))
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > maxOperatorNameRunes || hasControlChars(name) {
		return nil, buserr.New("invalid_operator", "operator name must be 1..120 printable characters without control characters")
	}
	if hits := secrets.Scan(name); len(hits) > 0 {
		return nil, buserr.New("secret_detected", fmt.Sprintf("operator name matches secret rule %s", hits[0]))
	}
	email := strings.TrimSpace(in.Email)
	if email != "" {
		if len(email) > maxOperatorEmailLen || hasControlChars(email) || !OperatorEmailRe.MatchString(email) {
			return nil, buserr.New("invalid_operator", fmt.Sprintf("invalid operator email %q", in.Email))
		}
		if hits := secrets.Scan(email); len(hits) > 0 {
			return nil, buserr.New("secret_detected", fmt.Sprintf("operator email matches secret rule %s", hits[0]))
		}
	}
	src := strings.ToLower(strings.TrimSpace(in.Source))
	switch src {
	case "", "explicit", "git", "env":
		if src == "" {
			src = "explicit"
		}
	default:
		return nil, buserr.New("invalid_operator", fmt.Sprintf("invalid operator source %q", in.Source))
	}
	return &OperatorInfo{
		Handle: handle,
		Name:   name,
		Email:  email,
		Source: src,
	}, nil
}

// CloneOperator returns a deep copy of op (or nil).
func CloneOperator(op *OperatorInfo) *OperatorInfo {
	if op == nil {
		return nil
	}
	cp := *op
	return &cp
}

// OperatorFromMap parses and validates an OperatorInfo from a generic config map.
// Returns (nil, nil) when raw is nil or an empty map.
func OperatorFromMap(raw any) (*OperatorInfo, error) {
	if raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, buserr.New("bad_config", "operator config must be an object")
	}
	if len(m) == 0 {
		return nil, nil
	}
	handle, _ := m["handle"].(string)
	name, _ := m["name"].(string)
	email, _ := m["email"].(string)
	source, _ := m["source"].(string)
	return ValidateOperator(&OperatorInfo{
		Handle: handle,
		Name:   name,
		Email:  email,
		Source: source,
	})
}

// OperatorToMap converts a validated OperatorInfo into a clean JSON-serializable map.
func OperatorToMap(op *OperatorInfo) map[string]any {
	if op == nil {
		return nil
	}
	out := map[string]any{
		"handle": op.Handle,
		"name":   op.Name,
	}
	if op.Email != "" {
		out["email"] = op.Email
	}
	if op.Source != "" {
		out["source"] = op.Source
	}
	return out
}

// OperatorFromEnv reads explicit operator overrides from AGENT_BUS_OPERATOR_* env vars.
// Returns (nil, nil) when no operator env vars are set.
func OperatorFromEnv(env map[string]string) (*OperatorInfo, error) {
	if len(env) == 0 {
		return nil, nil
	}
	handle := strings.TrimSpace(env["AGENT_BUS_OPERATOR_HANDLE"])
	name := strings.TrimSpace(env["AGENT_BUS_OPERATOR_NAME"])
	email := strings.TrimSpace(env["AGENT_BUS_OPERATOR_EMAIL"])
	if handle == "" && name == "" && email == "" {
		return nil, nil
	}
	if handle == "" && name != "" {
		handle = DeriveOperatorHandle(name, email)
	}
	if name == "" && handle != "" {
		name = handle
	}
	return ValidateOperator(&OperatorInfo{
		Handle: handle,
		Name:   name,
		Email:  email,
		Source: "env",
	})
}

// InferOperatorFromGit queries local git config (`user.name`, `user.email`) safely
// to pre-fill interactive setup defaults without publishing anything automatically.
func InferOperatorFromGit(cwd string, env map[string]string) GitOperatorDefaults {
	var out GitOperatorDefaults
	readGit := func(key string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "config", "--get", key)
		if cwd != "" {
			cmd.Dir = cwd
		}
		if env != nil {
			envList := make([]string, 0, len(env))
			for k, v := range env {
				envList = append(envList, k+"="+v)
			}
			cmd.Env = envList
		} else {
			cmd.Env = os.Environ()
		}
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil {
			return ""
		}
		return strings.TrimSpace(stdout.String())
	}

	if name := readGit("user.name"); name != "" && !hasControlChars(name) && utf8.RuneCountInString(name) <= maxOperatorNameRunes {
		out.Name = name
		out.HasGitName = true
	}
	if email := readGit("user.email"); email != "" && len(email) <= maxOperatorEmailLen && OperatorEmailRe.MatchString(email) {
		out.Email = email
		out.HasGitEmail = true
	}
	out.Handle = DeriveOperatorHandle(out.Name, out.Email)
	return out
}
