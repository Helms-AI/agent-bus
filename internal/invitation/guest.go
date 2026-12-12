package invitation

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
)

// GuestOptions contains only the guest's choices. Never populate these fields
// by merging a document from the host or by inferring the user's Git identity.
type GuestOptions struct {
	Login         string   `json:"login"`
	Agent         string   `json:"agent"`
	Name          string   `json:"name"`
	TrustServer   string   `json:"trust_server"`
	Namespace     string   `json:"namespace,omitempty"`
	Room          string   `json:"room,omitempty"`
	PersonProfile string   `json:"person_profile,omitempty"`
	AgentProfile  string   `json:"agent_profile,omitempty"`
	PasswordEnv   string   `json:"password_env,omitempty"`
	Peers         []string `json:"peers,omitempty"`
	CAFile        string   `json:"ca_file,omitempty"`
}

type GuestIdentity struct {
	Profile   string `json:"profile"`
	Mailbox   string `json:"mailbox"`
	ActorKind string `json:"actor_kind"`
	Session   string `json:"session"`
	Created   bool   `json:"created"`
	Device    string `json:"device,omitempty"`
	Verify    string `json:"verify"`
	MCP       string `json:"mcp"`
	JoinRoom  string `json:"join_room,omitempty"`
}

type GuestResult struct {
	Document
	Person     GuestIdentity `json:"person"`
	Agent      GuestIdentity `json:"agent"`
	Connected  bool          `json:"connected"`
	RoomJoined bool          `json:"room_joined"`
	NextSteps  []string      `json:"next_steps"`
}

// PreparedGuest binds the result to the exact validated documents. Use these
// in memory for the optional live step, without reloading mutable settings.
type PreparedGuest struct {
	GuestResult
	PersonProfile Profile `json:"-"`
	AgentProfile  Profile `json:"-"`
}

// These instructions contain only validated profile, mailbox and room slugs.
// A human must explicitly select the principal alongside --as-operator.
func guestIdentity(profile string, doc Profile, room string) GuestIdentity {
	kind, flags := identity.ActorKindAgent, "--actor-kind agent"
	if doc.Operator != nil && doc.Operator.Handle == doc.Agent {
		kind, flags = identity.ActorKindOperator, "--as-operator"
	}
	session := "guest-" + profile
	base := "agent-bus --profile " + profile + " " + flags + " --agent " + doc.Agent + " --host cli --session " + session
	out := GuestIdentity{Profile: profile, Mailbox: doc.Agent, ActorKind: kind, Session: session, Verify: base + " identity ensure --json", MCP: base + " mcp"}
	if room != "" {
		out.JoinRoom = base + " room join " + room
	}
	return out
}

