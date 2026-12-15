package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/invitation"
)

func cmdInvite(ctx context.Context, rt *Runtime, args []string, flags ParsedFlags) error {
	if len(args) == 1 && args[0] == "pickup" {
		return cmdPickup(ctx, rt, flags)
	}
	if len(args) == 1 && args[0] == "status" {
		return cmdGuestStatus(ctx, rt, flags)
	}
	if len(args) == 1 && args[0] == "gateway" {
		return cmdInviteGateway(ctx, rt, flags)
	}
	if len(args) != 1 || (args[0] != "create" && args[0] != "join" && args[0] != "accept") {
		return buserr.New("usage", "use invite create, join, accept, pickup, status or gateway (see --help)")
	}
	allowed := []string{"server", "namespace", "room", "out", "json"}
	if args[0] == "join" || args[0] == "accept" {
		allowed = []string{"in", "trust-server", "login", "password-env", "agent", "peers", "ca-file", "config", "json"}
		if args[0] == "accept" {
			allowed = append(allowed, "person-profile", "agent-profile", "name", "namespace", "room", "connect")
		} else {
			allowed = append(allowed, "profile")
		}
	}
	for key := range flags.Explicit {
		if !slices.Contains(allowed, key) || (key != "json" && key != "connect" && (len(flags.Strs(key)) != 1 || flags.Str(key) == "")) {
			return buserr.New("usage", "unexpected, empty or repeated invite option (see --help)")
		}
	}
	if args[0] == "accept" {
		return acceptGuest(ctx, rt, flags)
	}
	if args[0] == "join" {
		return joinInvite(rt, flags)
	}
	if flags.Str("out") == "" {
		return buserr.New("usage", "invite create requires --out FILE")
	}
	invite, err := invitation.Create(invitation.CreateOptions{
		Server: flags.Str("server"), Namespace: flags.Str("namespace"), Room: flags.Str("room"),
	})
	if err != nil {
		return err
	}
	path := invitePath(rt.CWD, flags.Str("out"))
	if err := invitation.WriteFile(path, invite); err != nil {
		return err
	}
	rt.print(flags, invitation.Result{Document: invite, Path: path},
		fmt.Sprintf("Created %s for %s (%s). Share credentials and verify the broker address separately.", path, invite.Server, invite.Namespace))
	return nil
}

func invitePath(cwd, name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(cwd, name)
}

func joinInvite(rt *Runtime, flags ParsedFlags) error {
	profile, login, pwEnv := flags.Str("profile"), flags.Str("login"), flags.Str("password-env")
	if flags.Str("in") == "" || profile == "" || flags.Str("trust-server") == "" {
		return buserr.New("usage", "invite join requires --in FILE --profile NEW --trust-server tls://HOST:PORT")
	}
	invite, err := invitation.ReadFile(invitePath(rt.CWD, flags.Str("in")))
	if err != nil {
		return err
	}
	env := copyEnv(rt.Env)
	if flags.Has("config") {
		env["AGENT_BUS_CONFIG"] = invitePath(rt.CWD, flags.Str("config"))
	}
	opts := invitation.JoinOptions{
		Invite: invite, Profile: profile, TrustServer: flags.Str("trust-server"),
		Login: login, PasswordEnv: pwEnv, Agent: flags.Str("agent"),
	}
	if flags.Has("peers") {
		opts.Peers = strings.Split(flags.Str("peers"), ",")
	}
	if flags.Has("ca-file") {
		opts.CAFile = invitePath(rt.CWD, flags.Str("ca-file"))
	}
	res, err := invitation.Join(env, opts)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Created local profile %s for %s on %s (%s).\nSet %s through your secret manager, then run agent-bus --profile %s status.",
		profile, res.Agent, invite.Server, invite.Namespace, pwEnv, profile)
	if !flags.Has("peers") {
		msg += "\nNo remote senders are trusted yet. Verify their IDs and add them to registry.agents in this profile before reading messages."
	}
	if invite.Room != "" {
		msg += fmt.Sprintf("\nAfter the room owner grants access, run agent-bus --profile %s room join %s.", profile, invite.Room)
	}
	rt.print(flags, res, msg)
	return nil
}
