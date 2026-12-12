package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/bus"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

func acceptGuest(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	for _, field := range []string{"in", "trust-server", "login", "agent", "name"} {
		if flags.Str(field) == "" {
			return buserr.New("usage", "invite accept requires --in FILE --trust-server tls://HOST:PORT --login USER --agent ID --name NAME")
		}
	}
	doc, err := invitation.ReadFile(invitePath(rt.CWD, flags.Str("in")))
	if err != nil {
		return err
	}
	env := copyEnv(rt.Env)
	if flags.Has("config") {
		env["AGENT_BUS_CONFIG"] = invitePath(rt.CWD, flags.Str("config"))
	}
	opts := invitation.GuestOptions{
		TrustServer: flags.Str("trust-server"), Namespace: flags.Str("namespace"), Room: flags.Str("room"),
		Login: flags.Str("login"), Agent: flags.Str("agent"), Name: flags.Str("name"),
		PersonProfile: flags.Str("person-profile"), AgentProfile: flags.Str("agent-profile"),
		PasswordEnv: flags.Str("password-env"),
	}
	if flags.Has("peers") {
		opts.Peers = strings.Split(flags.Str("peers"), ",")
	}
	if flags.Has("ca-file") {
		opts.CAFile = invitePath(rt.CWD, flags.Str("ca-file"))
	}
	res, err := bus.AcceptGuest(ctx, rt.CWD, env, doc, bus.GuestAcceptance{GuestOptions: opts, Connect: flags.Bool("connect")})
	if err != nil {
		return err
	}
	var message strings.Builder
	if res.Connected {
		fmt.Fprintf(&message, "Verified both mailboxes.\n%s device %s\n%s device %s\n", res.Person.Mailbox, res.Person.Device, res.Agent.Mailbox, res.Agent.Device)
		if res.RoomJoined {
			fmt.Fprintf(&message, "Both joined %s.\n", res.Room)
		}
	} else {
		fmt.Fprintf(&message, "Local profiles ready for %s and %s. No connection or room join was attempted.\n", res.Person.Mailbox, res.Agent.Mailbox)
	}
	for _, step := range res.NextSteps {
		fmt.Fprintln(&message, step)
	}
	fmt.Fprintf(&message, "\nVerify each identity\n%s\n%s\n\nMCP launch commands\n%s\n%s",
		res.Person.Verify, res.Agent.Verify, res.Person.MCP, res.Agent.MCP)
	if res.Room != "" && !res.RoomJoined {
		fmt.Fprintf(&message, "\n\nAfter the owner grants access\n%s\n%s", res.Person.JoinRoom, res.Agent.JoinRoom)
	}
	rt.print(flags, res, message.String())
	return nil
}
