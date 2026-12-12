package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/mcp"
	"github.com/ryanhelms/agent-bus/internal/state"
	"github.com/ryanhelms/agent-bus/internal/version"
)

const usageText = `agent-bus — single-binary transport runtime

Usage:
  agent-bus [--profile NAME] [--json] <command> [args...]

Core Messaging:
  send | retry | reply | react | unreact | reactions | inbox | wait | watch | threads | ack | requests | retry-acks | timeouts

Rooms, Records & Identity:
  room <list|show|create|update|invite|join|leave|members|viewers|archive|sync>
  records <list|claim|next|done|fail|skip|get>
  identity <list|show|lookup|rename|join|takeover|export-binding|clear-meta|set-operator|presence>

Protocol, Enrollment & Backbone:
  protocol <show|reload|versions|export|init|status|compile|validate|publish|switch|rollback|resume>
  protocol switch [--wire protobuf-v2|json-v1]
  enroll <key|request|pending|approve|accept|revoke|auto-status|auto|auto-release|auto-rule-template|exec>
  extension <list|status|health|pack|install|installed|upgrade|uninstall|enable|disable|config|supervisor|restart|unquarantine|logs|pause|resume|dlq|run>
  extension pack --source DIR --out NEW_DIR [--json]
  nats <serve|provision|provision-mailbox|grants>
  invite create --server tls://HOST:PORT [--namespace NAME] [--room ROOM] --out FILE
  invite join --in FILE --profile NEW --trust-server tls://HOST:PORT --login USER
              --password-env NAME [--agent ID] [--peers ID,ID] [--ca-file PEM]
    Verify the broker address independently. Join writes a local profile offline.
    Supply --peers with trusted IDs or ID=DEVICE_SHA256 pairs.
    Broker grants and room membership require separate approval.

Operations & Runtime:
  mcp | setup | init | doctor | config explain | status | pause | resume | compact | spi <exec|serve|watch-events|register|unregister|status>
  service <install|start|stop|restart|status|logs|uninstall|run>
  update <check|apply>
`

// Run parses CLI arguments, executes the selected command, and returns its canonical POSIX exit code.
func Run(ctx context.Context, argv []string, rt Runtime) int {
	rt.initDefaults()
	pos, flags, err := parseCLIArgs(argv)
	if err != nil {
		return rt.fail(flags, err)
	}

	if flags.Bool("version") && len(pos) == 0 {
		return cmdVersion(&rt, flags)
	}
	if flags.Bool("help") && len(pos) == 0 {
		rt.out(strings.TrimSuffix(usageText, "\n"))
		return ExitOK
	}
	if len(pos) == 0 {
		rt.errOut(strings.TrimSuffix(usageText, "\n"))
		return ExitUsage
	}

	cmd := pos[0]
	rest := pos[1:]
	if flags.Bool("help") {
		rt.out(strings.TrimSuffix(usageText, "\n"))
		return ExitOK
	}

	var code int
	switch cmd {
	case "version":
		code = cmdVersion(&rt, flags)
	case "help":
		rt.out(strings.TrimSuffix(usageText, "\n"))
		code = ExitOK
	case "mcp":
		err = cmdMCP(ctx, &rt, flags)
	case "init":
		err = cmdInit(&rt, flags)
	case "invite":
		err = cmdInvite(&rt, rest, flags)
	case "doctor":
		code, err = cmdDoctor(ctx, &rt, flags)
	case "config":
		err = cmdConfig(&rt, rest, flags)
	case "status":
		err = cmdStatus(ctx, &rt, flags)
	case "pause", "resume":
		err = cmdPauseResume(ctx, &rt, cmd == "pause", rest, flags)
	case "compact":
		err = cmdCompact(ctx, &rt, flags)
	case "requests":
		err = cmdRequests(ctx, &rt, flags)
	case "timeouts":
		code, err = cmdTimeouts(ctx, &rt, flags)
	case "retry-acks":
		code, err = cmdRetryAcks(ctx, &rt, flags)
	case "send":
		code, err = cmdSend(ctx, &rt, rest, flags)
	case "retry":
		code, err = cmdRetry(ctx, &rt, rest, flags)
	case "reply":
		code, err = cmdReply(ctx, &rt, rest, flags)
	case "react":
		err = cmdReact(ctx, &rt, rest, flags, true)
	case "unreact":
		err = cmdReact(ctx, &rt, rest, flags, false)
	case "reactions":
		err = cmdReactions(ctx, &rt, rest, flags)
	case "inbox":
		err = cmdInbox(ctx, &rt, flags)
	case "wait":
		code, err = cmdWait(ctx, &rt, flags)
	case "watch":
		code, err = cmdWatch(ctx, &rt, flags)
	case "threads":
		err = cmdThreads(ctx, &rt, flags)
	case "ack":
		code, err = cmdAck(ctx, &rt, rest, flags)
	case "room":
		err = cmdRoom(ctx, &rt, rest, flags)
	case "records":
		err = cmdRecords(ctx, &rt, rest, flags)
	case "identity":
		err = cmdIdentity(ctx, &rt, rest, flags)
	case "protocol":
		err = cmdProtocol(ctx, &rt, rest, flags)
	case "enroll":
		code, err = cmdEnroll(ctx, &rt, rest, flags)
	case "extension":
		code, err = cmdExtension(ctx, &rt, rest, flags)
	case "nats":
		err = cmdNats(ctx, &rt, rest, flags)
	case "spi":
		code, err = cmdSPI(ctx, &rt, rest, flags)
	case "setup":
		if rt.SetupHandler == nil {
			err = buserr.New("usage", "setup handler not registered")
		} else {
			code, err = rt.SetupHandler(ctx, &rt, rest, flags)
		}
	case "service":
		if rt.ServiceHandler == nil {
			err = buserr.New("usage", "service handler not registered")
		} else {
			code, err = rt.ServiceHandler(ctx, &rt, rest, flags)
		}
	case "update":
		if rt.UpdateHandler == nil {
			err = buserr.New("usage", "updater handler not registered")
		} else {
			code, err = rt.UpdateHandler(ctx, &rt, rest, flags)
		}
	default:
		err = buserr.New("usage", "unknown command: "+cmd)
	}

	if err != nil {
		return rt.fail(flags, err)
	}
	return code
}

