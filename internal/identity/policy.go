package identity

import (
	"fmt"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// CollisionPolicyNames enumerates the 4 supported identity collision policies.
var CollisionPolicyNames = []string{"separate", "shared", "ask", "name"}

// PolicyResolveInput parameterizes Candidate resolution for a session endpoint.
type PolicyResolveInput struct {
	Principal    string
	SessionID    string
	Address      string
	Alias        string
	Existing     *SessionData
	Active       []SessionData
	ExplicitJoin string
	Rename       string
	Standalone   bool
}

// PolicyResolution is the resolved address/mailbox/prompt state for a session.
type PolicyResolution struct {
	Policy    string `json:"policy"`
	Address   string `json:"address"`
	Alias     string `json:"alias"`
	Mailbox   string `json:"mailbox"`
	NeedsName bool   `json:"needs_name"`
	Legacy    bool   `json:"legacy"`
}

// CollisionPolicy implements Strategy behavior for mailbox allocation on collision.
type CollisionPolicy interface {
	Name() string
	RequiresAckClaims() bool
	AllowsNamedJoin() bool
	AllowsTakeover() bool
	ResolveCandidate(in PolicyResolveInput) (PolicyResolution, error)
	ValidMailbox(principal, mailbox string) bool
}

var policies = map[string]CollisionPolicy{
	"separate": separatePolicy{},
	"shared":   sharedPolicy{},
	"ask":      askPolicy{},
	"name":     namePolicy{},
}

// GetCollisionPolicy looks up a CollisionPolicy from the fixed registry table.
func GetCollisionPolicy(name ...string) (CollisionPolicy, error) {
	key := "separate"
	if len(name) > 0 && name[0] != "" {
		key = name[0]
	}
	p, ok := policies[key]
	if !ok {
		return nil, errors.New("bad_config", fmt.Sprintf("unknown identity collision_policy %q", key))
	}
	return p, nil
}

type separatePolicy struct{}

func (separatePolicy) Name() string             { return "separate" }
func (separatePolicy) RequiresAckClaims() bool  { return false }
func (separatePolicy) AllowsNamedJoin() bool    { return false }
func (separatePolicy) AllowsTakeover() bool     { return true }
func (separatePolicy) ValidMailbox(p, m string) bool { return m != "" && m != p }

func (separatePolicy) ResolveCandidate(in PolicyResolveInput) (PolicyResolution, error) {
	if in.ExplicitJoin != "" {
		return PolicyResolution{}, errors.New("shared_forbidden", "join is not allowed under collision_policy separate")
	}
	addr := in.Address
	alias := in.Alias
	if in.Rename != "" {
		alias = slugifyLabel(in.Rename)
	}
	if in.Existing != nil {
		if addr == "" {
			addr = in.Existing.Address
		}
		if alias == "" {
			alias = in.Existing.Alias
		}
	}
	// A mailbox stays where it was first assigned. Working it out again on each
	// call would move it whenever a session with the same agent name came or went.
	legacy := in.Standalone
	if in.Existing != nil {
		legacy = in.Existing.Legacy
	} else if legacy {
		for _, a := range in.Active {
			if a.ID != in.SessionID && a.Legacy && a.Principal == in.Principal {
				legacy = false
				break
			}
		}
	}
	return PolicyResolution{
		Policy:    "separate",
		Address:   addr,
		Alias:     alias,
		Mailbox:   addr,
		NeedsName: false,
		Legacy:    legacy,
	}, nil
}

type sharedPolicy struct{}

func (sharedPolicy) Name() string             { return "shared" }
func (sharedPolicy) RequiresAckClaims() bool  { return true }
func (sharedPolicy) AllowsNamedJoin() bool    { return true }
func (sharedPolicy) AllowsTakeover() bool     { return true }
func (sharedPolicy) ValidMailbox(_, m string) bool { return m != "" }

func (sharedPolicy) ResolveCandidate(in PolicyResolveInput) (PolicyResolution, error) {
	addr := in.Address
	alias := in.Alias
	if in.Rename != "" {
		alias = slugifyLabel(in.Rename)
	}
	mailbox := addr
	if in.ExplicitJoin != "" {
		targetSlug := slugifyLabel(in.ExplicitJoin)
		found := false
		for _, a := range in.Active {
			if a.Address == in.ExplicitJoin || a.Alias == in.ExplicitJoin || a.Alias == targetSlug {
				mailbox = a.Mailbox
				found = true
				break
			}
		}
		if !found {
			return PolicyResolution{}, errors.New("not_found", fmt.Sprintf("cannot join %q: no active matching session found", in.ExplicitJoin))
		}
	} else if in.Principal != "" {
		for _, a := range in.Active {
			if a.ID != in.SessionID && a.Alias == alias && a.Principal == in.Principal {
				mailbox = a.Mailbox
				break
			}
		}
	}
	return PolicyResolution{
		Policy:    "shared",
		Address:   addr,
		Alias:     alias,
		Mailbox:   mailbox,
		NeedsName: false,
		Legacy:    false,
	}, nil
}

type askPolicy struct{}

func (askPolicy) Name() string             { return "ask" }
func (askPolicy) RequiresAckClaims() bool  { return false }
func (askPolicy) AllowsNamedJoin() bool    { return false }
func (askPolicy) AllowsTakeover() bool     { return true }
func (askPolicy) ValidMailbox(p, m string) bool { return m != "" && m != p }

func (askPolicy) ResolveCandidate(in PolicyResolveInput) (PolicyResolution, error) {
	if in.ExplicitJoin != "" {
		return PolicyResolution{}, errors.New("shared_forbidden", "join is not allowed under collision_policy ask")
	}
	addr := in.Address
	alias := in.Alias
	needsName := false
	if in.Rename != "" {
		alias = slugifyLabel(in.Rename)
		needsName = false
	} else {
		for _, a := range in.Active {
			if a.ID != in.SessionID && a.Alias == alias {
				needsName = true
				break
			}
		}
	}
	return PolicyResolution{
		Policy:    "ask",
		Address:   addr,
		Alias:     alias,
		Mailbox:   addr,
		NeedsName: needsName,
		Legacy:    false,
	}, nil
}

type namePolicy struct{}

func (namePolicy) Name() string             { return "name" }
func (namePolicy) RequiresAckClaims() bool  { return true }
func (namePolicy) AllowsNamedJoin() bool    { return false }
func (namePolicy) AllowsTakeover() bool     { return true }
func (namePolicy) ValidMailbox(p, m string) bool {
	if p == "" {
		return false
	}
	return m == p
}

func (namePolicy) ResolveCandidate(in PolicyResolveInput) (PolicyResolution, error) {
	if in.ExplicitJoin != "" {
		return PolicyResolution{}, errors.New("shared_forbidden", "join is not allowed under collision_policy name")
	}
	alias := in.Alias
	if in.Rename != "" {
		alias = slugifyLabel(in.Rename)
	}
	if in.Principal == "" {
		// Fallback to separate behavior when no principal agent name is configured.
		return PolicyResolution{
			Policy:    "separate",
			Address:   in.Address,
			Alias:     alias,
			Mailbox:   in.Address,
			NeedsName: false,
			Legacy:    false,
		}, nil
	}
	return PolicyResolution{
		Policy:    "name",
		Address:   in.Address,
		Alias:     alias,
		Mailbox:   in.Principal,
		NeedsName: false,
		Legacy:    false,
	}, nil
}
