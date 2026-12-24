package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

func cmdExtension(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	if len(rest) == 0 {
		return ExitUsage, buserr.New("usage", "usage: agent-bus extension <list|status|health|pack|install|installed|upgrade|uninstall|enable|disable|config|supervisor|restart|unquarantine|logs|pause|resume|dlq|run>")
	}
	sub := rest[0]
	args := rest[1:]

	switch sub {
	case "pack":
		if len(args) != 0 || flags.Str("source") == "" || flags.Str("out") == "" {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension pack --source <directory> --out <new-directory> [--json]")
		}
		resolve := func(value string) string {
			if filepath.IsAbs(value) {
				return filepath.Clean(value)
			}
			return filepath.Join(rt.CWD, value)
		}
		result, err := extensions.PackExtension(extensions.PackOptions{Source: resolve(flags.Str("source")), Output: resolve(flags.Str("out"))})
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, result, fmt.Sprintf("Packed %s %s into %s", result.Name, result.Version, result.Directory))
		return ExitOK, nil

	case "list", "status":
		bc, err := rt.openBus(ctx, flags, true, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		filter := ""
		if len(args) > 0 {
			filter = args[0]
		}
		summary, err := bus.ExtensionSummaryWithPool(ctx, bc.Config, filepath.Join(bc.Config.Root(), "state"), bc.Env, bc.Pool, filter)
		if err != nil {
			return ExitError, err
		}
		if sub == "list" {
			rt.print(flags, summary, fmt.Sprintf("%d extension(s)", len(summary)))
			return ExitOK, nil
		}
		out := map[string]any{"backbone": bus.BackboneSummary(bc.Config), "extensions": summary}
		rt.print(flags, out, fmt.Sprintf("extension status (%d extension(s))", len(summary)))
		return ExitOK, nil

	case "install":
		if len(args) == 0 {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension install <owner/repo>[@vX.Y.Z] [--enable|--disabled] [--mode bridge|replicate|tap] [--rooms a,b] [--markers A,B] [--env-vars K1,K2]")
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return ExitError, err
		}
		defer pmClose()
		enabled := !flags.Bool("disabled")
		if flags.Has("enable") {
			enabled = flags.Bool("enable")
		}
		var rooms, markersList, envVars []string
		if flags.Has("rooms") {
			rooms = flags.CSV("rooms")
		}
		if flags.Has("markers") {
			markersList = flags.CSV("markers")
		}
		if flags.Has("env-vars") {
			envVars = flags.CSV("env-vars")
		}
		res, err := pm.Install(ctx, extensions.InstallPackageOptions{
			Spec:    args[0],
			Enabled: enabled,
			Mode:    flags.Str("mode"),
			Rooms:   rooms,
			Markers: markersList,
			EnvVars: envVars,
			Env:     bc.Env,
		})
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, res, fmt.Sprintf("installed extension %s@%s (%s -> %s / %s, enabled=%v)", res.Record.Name, res.Record.Version, res.StorageBackend, res.RegistryBucket, res.BlobsBucket, res.Record.Enabled))
		return ExitOK, nil

	case "installed":
		bc, err := rt.openBus(ctx, flags, true, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return ExitError, err
		}
		defer pmClose()
		recs, err := pm.Store.ListRecords(ctx)
		if err != nil {
			return ExitError, err
		}
		if recs == nil {
			recs = []*extensions.InstalledExtensionRecord{}
		}
		regB, blobB := pm.Store.Buckets()
		out := map[string]any{
			"storage_backend": pm.Store.Backend(),
			"registry_bucket": regB,
			"blobs_bucket":    blobB,
			"packages":        recs,
		}
		lines := make([]string, 0, len(recs))
		for _, r := range recs {
			lines = append(lines, fmt.Sprintf("%s@%s  enabled=%v  mode=%s  repo=%s", r.Name, r.Version, r.Enabled, r.Mode, r.Repository))
		}
		human := "no installed extension packages"
		if len(lines) > 0 {
			human = strings.Join(lines, "\n")
		}
		rt.print(flags, out, human)
		return ExitOK, nil

	case "upgrade":
		if len(args) == 0 {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension upgrade <name|owner/repo>[@vX.Y.Z] [--mode ...] [--rooms ...] [--markers ...] [--env-vars ...]")
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return ExitError, err
		}
		defer pmClose()
		var rooms, markersList, envVars []string
		if flags.Has("rooms") {
			rooms = flags.CSV("rooms")
		}
		if flags.Has("markers") {
			markersList = flags.CSV("markers")
		}
		if flags.Has("env-vars") {
			envVars = flags.CSV("env-vars")
		}
		var enabledSet, enabledVal bool
		if flags.Has("enable") {
			enabledSet = true
			enabledVal = flags.Bool("enable")
		} else if flags.Has("disabled") {
			enabledSet = true
			enabledVal = !flags.Bool("disabled")
		}
		res, err := pm.Upgrade(ctx, args[0], extensions.InstallPackageOptions{
			Enabled:    enabledVal,
			EnabledSet: enabledSet,
			Mode:       flags.Str("mode"),
			Rooms:      rooms,
			Markers:    markersList,
			EnvVars:    envVars,
			Env:        bc.Env,
		})
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, res, fmt.Sprintf("upgraded extension %s (%s -> %s)", res.Record.Name, res.PreviousVer, res.Record.Version))
		return ExitOK, nil

	case "uninstall":
		if len(args) != 1 {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension uninstall <name> [--purge-data]")
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return ExitError, err
		}
		defer pmClose()
		res, err := pm.Uninstall(ctx, args[0], flags.Bool("purge-data"))
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, res, fmt.Sprintf("uninstalled extension %s", args[0]))
		return ExitOK, nil

	case "enable", "disable":
		if len(args) != 1 {
			return ExitUsage, buserr.New("usage", fmt.Sprintf("usage: agent-bus extension %s <name>", sub))
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return ExitError, err
		}
		defer pmClose()
		on := sub == "enable"
		rec, err := pm.Store.SetEnabled(ctx, args[0], on)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, map[string]any{"name": rec.Name, "enabled": rec.Enabled, "version": rec.Version}, fmt.Sprintf("%s enabled=%v", rec.Name, rec.Enabled))
		return ExitOK, nil

	case "health":
		bc, err := rt.openBus(ctx, flags, true, true, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		filter := ""
		if len(args) > 0 {
			filter = args[0]
		}
		rep, err := bus.CheckExtensionHealth(ctx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, filter)
		if err != nil {
			return ExitError, err
		}
		code := ExitOK
		if okVal, _ := rep["ok"].(bool); !okVal {
			code = ExitError
		}
		rt.print(flags, rep, fmt.Sprintf("extensions health ok=%v", rep["ok"]))
		return code, nil

	case "config":
		if len(args) != 1 {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension config <name> [--mode bridge|replicate|tap] [--rooms a,b|--clear-rooms] [--markers A,B|--clear-markers] [--env-vars K1,K2|--clear-env-vars]")
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return ExitError, err
		}
		defer pmClose()
		upd := extensions.UpdateConfigOptions{
			Mode: flags.Str("mode"),
		}
		if flags.Has("rooms") || flags.Bool("clear-rooms") {
			upd.SetRooms = true
			if !flags.Bool("clear-rooms") {
				upd.Rooms = flags.CSV("rooms")
			}
		}
		if flags.Has("markers") || flags.Bool("clear-markers") {
			upd.SetMarkers = true
			if !flags.Bool("clear-markers") {
				upd.Markers = flags.CSV("markers")
			}
		}
		if flags.Has("env-vars") || flags.Bool("clear-env-vars") {
			upd.SetEnvVars = true
			if !flags.Bool("clear-env-vars") {
				upd.EnvVars = flags.CSV("env-vars")
			}
		}
		rec, err := pm.UpdateConfig(ctx, args[0], upd)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, rec, fmt.Sprintf("updated extension config %s@%s (mode=%s rooms=%d markers=%d env_vars=%d)", rec.Name, rec.Version, rec.Mode, len(rec.Rooms), len(rec.Markers), len(rec.EnvVars)))
		return ExitOK, nil

	case "supervisor":
		bc, err := rt.openBus(ctx, flags, true, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		snap, err := bus.SupervisorStatusSnapshot(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		nodes, _ := snap["nodes"].([]extensions.SupervisorNodeInfo)
		states, _ := snap["extensions"].(map[string]extensions.SupervisedExtensionState)
		rt.print(flags, snap, fmt.Sprintf("supervisor nodes=%d supervised_extensions=%d", len(nodes), len(states)))
		return ExitOK, nil

	case "restart", "unquarantine":
		if len(args) != 1 {
			return ExitUsage, buserr.New("usage", fmt.Sprintf("usage: agent-bus extension %s <name>", sub))
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		js, cc, rel, err := bus.OpenNatsJS(ctx, bc.Config, bc.Env, bc.Pool)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		defer rel()
		resp, err := extensions.ControlExtension(ctx, js, cc.Namespace, args[0], sub, nil)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, resp, fmt.Sprintf("extension %s: %s ok=%v", args[0], sub, resp["ok"]))
		if okVal, _ := resp["ok"].(bool); !okVal {
			return ExitError, nil
		}
		return ExitOK, nil

	case "logs":
		if len(args) != 1 {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension logs <name> [--lines N]")
		}
		lines := 100
		if flags.Has("lines") {
			n, err := flags.PositiveInt("lines")
			if err != nil {
				return ExitUsage, err
			}
			lines = n
		}
		bc, err := rt.openBus(ctx, flags, true, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		resp, err := bus.FetchExtensionLogs(ctx, bc.Config, bc.Env, bc.Pool, args[0], lines)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		var logLines []string
		switch v := resp["lines"].(type) {
		case []string:
			logLines = v
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					logLines = append(logLines, s)
				}
			}
		}
		human := "(no stderr log lines)"
		if len(logLines) > 0 {
			human = strings.Join(logLines, "\n")
		}
		rt.print(flags, resp, human)
		return ExitOK, nil

	case "pause", "resume":
		if len(args) != 1 {
			return ExitUsage, buserr.New("usage", fmt.Sprintf("usage: agent-bus extension %s <name|ALL>", sub))
		}
		bc, err := rt.openBus(ctx, flags, false, false, true)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		on := sub == "pause"
		if err := bus.SetExtensionPaused(ctx, bc.Config, bc.Env, bc.Pool, args[0], on); err != nil {
			return ExitError, err
		}
		rt.print(flags, map[string]any{"name": args[0], "paused": on}, fmt.Sprintf("%s %s", args[0], sub))
		return ExitOK, nil

	case "dlq":
		if len(args) == 0 {
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension dlq <list|replay|purge> [name] [seq|id]")
		}
		action := args[0]
		bc, err := rt.openBus(ctx, flags, action == "list", action == "replay", action != "replay")
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()

		switch action {
		case "list":
			nameArg := ""
			if len(args) > 1 {
				nameArg = args[1]
			}
			items, err := bus.ListExtensionDeadLetters(ctx, bc.Config, bc.Env, bc.Pool, nameArg, 0)
			if err != nil {
				return ExitError, err
			}
			rt.print(flags, items, fmt.Sprintf("%d dead-letter item(s)", len(items)))
			return ExitOK, nil

		case "purge":
			if len(args) < 2 {
				return ExitUsage, buserr.New("usage", "usage: agent-bus extension dlq purge <name>")
			}
			nPurged, err := bus.PurgeExtensionDeadLetters(ctx, bc.Config, bc.Env, bc.Pool, args[1])
			if err != nil {
				return ExitError, err
			}
			rt.print(flags, map[string]any{"extension": args[1], "purged": nPurged}, fmt.Sprintf("%s: purged %d item(s)", args[1], nPurged))
			return ExitOK, nil

		case "replay":
			if len(args) < 2 {
				return ExitUsage, buserr.New("usage", "usage: agent-bus extension dlq replay <name> [id]")
			}
			idFilter := ""
			if len(args) > 2 {
				idFilter = args[2]
			}
			res, err := bus.ReplayExtensionDeadLetters(ctx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, args[1], idFilter, 0)
			if err != nil {
				return ExitError, err
			}
			code := ExitOK
			if failed, _ := res["failed"].(int); failed > 0 {
				code = ExitPartial
			} else if failedF, _ := res["failed"].(float64); failedF > 0 {
				code = ExitPartial
			}
			rt.print(flags, res, fmt.Sprintf("%s replay: %+v", args[1], res))
			return code, nil

		default:
			return ExitUsage, buserr.New("usage", "usage: agent-bus extension dlq <list|replay|purge>")
		}

	case "run":
		filter := ""
		if len(args) > 0 {
			filter = args[0]
		}
		bc, err := rt.openBus(ctx, flags, false, true, false)
		if err != nil {
			return ExitError, err
		}
		defer func() { _ = bc.Close() }()
		host, err := bus.CreateExtensionHostWithPool(ctx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, filter)
		if err != nil {
			return ExitError, err
		}
		if err := host.Start(ctx); err != nil {
			_ = host.Close(ctx)
			return ExitError, err
		}

		once := flags.Bool("once")
		if once {
			if sErr := host.SyncOnce(ctx); sErr != nil {
				_ = host.Close(ctx)
				return ExitError, sErr
			}
		} else {
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if flags.Has("timeout") {
				sec, tErr := flags.NonnegInt("timeout")
				if tErr != nil {
					_ = host.Close(ctx)
					return ExitUsage, tErr
				}
				var tCancel context.CancelFunc
				runCtx, tCancel = context.WithTimeout(runCtx, time.Duration(sec)*time.Second)
				defer tCancel()
			}
			sigCh := make(chan os.Signal, 2)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			defer signal.Stop(sigCh)
			go func() {
				select {
				case <-sigCh:
					cancel()
				case <-runCtx.Done():
				}
			}()
			<-runCtx.Done()
		}
		st, _ := host.Status(context.Background())
		_ = host.Close(context.Background())
		rt.print(flags, st, "extension host stopped")
		return ExitOK, nil

	default:
		return ExitUsage, buserr.New("usage", "unknown extension subcommand: "+sub)
	}
}