func cmdVersion(rt *Runtime, flags ParsedFlags) int {
	desc := version.Descriptor()
	rt.print(flags, desc, fmt.Sprintf("agent-bus %s (wire %s)", version.Version, version.WireVersion))
	return ExitOK
}

func cmdMCP(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	runEnv := copyEnv(rt.Env)
	if cfg := flags.Str("config"); cfg != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfg
	}
	if prof := flags.Str("profile"); prof != "" {
		runEnv["AGENT_BUS_PROFILE"] = prof
	}
	if ag := flags.Str("agent"); ag != "" {
		runEnv["AGENT_BUS_AGENT"] = ag
	}
	srv := mcp.NewServer(mcp.ServerOptions{
		CWD:              rt.CWD,
		Env:              runEnv,
		SetupFn:          rt.MCPSetupFn,
		ServiceControlFn: rt.MCPServiceControlFn,
		ServiceLogsFn:    rt.MCPServiceLogsFn,
		UpdateCheckFn:    rt.MCPUpdateCheckFn,
		UpdateApplyFn:    rt.MCPUpdateApplyFn,
	})
	return srv.Serve(ctx, rt.Stdin, rt.Stdout)
}

func cmdInit(rt *Runtime, flags ParsedFlags) error {
	runEnv := copyEnv(rt.Env)
	if cfgFlag := flags.Str("config"); cfgFlag != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfgFlag
	}
	cfgPath := config.DefaultConfigPath(runEnv, flags.Str("profile"))
	if _, err := os.Stat(cfgPath); err == nil && !flags.Bool("force") {
		rt.print(flags, map[string]any{"path": cfgPath, "created": false}, "config already exists: "+cfgPath)
		return nil
	}
	agent := flags.Str("agent")
	if agent == "" {
		agent = runEnv["AGENT_BUS_AGENT"]
	}
	if agent == "" {
		agent = "agent-alpha"
	}
	rootDir := flags.Str("root")
	if rootDir == "" {
		rootDir = config.DefaultRoot(runEnv, runEnv["HOME"])
	}
	doc := map[string]any{
		"agent":  agent,
		"root":   rootDir,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	b = append(b, '\n')
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		return err
	}
	rt.print(flags, map[string]any{"path": cfgPath, "root": rootDir, "agent": agent, "created": true}, fmt.Sprintf("initialized %s (agent=%s root=%s)", cfgPath, agent, rootDir))
	return nil
}

func cmdDoctor(ctx context.Context, rt *Runtime, flags ParsedFlags) (int, error) {
	runEnv := copyEnv(rt.Env)
	if cfgFlag := flags.Str("config"); cfgFlag != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfgFlag
	}
	rep := bus.RunDoctor(ctx, bus.DoctorOptions{
		CWD:     rt.CWD,
		Env:     runEnv,
		Profile: flags.Str("profile"),
		Scope:   flags.Str("scope"),
		Agent:   flags.Str("agent"),
		Offline: flags.Bool("offline"),
		Read:    flags.Bool("read"),
	})
	rt.print(flags, rep, bus.FormatReport(rep))
	return rep.Exit, nil
}

