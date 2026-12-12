package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/bus"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
)

func cmdGuestStatus(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	for key := range flags.Explicit {
		switch key {
		case "json", "as-operator", "no-register":
			continue
		case "register":
			// The CLI parser also marks register when it sees --no-register.
			if flags.Bool("no-register") && len(flags.Strs(key)) == 0 {
				continue
			}
		case "room", "ids", "profile", "config", "agent", "host", "session", "actor-kind",
			"operator-handle", "operator-name", "operator-email":
			if len(flags.Strs(key)) == 1 && strings.TrimSpace(flags.Str(key)) != "" {
				continue
			}
		}
		return buserr.New("usage", "unexpected, empty or repeated invite status option")
	}
	if !flags.Has("room") || !flags.Has("ids") {
		return buserr.New("usage", "invite status requires --room ROOM --ids ID,ID")
	}
	env := copyEnv(rt.Env)
	if flags.Has("config") {
		env["AGENT_BUS_CONFIG"] = invitePath(rt.CWD, flags.Str("config"))
	}
	if flags.Has("operator-handle") || flags.Has("operator-name") || flags.Has("operator-email") {
		env["AGENT_BUS_OPERATOR_HANDLE"] = flags.Str("operator-handle")
		env["AGENT_BUS_OPERATOR_NAME"] = flags.Str("operator-name")
		env["AGENT_BUS_OPERATOR_EMAIL"] = flags.Str("operator-email")
	}
	opts := bus.OpenOptions{
		CWD: rt.CWD, Env: env, Profile: flags.Str("profile"), Agent: flags.Str("agent"),
		ActorKind: flags.Str("actor-kind"), Host: flags.Str("host"), Session: flags.Str("session"),
	}
	if flags.Bool("as-operator") {
		opts.ActorKind = identity.ActorKindOperator
	}
	ids := strings.Split(flags.Str("ids"), ",")
	for i := range ids {
		ids[i] = strings.TrimSpace(ids[i])
	}
	res, err := bus.GuestStatus(ctx, opts, bus.GuestStatusRequest{Room: flags.Str("room"), IDs: ids})
	if err != nil {
		return err
	}
	lines := []string{"Room " + res.Room}
	for _, guest := range res.Guests {
		lines = append(lines, fmt.Sprintf("%s  %s  registered=%t", guest.ID, guest.Membership, guest.Registered))
	}
	rt.print(flags, res, strings.Join(lines, "\n"))
	return nil
}
