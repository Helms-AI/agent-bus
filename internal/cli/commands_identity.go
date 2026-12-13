package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

func cmdIdentity(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) error {
	if len(rest) == 0 {
		return buserr.New("usage", "usage: agent-bus identity <list|show|lookup|rename|join|takeover|export-binding|clear-meta|set-operator|presence>")
	}
	sub := rest[0]
	args := rest[1:]

	switch sub {
	case "list":
		metaMap, _, err := parseKeyValFlags(flags.Strs("meta"))
		if err != nil {
			return err
		}
		runEnv := copyEnv(rt.Env)
		if cfg := flags.Str("config"); cfg != "" {
			runEnv["AGENT_BUS_CONFIG"] = cfg
		}
		bc, err := bus.Open(ctx, bus.OpenOptions{
			CWD:          rt.CWD,
			Env:          runEnv,
			Profile:      flags.Str("profile"),
			Scope:        flags.Str("scope"),
			SkipIdentity: true,
			ReadOnly:     true,
		})
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if bc.Directory == nil {
			return buserr.New("no_agent", "no directory available")
		}
		kindFilter := flags.Str("kind")
		if kindFilter == "" {
			kindFilter = flags.Str("actor-kind")
		}
		filtered, err := identity.ListSessions(ctx, bc.Directory, identity.ListOptions{
			Root:        bc.Config.Root(),
			Repo:        flags.Str("repo"),
			Host:        flags.Str("host"),
			ActorKind:   kindFilter,
			Operator:    flags.Str("operator"),
			ViewingRoom: flags.Str("viewing-room"),
			Active:      flags.Bool("active"),
			Metadata:    metaMap,
			Now:         func() int64 { return bc.Now().UnixMilli() },
		})
		if err != nil {
			return err
		}
		lines := make([]string, 0, len(filtered))
		for _, r := range filtered {
			p := ""
			if r.Principal != nil {
				p = *r.Principal
			}
			kind := r.ActorKind
			if kind == "" {
				kind = identity.ActorKindAgent
			}
			extra := ""
			if r.Operator != nil {
				extra += fmt.Sprintf("  operator=%s(%s)", r.Operator.Handle, r.Operator.Name)
			}
			if r.Presence != "" {
				extra += "  presence=" + r.Presence
			}
			if r.ViewingRoom != "" {
				extra += "  viewing=" + r.ViewingRoom
			}
			lines = append(lines, fmt.Sprintf("%s  kind=%s  agent=%s  host=%s  active=%v%s", r.Address, kind, p, r.Host, r.LeaseActive, extra))
		}
		if len(lines) == 0 {
			lines = append(lines, "no matching sessions")
		}
		rt.print(flags, filtered, strings.Join(lines, "\n"))
		return nil

	case "show", "status", "ensure":
		bc, err := rt.openBus(ctx, flags, sub == "show" || sub == "status", true, false)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if bc.Identity == nil {
			return buserr.New("no_agent", "no agent configured")
		}
		pub := identity.PublicIdentity(bc.Identity)
		human := fmt.Sprintf("%v (kind=%v, mailbox=%v, host=%v)", pub["address"], pub["actor_kind"], pub["mailbox"], pub["host"])
		if opMap, ok := pub["operator"].(map[string]any); ok {
			human += fmt.Sprintf(" operator=%v(%v)", opMap["handle"], opMap["name"])
		}
		if vr, ok := pub["viewing_room"].(string); ok && vr != "" {
			human += " viewing=" + vr
		}
		rt.print(flags, pub, human)
		return nil

	case "set-operator":
		return cmdIdentitySetOperator(rt, flags)

	case "presence":
		bc, err := rt.openBus(ctx, flags, false, false, false)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if bc.Identity == nil {
			return buserr.New("no_agent", "no agent configured")
		}
		pres := flags.Str("presence")
		vr := flags.Str("viewing-room")
		if flags.Bool("clear-viewing") {
			vr = ""
			if pres == "" {
				pres = identity.PresenceActive
			}
		}
		if pres == "" && vr == "" && !flags.Bool("clear-viewing") {
			return buserr.New("usage", "usage: agent-bus identity presence [--as-operator] [--presence active|viewing] [--viewing-room ROOM | --clear-viewing]")
		}
		if err := bc.Identity.SetPresence(ctx, pres, vr); err != nil {
			return err
		}
		pub := identity.PublicIdentity(bc.Identity)
		rt.print(flags, pub, fmt.Sprintf("%v presence=%v viewing=%v", pub["address"], pub["presence"], pub["viewing_room"]))
		return nil

	case "lookup":
		target := ""
		if len(args) > 0 {
			target = args[0]
		}
		if target == "" {
			target = flags.Str("name")
		}
		if target == "" {
			return buserr.New("usage", "usage: agent-bus identity lookup <name>")
		}
		bc, err := rt.openBus(ctx, flags, true, false, false)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if bc.Identity == nil {
			return buserr.New("no_agent", "no agent configured")
		}
		found, err := bc.Identity.Lookup(target)
		if err != nil {
			return err
		}
		if found == nil {
			return buserr.New("unknown_agent", "no session found matching "+target)
		}
		rt.print(flags, found, fmt.Sprintf("%s (%s)", found.Address, found.Alias))
		return nil

	case "rename", "join", "takeover", "clear-meta":
		if (sub == "rename" || sub == "join") && len(args) == 0 && !flags.Has(sub) {
			return buserr.New("usage", fmt.Sprintf("usage: agent-bus identity %s <name>", sub))
		}
		runEnv := copyEnv(rt.Env)
		if cfg := flags.Str("config"); cfg != "" {
			runEnv["AGENT_BUS_CONFIG"] = cfg
		}
		name := ""
		if len(args) > 0 {
			name = args[0]
		} else {
			name = flags.Str(sub)
		}
		actorKind := flags.Str("actor-kind")
		if flags.Bool("as-operator") {
			actorKind = identity.ActorKindOperator
		}
		bc, err := bus.Open(ctx, bus.OpenOptions{
			CWD:          rt.CWD,
			Env:          runEnv,
			Profile:      flags.Str("profile"),
			Scope:        flags.Str("scope"),
			Agent:        flags.Str("agent"),
			Host:         flags.Str("host"),
			Session:      flags.Str("session"),
			ActorKind:    actorKind,
			Rename:       ifStr(sub == "rename", name),
			Join:         ifStr(sub == "join", name),
			Takeover:     sub == "takeover",
			ClearMeta:    sub == "clear-meta",
			NeedProtocol: false,
		})
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		pub := identity.PublicIdentity(bc.Identity)
		rt.print(flags, pub, fmt.Sprintf("identity %s -> %v", sub, pub["address"]))
		return nil

	case "export-binding":
		if len(args) != 1 {
			return buserr.New("usage", "usage: agent-bus identity export-binding <absolute-path>")
		}
		bc, err := rt.openBus(ctx, flags, false, false, false)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if bc.Identity == nil {
			return buserr.New("no_agent", "no agent configured")
		}
		if err := bc.Identity.ExportBinding(args[0]); err != nil {
			return err
		}
		rt.print(flags, map[string]any{"exported": args[0]}, "exported binding to "+args[0])
		return nil

	default:
		return buserr.New("usage", "unknown identity subcommand: "+sub)
	}
}