func cmdConfig(rt *Runtime, rest []string, flags ParsedFlags) error {
	if len(rest) == 0 || rest[0] != "explain" {
		return buserr.New("usage", "usage: agent-bus config explain [--profile NAME] [--scope PATH]")
	}
	runEnv := copyEnv(rt.Env)
	if cfgFlag := flags.Str("config"); cfgFlag != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfgFlag
	}
	cfg, err := config.LoadConfig(config.LoadOptions{
		CWD:     rt.CWD,
		Env:     runEnv,
		Profile: flags.Str("profile"),
		Scope:   flags.Str("scope"),
	})
	if err != nil {
		return err
	}
	res := map[string]any{
		"profile":         cfg.Profile,
		"root":            cfg.Root(),
		"agent":           cfg.Agent(),
		"routes":          cfg.Routes(),
		"wire_codec":      cfg.WireCodec(),
		"wire_versions":   slices.Clone(version.WireVersions),
		"plain_language":  cfg.PlainLanguagePolicy().ToMap(),
		"sources":         cfg.Sources,
		"provenance":      cfg.Provenance,
		"project_ignored": cfg.ProjectIgnored,
		"backbone":        bus.BackboneSummary(cfg),
		"effective":       cfg.Raw,
	}
	rt.print(flags, res, fmt.Sprintf("root=%s agent=%s routes=%v sources=%d", cfg.Root(), cfg.Agent(), cfg.Routes(), len(cfg.Sources)))
	return nil
}

func cmdStatus(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	bc, err := rt.openBus(ctx, flags, true, true, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	st, err := bus.BuildStatus(ctx, bc)
	if err != nil {
		return err
	}
	rt.print(flags, st, fmt.Sprintf("agent=%v root=%v routes=%v", st["agent"], st["root"], st["routes"]))
	return nil
}

func cmdPauseResume(ctx context.Context, rt *Runtime, paused bool, rest []string, flags ParsedFlags) error {
	if len(rest) != 1 {
		verb := "pause"
		if !paused {
			verb = "resume"
		}
		return buserr.New("usage", fmt.Sprintf("usage: agent-bus %s <adapter|ALL> [--reason TEXT]", verb))
	}
	adapter := rest[0]
	bc, err := rt.openBus(ctx, flags, false, false, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	if adapter != "ALL" {
		if _, exists := bc.Adapters[adapter]; !exists {
			return buserr.New("bad_config", "unknown adapter "+adapter)
		}
	}
	reason := strings.TrimSpace(flags.Str("reason"))
	pausedBy := bc.Agent
	if bc.Identity != nil && bc.Identity.Address != "" {
		pausedBy = bc.Identity.Address
	}
	if err := bc.State.SetPaused(ctx, adapter, paused, reason, pausedBy); err != nil {
		return err
	}
	stateWord := "paused"
	if !paused {
		stateWord = "resumed"
	}
	out := map[string]any{"adapter": adapter, "paused": paused}
	if paused {
		if reason != "" {
			out["reason"] = reason
		}
		if pausedBy != "" {
			out["paused_by"] = pausedBy
		}
	}
	rt.print(flags, out, fmt.Sprintf("%s %s", adapter, stateWord))
	return nil
}

func cmdCompact(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	bc, err := rt.openBus(ctx, flags, true, false, true)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()

	days := 30.0
	if flags.Has("older-than") {
		d, dErr := flags.PositiveFloat("older-than")
		if dErr != nil {
			return dErr
		}
		days = d
	} else if flags.Has("days") {
		d, dErr := flags.PositiveFloat("days")
		if dErr != nil {
			return dErr
		}
		days = d
	}
	res, err := state.CompactRoot(state.CompactOptions{
		Root:   bc.Config.Root(),
		Days:   days,
		DryRun: flags.Bool("dry-run"),
	})
	if err != nil {
		return err
	}
	rt.print(flags, res, fmt.Sprintf("compacted %d mailbox(es): messages=%d state=%d dry_run=%v", res.Mailboxes, res.MessagesDeleted, res.StateDeleted, res.DryRun))
	return nil
}

func cmdRequests(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	bc, err := rt.openBus(ctx, flags, true, true, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	res, err := bus.Outstanding(ctx, bc.Router)
	if err != nil {
		return err
	}
	pending, _ := res["pending"].([]map[string]any)
	rt.print(flags, res, fmt.Sprintf("%d open request(s)", len(pending)))
	return nil
}

func cmdTimeouts(ctx context.Context, rt *Runtime, flags ParsedFlags) (int, error) {
	post := flags.Bool("post")
	bc, err := rt.openBus(ctx, flags, !post, true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()
	res, err := bc.Router.Notifications.Timeouts(ctx, post)
	if err != nil {
		return ExitError, err
	}
	code := ExitOK
	for _, it := range res.Timeouts {
		if it.Error != "" {
			code = ExitPartial
			break
		}
	}
	rt.print(flags, res.Timeouts, fmt.Sprintf("%d expired request(s)", len(res.Timeouts)))
	return code, nil
}

func cmdRetryAcks(ctx context.Context, rt *Runtime, flags ParsedFlags) (int, error) {
	bc, err := rt.openBus(ctx, flags, false, true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()
	sent, failed, err := bus.FlushAcks(ctx, bc.Router)
	if err != nil {
		return ExitError, err
	}
	code := ExitOK
	if len(failed) > 0 {
		code = ExitPartial
	}
	rt.print(flags, map[string]any{"sent": sent, "failed": failed}, fmt.Sprintf("sent=%d failed=%d", len(sent), len(failed)))
	return code, nil
}