// Accept prepares a person and their first agent offline. Identical profiles
// can be reused after interruption. Nothing is connected, joined or sent.
func Accept(env map[string]string, invite Document, opts GuestOptions) (PreparedGuest, error) {
	person, agent := cmp.Or(opts.PersonProfile, opts.Login), cmp.Or(opts.AgentProfile, opts.Agent)
	password := cmp.Or(opts.PasswordEnv, "AGENT_BUS_INVITE_PASSWORD")
	if !identity.OperatorHandleRe.MatchString(opts.Login) || !personalLogin(opts.Agent) ||
		strings.EqualFold(opts.Login, opts.Agent) || !config.ProfileRe.MatchString(agent) || person == agent {
		return PreparedGuest{}, buserr.New("usage", "use a lowercase personal login, a distinct agent ID and two distinct profile names")
	}
	if !PasswordName.MatchString(password) {
		return PreparedGuest{}, buserr.New("usage", "use a dedicated invitation password variable name")
	}
	if opts.Namespace != "" && opts.Namespace != invite.Namespace || opts.Room != "" && opts.Room != invite.Room {
		return PreparedGuest{}, buserr.New("usage", "the verified namespace or room does not match the invitation")
	}
	op, err := identity.ValidateOperator(&identity.OperatorInfo{Handle: opts.Login, Name: opts.Name, Source: "explicit"})
	if err != nil {
		return PreparedGuest{}, err
	}
	human, err := BuildProfile(env, JoinOptions{
		Invite: invite, TrustServer: opts.TrustServer, Profile: person, Login: opts.Login,
		PasswordEnv: password, Peers: opts.Peers, CAFile: opts.CAFile,
	})
	if err != nil {
		return PreparedGuest{}, err
	}
	human.Operator = op
	if _, pinned := human.Registry.Agents[opts.Agent]; !pinned {
		human.Registry.Agents[opts.Agent] = invitePeer{}
	}
	worker := human
	worker.Agent = opts.Agent
	worker.Root = filepath.Join(filepath.Dir(human.Root), agent)
	result := GuestResult{Document: invite, Person: guestIdentity(person, human, invite.Room), Agent: guestIdentity(agent, worker, invite.Room)}
	if err := installGuestProfiles(env, &result, human, worker); err != nil {
		return PreparedGuest{}, err
	}
	result.NextSteps = []string{
		"Supply " + password + " through a secret manager. Keep the same configuration directory and clear unrelated Agent Bus overrides.",
		"After the host provisions both mailboxes, verify each identity separately. Compare its mailbox, actor_kind and public device fingerprint with the host.",
		"For chat, start each MCP connection with its own command and use identity_ensure.",
	}
	if invite.Room != "" {
		result.NextSteps = append(result.NextSteps, "Confirm the room independently. After the owner invites both mailboxes, use room_join in each connection.")
	}
	return PreparedGuest{GuestResult: result, PersonProfile: human, AgentProfile: worker}, nil
}

// Check both destinations first. A stale registry could silently trust senders
// the guest did not select. A stale state root could reuse another device key.
func installGuestProfiles(env map[string]string, result *GuestResult, human, worker Profile) error {
	path, err := config.TargetUserConfigPath(env, "")
	if err != nil {
		return err
	}
	base := filepath.Dir(path)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Mkdir("profiles", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := root.Lstat("profiles"); err != nil || !info.IsDir() {
		return buserr.New("bad_config", "profiles must be a real directory")
	}
	dir, err := root.OpenRoot("profiles")
	if err != nil {
		return err
	}
	defer dir.Close()
	type installation struct {
		identity *GuestIdentity
		profile  Profile
		data     []byte
	}
	pair := []installation{{identity: &result.Person, profile: human}, {identity: &result.Agent, profile: worker}}
	for i := range pair {
		item := &pair[i]
		name := item.identity.Profile + ".json"
		conflict := buserr.New("usage", "existing settings or state for "+item.identity.Profile+" differ, select a fresh profile name")
		if _, err := dir.Lstat(filepath.Join("registries", name)); !errors.Is(err, os.ErrNotExist) {
			return conflict
		}
		data, err := json.MarshalIndent(item.profile, "", "  ")
		if err != nil {
			return err
		}
		item.data = append(data, '\n')
		info, err := dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			if _, err := os.Lstat(item.profile.Root); !errors.Is(err, os.ErrNotExist) {
				return conflict
			}
			item.identity.Created = true
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(item.data)) {
			return conflict
		}
		file, err := dir.Open(name)
		if err != nil {
			return conflict
		}
		prior, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
		file.Close()
		if err != nil || !bytes.Equal(prior, item.data) {
			return conflict
		}
	}
	for _, item := range pair {
		if !item.identity.Created {
			continue
		}
		// Link a complete file exclusively. If interrupted between files the
		// next call can safely finish without replacing the first profile.
		tmp := ".guest-" + rand.Text()
		file, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		defer dir.Remove(tmp)
		_, writeErr := file.Write(item.data)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
		if err := dir.Link(tmp, item.identity.Profile+".json"); err != nil {
			return buserr.New("io_error", "unable to publish guest profile without replacing a file, verify the destination and retry")
		}
	}
	return nil
}