func cmdIdentitySetOperator(rt *Runtime, flags ParsedFlags) error {
	runEnv := copyEnv(rt.Env)
	if cfg := flags.Str("config"); cfg != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfg
	}
	profile := flags.Str("profile")
	if flags.Bool("clear") {
		cfgPath, err := config.SaveUserOperator(runEnv, profile, nil)
		if err != nil {
			return err
		}
		rt.print(flags, map[string]any{
			"configured":  false,
			"cleared":     true,
			"config_path": cfgPath,
		}, "cleared operator identity from "+cfgPath)
		return nil
	}

	gitDefs := identity.InferOperatorFromGit(rt.CWD, runEnv)
	name := strings.TrimSpace(flags.Str("name"))
	if name == "" {
		name = strings.TrimSpace(flags.Str("operator-name"))
	}
	handle := strings.TrimSpace(flags.Str("handle"))
	if handle == "" {
		handle = strings.TrimSpace(flags.Str("operator-handle"))
	}
	email := strings.TrimSpace(flags.Str("email"))
	if email == "" {
		email = strings.TrimSpace(flags.Str("operator-email"))
	}
	shareEmail := flags.Bool("share-email")
	clearEmail := flags.Bool("clear-email")
	fromGit := flags.Bool("from-git")
	source := "explicit"

	// Interactive mode: pre-fill any available git info as defaults and explicitly ask before sharing email.
	interactive := !flags.Bool("non-interactive") && !fromGit && name == "" && handle == "" && rt.Stdin != nil
	if interactive {
		promptOut := rt.Stderr
		if !flags.Bool("json") {
			promptOut = rt.Stdout
		}
		reader := bufio.NewReader(rt.Stdin)
		readLine := func(prompt, defVal string) (string, error) {
			if defVal != "" {
				_, _ = fmt.Fprintf(promptOut, "%s [%s]: ", prompt, defVal)
			} else {
				_, _ = fmt.Fprintf(promptOut, "%s: ", prompt)
			}
			line, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				return "", err
			}
			val := strings.TrimSpace(line)
			if val == "" {
				return defVal, nil
			}
			return val, nil
		}

		var err error
		name, err = readLine("Operator display name", gitDefs.Name)
		if err != nil {
			return err
		}
		suggestedHandle := identity.DeriveOperatorHandle(name, gitDefs.Email)
		if suggestedHandle == "" {
			suggestedHandle = gitDefs.Handle
		}
		handle, err = readLine("Operator handle", suggestedHandle)
		if err != nil {
			return err
		}
		if !clearEmail && email == "" && gitDefs.HasGitEmail {
			ans, err := readLine(fmt.Sprintf("Share your git email (%s) with peers on the bus? [y/N]", gitDefs.Email), "n")
			if err != nil {
				return err
			}
			low := strings.ToLower(strings.TrimSpace(ans))
			if low == "y" || low == "yes" {
				email = gitDefs.Email
			}
		}
		if gitDefs.HasGitName && name == gitDefs.Name && handle == suggestedHandle {
			source = "git"
		}
	} else if fromGit {
		if name == "" {
			name = gitDefs.Name
		}
		if handle == "" {
			handle = identity.DeriveOperatorHandle(name, gitDefs.Email)
		}
		if shareEmail && !clearEmail && email == "" {
			email = gitDefs.Email
		}
		source = "git"
	} else {
		if handle == "" && name != "" {
			handle = identity.DeriveOperatorHandle(name, email)
		}
		if shareEmail && !clearEmail && email == "" && gitDefs.HasGitEmail {
			email = gitDefs.Email
		}
	}
	if clearEmail {
		email = ""
	}

	op, err := identity.ValidateOperator(&identity.OperatorInfo{
		Handle: handle,
		Name:   name,
		Email:  email,
		Source: source,
	})
	if err != nil {
		return err
	}
	cfgPath, err := config.SaveUserOperator(runEnv, profile, identity.OperatorToMap(op))
	if err != nil {
		return err
	}
	res := map[string]any{
		"configured":   true,
		"config_path":  cfgPath,
		"operator":     identity.OperatorToMap(op),
		"git_defaults": gitDefs,
	}
	human := fmt.Sprintf("operator configured: %s (%s) -> %s", op.Handle, op.Name, cfgPath)
	if op.Email != "" {
		human += fmt.Sprintf(" [email=%s]", op.Email)
	}
	rt.print(flags, res, human)
	return nil
}

func ifStr(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}
