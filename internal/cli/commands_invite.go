package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	if len(args) == 1 && args[0] == "push" {
		return cmdInvitePush(ctx, rt, flags)
	}
	if len(args) != 1 || (args[0] != "create" && args[0] != "join" && args[0] != "accept") {
		return buserr.New("usage", "use invite create, join, accept, pickup, push, status or gateway (see --help)")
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

func cmdInvitePush(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	allowed := []string{
		"to", "from", "from-name", "server", "namespace", "room",
		"login", "agent", "pickup-url", "ca-file", "tls-fingerprint",
		"relay", "ttl", "dry-run", "json",
	}
	for key := range flags.Explicit {
		if !slices.Contains(allowed, key) || (key != "json" && key != "dry-run" && (len(flags.Strs(key)) != 1 || flags.Str(key) == "")) {
			return buserr.New("usage", "unexpected, empty or repeated invite push option")
		}
	}
	if flags.Str("to") == "" || flags.Str("server") == "" || flags.Str("namespace") == "" {
		return buserr.New("usage", "invite push requires --to PRINCIPAL --server tls://HOST:PORT --namespace NAME [--room ROOM]")
	}
	recipient, err := invitation.ResolvePrincipalSpec(ctx, nil, flags.Str("to"))
	if err != nil {
		return err
	}
	inviterSpec := flags.Str("from")
	if inviterSpec == "" {
		inviterSpec = flags.Str("to")
	}
	inviterPrincipal, err := invitation.ResolvePrincipalSpec(ctx, nil, inviterSpec)
	if err != nil {
		return err
	}
	scopeMeta := map[string]string{}
	if v := flags.Str("login"); v != "" {
		scopeMeta["login"] = v
	}
	if v := flags.Str("agent"); v != "" {
		scopeMeta["agent"] = v
	}
	if v := flags.Str("pickup-url"); v != "" {
		scopeMeta["pickup_url"] = v
	}
	tlsFP := flags.Str("tls-fingerprint")
	if caFile := flags.Str("ca-file"); caFile != "" {
		caPEM, caSHA, err := invitation.ReadPublicCA(invitePath(rt.CWD, caFile))
		if err != nil {
			return err
		}
		scopeMeta["ca_pem"] = caPEM
		scopeMeta["ca_sha256"] = caSHA
		if tlsFP == "" {
			tlsFP = "sha256:" + caSHA
		}
	}
	relayURL := flags.Str("relay")
	if relayURL == "" {
		relayURL = rt.Env["AGENT_BUS_INVITE_RELAY_URL"]
	}
	var ttl time.Duration
	if rawTTL := flags.Str("ttl"); rawTTL != "" {
		parsedTTL, err := time.ParseDuration(rawTTL)
		if err != nil || parsedTTL <= 0 {
			return buserr.New("usage", "invalid --ttl duration (e.g. 24h)")
		}
		ttl = parsedTTL
	}
	res, err := invitation.PushInvite(ctx, invitation.PushOptions{
		RelayURL:       relayURL,
		Endpoint:       flags.Str("server"),
		Namespace:      flags.Str("namespace"),
		Room:           flags.Str("room"),
		TLSFingerprint: tlsFP,
		ScopeMetadata:  scopeMeta,
		Inviter: invitation.SignedInviteActor{
			Principal:   inviterPrincipal,
			DisplayName: flags.Str("from-name"),
		},
		Recipient: recipient,
		TTL:       ttl,
		DryRun:    flags.Bool("dry-run"),
	})
	if err != nil {
		return err
	}
	rt.print(flags, res, fmt.Sprintf("Pushed signed invite %s to %s (%s #%s).\nDeep link: %s",
		res.Envelope.InviteID, res.RelayURL, res.Envelope.Target.Namespace, res.Envelope.Target.Room, res.DeepLink))
	return nil
}
