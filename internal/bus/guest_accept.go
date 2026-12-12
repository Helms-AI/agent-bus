package bus

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

// GuestAcceptance makes the two live registrations and any room joins opt-in.
type GuestAcceptance struct {
	invitation.GuestOptions
	Connect bool `json:"connect,omitempty"`
}

// AcceptGuest first prepares both isolated profiles. Failure during connection
// leaves them intact, so the same request can resume without resetting keys.
func AcceptGuest(ctx context.Context, cwd string, env map[string]string, doc invitation.Document, req GuestAcceptance) (invitation.GuestResult, error) {
	var empty invitation.GuestResult
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if req.Connect {
		if _, bound := ctx.Value(hostActorKey{}).(HostActor); bound {
			return empty, buserr.New("usage", "use a separate unbound connection to activate both guest identities")
		}
		if req.TrustServer == "" || req.TrustServer != env["AGENT_BUS_INVITE_SERVER"] {
			return empty, buserr.New("usage", "pin the verified broker in AGENT_BUS_INVITE_SERVER before connecting")
		}
		if req.Namespace != doc.Namespace || req.Room != doc.Room {
			return empty, buserr.New("usage", "confirm the invitation namespace and any room explicitly before connecting")
		}
	}
	prepared, err := invitation.Accept(env, doc, req.GuestOptions)
	if err != nil || !req.Connect {
		return prepared.GuestResult, err
	}
	passwordName := prepared.PersonProfile.Mailbox.PasswordEnv
	if env[passwordName] == "" {
		env, err = invitation.WithGuestCredential(env, invitation.CheckOptions{
			Profile: prepared.Person.Profile, TrustServer: req.TrustServer, PasswordEnv: passwordName,
		})
		if err != nil || env[passwordName] == "" {
			return empty, buserr.New("usage", "profiles saved. Supply the dedicated password or complete credential pickup, then retry")
		}
	}
	// Keep host identity, project, state overrides and unrelated credentials
	// out of these short-lived sessions. Never rebind this MCP connection.
	local := map[string]string{
		"AGENT_BUS_INVITE_SERVER": req.TrustServer, passwordName: env[passwordName],
		"AGENT_BUS_NO_PROJECT_CONFIG": "1", "HARNESS_SPI_NO_REGISTER": "1",
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result := prepared.GuestResult
	type binding struct {
		member  *invitation.GuestIdentity
		profile invitation.Profile
		client  *Context
	}
	pair := []binding{{member: &result.Person, profile: prepared.PersonProfile}, {member: &result.Agent, profile: prepared.AgentProfile}}
	for i := range pair {
		b := &pair[i]
		// Adapt the already validated typed document to the existing bus
		// configuration boundary. Do not re-read the profile after validation.
		cfg := &config.Config{Profile: b.member.Profile, Raw: config.BuiltinDefaults()}
		raw, err := json.Marshal(b.profile)
		if err != nil || json.Unmarshal(raw, &cfg.Raw) != nil {
			return empty, buserr.New("bad_config", "could not prepare the guest session")
		}
		b.client, err = Open(ctx, OpenOptions{
			Config: cfg, CWD: cwd, Env: local, Agent: b.member.Mailbox, ActorKind: b.member.ActorKind,
			Operator: b.profile.Operator, Host: "cli", Session: b.member.Session, NeedProtocol: true,
		})
		if err != nil {
			return empty, guestStatusError(ctx, err, "profiles saved. Could not open "+b.member.Mailbox+". Verify the broker login, CA and both mailbox grants before retrying")
		}
		defer b.client.Close()
		session := b.client.Identity
		if session == nil || session.Principal != b.member.Mailbox || session.Mailbox != b.member.Mailbox ||
			session.ActorKind != b.member.ActorKind || session.Operator == nil || session.Operator.Handle != req.Login ||
			!session.Writable || !envelope.Hex64Re.MatchString(session.Device) {
			return empty, buserr.New("bad_config", "profiles saved. Check the registered mailbox and operator before retrying")
		}
		b.member.Device = session.Device
	}
	result.Connected = true
	if doc.Room != "" {
		for _, b := range pair {
			room, err := b.client.Router.Rooms.Join(ctx, doc.Room)
			if err != nil {
				return empty, guestStatusError(ctx, err, "profiles saved. Could not confirm the room join for "+b.member.Mailbox+". Earlier joins may have succeeded. Check invite_status and room access before retrying")
			}
			if room == nil || room.Name != doc.Room {
				return empty, buserr.New("bad_response", "profiles saved. The room join did not confirm the requested room. Check invite_status before retrying")
			}
		}
		result.RoomJoined = true
	}
	result.NextSteps = []string{
		"Compare each public device fingerprint with the host independently before exchanging messages.",
		"The verification connections are closed. Start each MCP connection with its own command and use identity_ensure.",
	}
	return result, nil
}