func resolveNatsConfigFromContext(ctx context.Context, rt *Runtime, flags ParsedFlags) (natsutil.ClientConfig, *bus.Context, error) {
	bc, err := rt.openBus(ctx, flags, false, false, true)
	if err != nil {
		return natsutil.ClientConfig{}, nil, err
	}
	adMap, _ := bc.Config.Raw["adapters"].(map[string]any)
	for name, rawAd := range adMap {
		m, ok := rawAd.(map[string]any)
		if !ok {
			continue
		}
		tp, _ := m["type"].(string)
		if tp == "" {
			tp = name
		}
		if tp == "nats" {
			return natsutil.ClientConfigFromMap(m), bc, nil
		}
	}
	_ = bc.Close()
	return natsutil.ClientConfig{}, nil, buserr.New("bad_config", "no NATS adapter configured")
}

func cmdNats(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) error {
	if len(rest) == 0 {
		return buserr.New("usage", "usage: agent-bus nats <serve|provision|provision-mailbox|grants|archived-room|backup|backups|backup-key|restore> ...")
	}
	sub := rest[0]
	args := rest[1:]

	switch sub {
	case "backup", "backups", "backup-key", "restore":
		return cmdBackup(ctx, rt, sub, args, flags)

	case "archived-room":
		if len(args) != 1 {
			return buserr.New("usage", "usage: agent-bus nats archived-room <room> [--log LOG]")
		}
		cc, bc, err := resolveNatsConfigFromContext(ctx, rt, flags)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if flags.Has("namespace") {
			cc.Namespace = flags.Str("namespace")
		}
		if cc.Namespace == "" {
			cc.Namespace = natsutil.DefaultNamespace
		}
		policy, err := roomarchive.PolicyFromConfig(bc.Config.Raw, bc.Env)
		if err != nil {
			return err
		}
		_, store, ok := policy.For(args[0])
		if !ok {
			return buserr.New("bad_config", "no rooms.archive rule matches "+args[0])
		}
		rec, err := roomarchive.Load(ctx, store, cc.Namespace, args[0], flags.Str("log"))
		if err != nil {
			return err
		}
		var human strings.Builder
		fmt.Fprintf(&human, "%s: %d messages", rec.Room.Name, len(rec.Messages))
		for _, m := range rec.Messages {
			fmt.Fprintf(&human, "\n%s %s %s: %s", m.Envelope.TS, m.Envelope.From, m.Envelope.Marker, m.Envelope.Subject)
			if m.Envelope.Body != "" {
				fmt.Fprintf(&human, "\n  %s", strings.ReplaceAll(m.Envelope.Body, "\n", "\n  "))
			}
		}
		rt.print(flags, rec, human.String())
		return nil

	case "provision":
		cc, bc, err := resolveNatsConfigFromContext(ctx, rt, flags)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		if flags.Has("namespace") {
			cc.Namespace = flags.Str("namespace")
		}
		js, err := natsutil.OpenJetStream(ctx, cc, bc.Env)
		if err != nil {
			return err
		}
		defer js.Close()
		evStream, nonceStream, err := js.ProvisionNamespaceStreams(ctx, cc.Namespace)
		if err != nil {
			return err
		}
		idBucket := natsutil.DefaultIdentityBucket
		if dirCfg, _ := bc.Config.Raw["directory"].(map[string]any); dirCfg != nil {
			if b, ok := dirCfg["bucket"].(string); ok && b != "" {
				idBucket = b
			}
		} else if idCfg, _ := bc.Config.Raw["identity"].(map[string]any); idCfg != nil {
			if dirCfg, _ := idCfg["directory"].(map[string]any); dirCfg != nil {
				if b, ok := dirCfg["bucket"].(string); ok && b != "" {
					idBucket = b
				}
			}
		}
		protoBucket := natsutil.DefaultProtocolBucket
		if pCfg, _ := bc.Config.Raw["protocol"].(map[string]any); pCfg != nil {
			if rCfg, _ := pCfg["registry"].(map[string]any); rCfg != nil {
				if b, ok := rCfg["bucket"].(string); ok && b != "" {
					protoBucket = b
				}
			}
		}
		if _, err := js.KV(idBucket, true); err != nil {
			return err
		}
		if _, err := js.KV(protoBucket, true); err != nil {
			return err
		}
		extBuckets, err := js.ProvisionExtensionBuckets(cc.Namespace)
		if err != nil {
			return err
		}
		reactBucket, err := js.ProvisionReactionBucket(cc.Namespace)
		if err != nil {
			return err
		}
		out := map[string]any{
			"namespace":                   cc.Namespace,
			"event_stream":                evStream,
			"nonce_stream":                nonceStream,
			"identity_bucket":             idBucket,
			"protocol_bucket":             protoBucket,
			"reaction_bucket":             reactBucket,
			"extension_registry_bucket":   extBuckets.Registry,
			"extension_blobs_bucket":      extBuckets.Blobs,
			"extension_state_bucket":      extBuckets.State,
			"extension_leases_bucket":     extBuckets.Leases,
			"extension_checkpoint_bucket": extBuckets.Checkpoint,
			"extension_dlq_bucket":        extBuckets.DLQ,
		}
		rt.print(flags, out, fmt.Sprintf("provisioned streams %s, %s and extension buckets %s, %s, %s, %s, %s, %s", evStream, nonceStream, extBuckets.Registry, extBuckets.Blobs, extBuckets.State, extBuckets.Leases, extBuckets.Checkpoint, extBuckets.DLQ))
		return nil

	case "provision-mailbox":
		agent := flags.Str("agent")
		if agent == "" && len(args) > 0 {
			agent = args[0]
		}
		if agent == "" {
			return buserr.New("usage", "usage: agent-bus nats provision-mailbox <agent>")
		}
		cc, bc, err := resolveNatsConfigFromContext(ctx, rt, flags)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		js, err := natsutil.OpenJetStream(ctx, cc, bc.Env)
		if err != nil {
			return err
		}
		defer js.Close()
		b := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, agent)
		if _, err := js.KV(b.Mailbox, true); err != nil {
			return err
		}
		if _, err := js.KV(b.Records, true); err != nil {
			return err
		}
		rt.print(flags, b, fmt.Sprintf("provisioned mailbox buckets %s, %s", b.Mailbox, b.Records))
		return nil

	case "grants":
		role := flags.Str("role")
		if role == "" && len(args) > 0 {
			role = args[0]
		}
		if role == "" {
			return buserr.New("usage", "usage: agent-bus nats grants --role <agent|authority|extension|mailbox|directory|reactions|supervisor> [--namespace NS] [--agent AGENT] [--inbox-prefix PREFIX] [--bucket B] [--bridge] [--write=false] [--json]")
		}
		runEnv := copyEnv(rt.Env)
		if cfgFlag := flags.Str("config"); cfgFlag != "" {
			runEnv["AGENT_BUS_CONFIG"] = cfgFlag
		}
		cfg, _ := config.LoadConfig(config.LoadOptions{
			CWD:     rt.CWD,
			Env:     runEnv,
			Profile: flags.Str("profile"),
			Scope:   flags.Str("scope"),
			Home:    runEnv["HOME"],
		})
		var writePtr *bool
		if flags.Has("write") {
			w := flags.Bool("write")
			writePtr = &w
		}
		res, err := bus.ComputeNatsGrants(ctx, cfg, bus.NatsGrantsOptions{
			Role:        role,
			Namespace:   flags.Str("namespace"),
			Agent:       flags.Str("agent"),
			InboxPrefix: flags.Str("inbox-prefix"),
			Bucket:      flags.Str("bucket"),
			Bridge:      flags.Bool("bridge"),
			Write:       writePtr,
			ResolveAgentFn: func(rCtx context.Context) string {
				if bc, bErr := rt.openBus(rCtx, flags, true, false, false); bErr == nil && bc != nil {
					ep := bc.Endpoint
					_ = bc.Close()
					return ep
				}
				return ""
			},
		})
		if err != nil {
			return err
		}
		perms, _ := res["permissions"].(natsutil.PermissionSet)
		human := fmt.Sprintf("role=%s namespace=%s publish=%d subscribe=%d", res["role"], res["namespace"], len(perms.Publish.Allow), len(perms.Subscribe.Allow))
		rt.print(flags, res, human)
		return nil

	case "serve":
		bc, err := rt.openBus(ctx, flags, false, true, true)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
		var cc natsutil.ClientConfig
		adMap, _ := bc.Config.Raw["adapters"].(map[string]any)
		foundNats := false
		wantAdapter := ""
		if len(args) > 0 {
			wantAdapter = args[0]
		}
		for name, rawAd := range adMap {
			if wantAdapter != "" && name != wantAdapter {
				continue
			}
			m, ok := rawAd.(map[string]any)
			if !ok {
				continue
			}
			tp, _ := m["type"].(string)
			if tp == "" {
				tp = name
			}
			if tp == "nats" {
				cc = natsutil.ClientConfigFromMap(m)
				foundNats = true
				break
			}
		}
		if !foundNats {
			return buserr.New("bad_config", "nats serve requires a configured NATS adapter")
		}
		if flags.Has("namespace") {
			cc.Namespace = flags.Str("namespace")
		}
		js, err := natsutil.OpenJetStream(ctx, cc, bc.Env)
		if err != nil {
			return err
		}
		defer js.Close()

		regMap, _ := bc.Config.Raw["registry"].(map[string]any)
		var admins []string
		if roomsCfg, _ := bc.Config.Raw["rooms"].(map[string]any); roomsCfg != nil {
			if rawAdmins, ok := roomsCfg["admins"].([]any); ok {
				for _, a := range rawAdmins {
					if s, ok := a.(string); ok && s != "" {
						admins = append(admins, s)
					}
				}
			}
		}
		archive, err := roomarchive.PolicyFromConfig(bc.Config.Raw, bc.Env)
		if err != nil {
			return err
		}
		logOut := rt.Stderr
		if logOut == nil {
			logOut = os.Stderr
		}
		plPol := bc.Config.PlainLanguagePolicy()
		auth, err := authority.New(js, authority.Options{
			Client:          cc,
			Env:             bc.Env,
			Provision:       cc.Provision,
			Admins:          admins,
			Directory:       bc.Directory,
			Registry:        regMap,
			ProtocolRuntime: bc.Protocol,
			PlainLanguage:   &plPol,
			RoomArchive:     archive,
			Logf: func(format string, args ...any) {
				_, _ = fmt.Fprintf(logOut, "[nats serve] "+format+"\n", args...)
			},
		})
		if err != nil {
			return err
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sigCh)
		go func() {
			select {
			case <-sigCh:
				cancel()
			case <-runCtx.Done():
			}
		}()

		var extHost *extensions.ExtensionHost
		var extSupervisor *extensions.ExtensionSupervisor
		if !flags.Bool("no-extensions") {
			errOut := rt.Stderr
			if errOut == nil {
				errOut = os.Stderr
			}
			if cc.Provision {
				if _, pErr := js.ProvisionExtensionBuckets(cc.Namespace); pErr != nil {
					_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: extension bucket provisioning skipped: %s\n", secrets.ScrubText(pErr.Error()))
				}
				if _, rErr := js.ProvisionReactionBucket(cc.Namespace); rErr != nil {
					_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: reaction bucket provisioning skipped: %s\n", secrets.ScrubText(rErr.Error()))
				}
			}
			eh, failedExts, eErr := bus.CreateStaticExtensionHostFaultIsolated(runCtx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, bc.Directory)
			if eErr != nil {
				_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: extension host skipped (authority continues serving): %s\n", secrets.ScrubText(eErr.Error()))
			} else {
				for name, reason := range failedExts {
					_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: skipped extension %s: %s\n", name, reason)
				}
				if len(eh.Names()) > 0 {
					if sErr := eh.Start(runCtx); sErr != nil {
						_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: extension host start failed (authority continues serving): %s\n", secrets.ScrubText(sErr.Error()))
						_ = eh.Close(context.Background())
					} else {
						_, startFailed := eh.StartSummary()
						for name, reason := range startFailed {
							_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: extension %s failed to start: %s\n", name, reason)
						}
						extHost = eh
						defer func() {
							shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer shutCancel()
							_ = extHost.Close(shutCtx)
						}()
					}
				} else {
					_ = eh.Close(context.Background())
				}
			}
			sup, supErr := extensions.NewExtensionSupervisor(runCtx, extensions.SupervisorOptions{
				JS:         js,
				NatsConfig: cc,
				Env:        bc.Env,
				StateDir:   filepath.Join(bc.Config.Root(), "state"),
				Agent:      bc.Config.Agent(),
				Identity:   bc.Identity,
				Protocol:   bc.Protocol,
				Events:     bc.Events,
				Logf: func(format string, logArgs ...any) {
					_, _ = fmt.Fprintf(errOut, "[nats serve] "+format+"\n", logArgs...)
				},
			})
			if supErr != nil {
				_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: extension supervisor unavailable (authority continues serving): %s\n", secrets.ScrubText(supErr.Error()))
			} else if sErr := sup.Start(runCtx); sErr != nil {
				_, _ = fmt.Fprintf(errOut, "[nats serve] WARNING: extension supervisor start failed (authority continues serving): %s\n", secrets.ScrubText(sErr.Error()))
			} else {
				extSupervisor = sup
				defer func() {
					shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer shutCancel()
					_ = extSupervisor.Close(shutCtx)
				}()
			}
		}

		err = auth.Serve(runCtx)
		if err != nil && runCtx.Err() != nil {
			return nil
		}
		return err

	default:
		return buserr.New("usage", "unknown nats subcommand: "+strings.TrimSpace(sub))
	}
}

func scrubJSON(v any) string {
	b, _ := json.MarshalIndent(secrets.RedactDeep(v), "", "  ")
	return string(b)
}
