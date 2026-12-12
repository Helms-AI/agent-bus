package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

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
  send | reply        [--mention HANDLE] [--responder HANDLE] (repeatable for room posts)
    @handles alert room members. A responder is also mentioned and expected to answer.
    Mentions never authorize commands. Other members still see room posts.
  inbox | wait | watch | spi watch-events  [--mentioned-only]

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

	listening := cmd == "wait" || cmd == "watch" || (cmd == "spi" && len(rest) > 0 && rest[0] == "watch-events")
	if listening {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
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
		if listening && ctx.Err() == context.Canceled && (errors.Is(err, context.Canceled) || errors.Is(err, context.Cause(ctx))) {
			return ExitOK
		}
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

type initialAdapter struct {
	Type string `json:"type"`
}

type initialConfig struct {
	Agent    string                    `json:"agent"`
	Root     string                    `json:"root"`
	Routes   []string                  `json:"routes"`
	Adapters map[string]initialAdapter `json:"adapters"`
}

type initResult struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
	Root    string `json:"root,omitempty"`
	Agent   string `json:"agent,omitempty"`
}

func validateConfigSelectors(flags ParsedFlags) error {
	for _, option := range []string{"config", "profile"} {
		if flags.Has(option) && (len(flags.Strs(option)) != 1 || strings.TrimSpace(flags.Str(option)) == "") {
			return buserr.New("usage", "expected one non-empty --"+option)
		}
	}
	return nil
}

func cmdInit(rt *Runtime, flags ParsedFlags) error {
	if err := validateConfigSelectors(flags); err != nil {
		return err
	}
	runEnv := copyEnv(rt.Env)
	if cfgFlag := flags.Str("config"); cfgFlag != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfgFlag
	}
	profile := cmp.Or(flags.Str("profile"), runEnv["AGENT_BUS_PROFILE"])
	cfgPath, err := config.TargetUserConfigPath(runEnv, profile)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(cfgPath) {
		cfgPath = filepath.Join(rt.CWD, cfgPath)
	}
	base, name := filepath.Dir(cfgPath), filepath.Base(cfgPath)
	if profile != "" {
		base, name = filepath.Dir(base), filepath.Join("profiles", name)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	dir, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer dir.Close()
	if profile != "" {
		if err := dir.Mkdir("profiles", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := dir.Lstat("profiles"); err != nil || !info.IsDir() {
			return buserr.New("bad_config", "profiles must be a directory")
		}
	}
	if info, err := dir.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return buserr.New("bad_config", "configuration must be a regular file")
		}
		if !flags.Bool("force") {
			rt.print(flags, initResult{Path: cfgPath}, "config already exists: "+cfgPath)
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	agent := cmp.Or(flags.Str("agent"), runEnv["AGENT_BUS_AGENT"], "agent-alpha")
	rootDir := cmp.Or(flags.Str("root"), runEnv["AGENT_BUS_ROOT"])
	if rootDir == "" {
		home := runEnv["HOME"]
		if home == "" {
			home, err = os.UserHomeDir()
			if err != nil {
				return err
			}
		}
		rootDir = config.DefaultRoot(runEnv, home)
		if profile != "" {
			rootDir = filepath.Join(rootDir, "profiles", profile)
		}
	}
	if !filepath.IsAbs(rootDir) {
		rootDir = filepath.Join(rt.CWD, rootDir)
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return err
	}
	doc := initialConfig{
		Agent: agent, Root: rootDir, Routes: []string{"local"},
		Adapters: map[string]initialAdapter{"local": {Type: "local"}},
	}
	if err := writeInitialConfig(dir, name, doc, flags.Bool("force")); err != nil {
		return err
	}
	rt.print(flags, initResult{Path: cfgPath, Created: true, Root: rootDir, Agent: agent}, fmt.Sprintf("initialized %s (agent=%s root=%s)", cfgPath, agent, rootDir))
	return nil
}

func writeInitialConfig(dir *os.Root, name string, doc initialConfig, force bool) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	// Publish a complete, private file. Link fails if a concurrent writer
	// already created the profile. Rename replaces only the selected entry.
	tmp := filepath.Join(filepath.Dir(name), ".init-"+rand.Text())
	file, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	_, writeErr := file.Write(append(b, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if force {
		return dir.Rename(tmp, name)
	}
	return dir.Link(tmp, name)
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
