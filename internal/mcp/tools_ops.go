package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/crypto"
	"github.com/ryanhelms/agent-bus/internal/enroll"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/extensions"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/secrets"
	"github.com/ryanhelms/agent-bus/internal/state"
	"github.com/ryanhelms/agent-bus/internal/version"
)

type openBusFunc func(ctx context.Context, env map[string]string, extra ...func(*bus.OpenOptions)) (*bus.Context, error)

func registerOperationalTools(reg *ToolRegistry, opts ServerOptions, openBus openBusFunc) {
	profilePat := map[string]any{"pattern": "^[a-z0-9][a-z0-9_-]{0,63}$"}
	envVarPat := map[string]any{"pattern": "^[A-Za-z_][A-Za-z0-9_]*$"}
	nsPat := map[string]any{"pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$"}
	bucketPat := map[string]any{"pattern": "^[A-Za-z0-9_-]{1,64}$"}
	agentPat := map[string]any{"pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$"}
	adapterPat := map[string]any{"pattern": "^(ALL|[a-z][a-z0-9_-]{0,31})$"}
	extPat := map[string]any{"pattern": "^[a-z0-9][a-z0-9-]{0,31}$"}

	// ---- Records (Claim Check Queue) ----
	reg.Register(ToolDef{
		Name:        "records",
		Description: "Inspect, claim, and resolve queued external tracker records (list, next, claim, show, done, skip, fail).",
		InputSchema: objSchema(map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list", "next", "claim", "show", "done", "skip", "fail"},
				"description": "Record queue operation to perform.",
			},
			"id":     strProp("Record ID (required for show, done, skip, fail).", map[string]any{"minLength": 1, "maxLength": 128}),
			"lease":  strProp("Lease token returned by next or claim (verified on done, skip, fail).", map[string]any{"minLength": 1, "maxLength": 128}),
			"ref":    strProp("External comment ID or reference URL recorded on done.", map[string]any{"minLength": 1, "maxLength": 2048}),
			"reason": strProp("Short reason recorded on skip or fail.", map[string]any{"minLength": 1, "maxLength": 1024}),
			"issue":  strProp("Optional external issue key filter (for list) or metadata (for done).", map[string]any{"minLength": 1, "maxLength": 128}),
			"status": map[string]any{
				"type":        "string",
				"enum":        []string{"pending", "claimed", "done", "failed"},
				"description": "Filter records by lifecycle status (for list).",
			},
			"limit": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     500,
				"description": "Maximum number of records to claim (default 1) or return from list.",
			},
		}, "action"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			action := strVal(args["action"])
			readOnly := action == "list" || action == "show"
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.NeedProtocol = false
				o.ReadOnly = readOnly
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Sink == nil {
				return nil, false, buserr.New("not_found", "record sink unavailable")
			}

			switch action {
			case "list":
				statusFilter := strVal(args["status"])
				var res []map[string]any
				if statusFilter != "" {
					res, err = bc.Sink.List(ctx, statusFilter)
				} else {
					res, err = bc.Sink.List(ctx)
				}
				if err != nil {
					return nil, false, err
				}
				if issueFilter := strings.TrimSpace(strVal(args["issue"])); issueFilter != "" {
					filtered := make([]map[string]any, 0, len(res))
					for _, rec := range res {
						if tMap, _ := rec["target"].(map[string]any); tMap != nil {
							if iss, _ := tMap["issue"].(string); strings.EqualFold(iss, issueFilter) {
								filtered = append(filtered, rec)
							}
						}
					}
					res = filtered
				}
				if lim, ok := strictSafeInt(args["limit"]); ok && lim > 0 && len(res) > lim {
					res = res[:lim]
				}
				if res == nil {
					res = []map[string]any{}
				}
				return res, false, nil

			case "show":
				id := strVal(args["id"])
				if id == "" {
					return nil, false, buserr.New("usage", "records show requires id")
				}
				rec, err := bc.Sink.Get(ctx, id)
				if err != nil {
					return nil, false, err
				}
				if rec == nil {
					return nil, false, buserr.New("not_found", "record not found: "+id)
				}
				return rec, false, nil

			case "next":
				item, err := bc.Sink.Next(ctx)
				if err != nil {
					return nil, false, err
				}
				if item == nil {
					return map[string]any{"record": nil}, false, nil
				}
				return item, false, nil

			case "claim":
				lim := 1
				if l, ok := strictSafeInt(args["limit"]); ok && l > 0 {
					lim = l
				}
				res, err := bc.Sink.Claim(ctx, lim)
				if err != nil {
					return nil, false, err
				}
				if res == nil {
					res = []map[string]any{}
				}
				return res, false, nil

			case "done":
				id := strVal(args["id"])
				if id == "" {
					return nil, false, buserr.New("usage", "records done requires id")
				}
				meta := map[string]any{}
				if l := strVal(args["lease"]); l != "" {
					meta["lease"] = l
				}
				if r := strVal(args["ref"]); r != "" {
					meta["ref"] = r
				}
				if iss := strVal(args["issue"]); iss != "" {
					meta["issue"] = iss
				}
				res, err := bc.Sink.Done(ctx, id, meta)
				return res, false, err

			case "skip":
				id := strVal(args["id"])
				if id == "" {
					return nil, false, buserr.New("usage", "records skip requires id")
				}
				reason := strVal(args["reason"])
				lease := strVal(args["lease"])
				var res map[string]any
				if lease != "" {
					res, err = bc.Sink.Skip(ctx, id, reason, lease)
				} else {
					res, err = bc.Sink.Skip(ctx, id, reason)
				}
				return res, false, err

			case "fail":
				id := strVal(args["id"])
				if id == "" {
					return nil, false, buserr.New("usage", "records fail requires id")
				}
				reason := strVal(args["reason"])
				lease := strVal(args["lease"])
				var res map[string]any
				if lease != "" {
					res, err = bc.Sink.Fail(ctx, id, reason, lease)
				} else {
					res, err = bc.Sink.Fail(ctx, id, reason)
				}
				return res, false, err

			default:
				return nil, false, buserr.New("usage", "unknown records action: "+action)
			}
		},
	})

	// ---- Deployment, Setup & Config ----
	reg.Register(ToolDef{
		Name:        "setup_status",
		Description: "Inspect local config, routes, active profile, embedded/external NATS mode, service.json, and onboarding.json readiness summary.",
		InputSchema: objSchema(map[string]any{
			"profile": strProp("Optional named trusted profile to inspect.", profilePat),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(_ context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{
				CWD:     opts.CWD,
				Env:     env,
				Profile: strVal(args["profile"]),
			})
			if err != nil {
				return nil, false, err
			}
			svcDesc := bus.ReadServiceDescriptor(cfg.Root())
			onboard := readOnboardingDescriptor(cfg.Root())
			onboardPath := filepath.Join(cfg.Root(), "onboarding.json")

			running, _ := svcDesc["running"].(bool)
			healthy, _ := svcDesc["healthy"].(bool)
			draining, _ := svcDesc["draining"].(bool)
			serviceHealthy := running && healthy && !draining
			extURL := configuredExternalNATSURL(cfg, svcDesc)

			mode := "local"
			natsMode := "none"
			natsURL := ""
			ready := true

			if running {
				mode = "service"
				natsMode = "embedded"
				if sm, _ := svcDesc["mode"].(string); sm == "external" {
					natsMode = "external"
				}
				if u, _ := svcDesc["nats_url"].(string); u != "" {
					natsURL = scrubNATSURL(u)
				}
				ready = serviceHealthy
			} else if extURL != "" {
				mode = "external"
				natsMode = "external"
				natsURL = extURL
				ready = true
			} else if _, natsAd := activeNATSAdapter(cfg); natsAd != nil {
				mode = "service"
				natsMode = "embedded"
				if cc := natsutil.ClientConfigFromMap(natsAd); len(cc.Servers) > 0 {
					natsURL = scrubNATSURL(cc.Servers[0])
				}
				ready = false
			} else if onboard != nil {
				if om, _ := onboard["mode"].(string); om != "" {
					mode = om
				}
			}

			out := map[string]any{
				"version":         version.Version,
				"wire_version":    version.WireVersion,
				"wire_versions":   slices.Clone(version.WireVersions),
				"wire_codec":      cfg.WireCodec(),
				"ready":           ready,
				"configured":      len(cfg.Sources) > 0 || onboard != nil,
				"onboarded":       onboard != nil,
				"mode":            mode,
				"nats_mode":       natsMode,
				"nats_url":        nullIfBlank(natsURL),
				"profile":         nullIfBlank(cfg.Profile),
				"root":            cfg.Root(),
				"routes":          cfg.Routes(),
				"config_files":    cfg.Sources,
				"backbone":        bus.BackboneSummary(cfg),
				"service":         svcDesc,
				"onboarding":      onboard,
				"onboarding_path": onboardPath,
				"harnesses":       bus.DetectInstalledHarnesses(env),
			}
			if onboard != nil {
				if fb, _ := onboard["fallback_reason"].(string); strings.TrimSpace(fb) != "" {
					out["onboarding_fallback"] = strings.TrimSpace(fb)
				}
			}
			if svcDesc != nil {
				if le, _ := svcDesc["last_error"].(string); strings.TrimSpace(le) != "" {
					out["service_last_error"] = strings.TrimSpace(le)
				}
			}
			if stale := bus.DetectStaleProcesses(env, version.Version); len(stale) > 0 {
				out["stale_processes"] = stale
			}
			return secrets.RedactDeep(out), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "setup_configure",
		Description: "Configure or repair Agent Bus mode (auto, service, local, or external NATS) and write trusted profile settings. Never accepts literal passwords or tokens.",
		InputSchema: objSchema(map[string]any{
			"mode": map[string]any{
				"type":        "string",
				"enum":        []string{"auto", "service", "local", "external"},
				"description": "Target transport mode (default auto).",
			},
			"external_nats": strProp("External NATS server URL(s) without embedded credentials (e.g. tls://nats.example.com:4222).", map[string]any{"maxLength": 2048}),
			"ca_file":       strProp("Path to PEM TLS CA certificate file.", map[string]any{"maxLength": 1024}),
			"token_env":     strProp("Environment variable name holding a NATS auth token (never a literal value).", envVarPat),
			"user_env":      strProp("Environment variable name holding a NATS username.", envVarPat),
			"password_env":  strProp("Environment variable name holding a NATS password (never a literal value).", envVarPat),
			"creds_file":    strProp("Path to a NATS .creds authentication file.", map[string]any{"maxLength": 1024}),
			"profile":       strProp("Optional named profile to write/configure.", profilePat),
			"root":          strProp("Optional Agent Bus state root directory.", map[string]any{"maxLength": 1024}),
			"host":          strProp("Bind host for local embedded NATS service.", map[string]any{"maxLength": 256}),
			"port":          map[string]any{"type": "integer", "minimum": 1, "maximum": 65535, "description": "TCP port for local embedded NATS service."},
			"namespace":     strProp("JetStream namespace slug (default bus).", nsPat),
			"no_tls":        boolProp("Disable TLS for loopback embedded NATS service."),
			"agent":         strProp("Optional static default agent id.", agentPat),
			"wire_codec": map[string]any{
				"type":        "string",
				"enum":        []string{"auto", "protobuf-v2", "json-v1"},
				"description": "Optional wire serialization codec policy (auto, protobuf-v2, or json-v1).",
			},
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			if err := rejectURLCredentials(strVal(args["external_nats"])); err != nil {
				return nil, false, err
			}
			if opts.SetupFn == nil {
				return nil, false, buserr.New("unavailable", "setup_configure is not enabled on this MCP server instance")
			}
			res, err := opts.SetupFn(ctx, opts.CWD, env, args)
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "config_explain",
		Description: "Explain effective Agent Bus configuration, source files, active profile, routes, ignored project keys, and secret-scrubbed adapters/extensions.",
		InputSchema: objSchema(map[string]any{
			"profile": strProp("Optional named profile to load.", profilePat),
			"scope": map[string]any{
				"type":        "string",
				"enum":        []string{"exact", "ancestors", "global"},
				"description": "Optional project config lookup scope override.",
			},
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{
				CWD:     opts.CWD,
				Env:     env,
				Profile: strVal(args["profile"]),
				Scope:   strVal(args["scope"]),
			})
			if err != nil {
				return nil, false, err
			}
			extSummary, extErr := bus.ExtensionSummary(ctx, cfg, filepath.Join(cfg.Root(), "state"), env, "")
			if extErr != nil {
				extSummary = map[string]any{}
			}
			sanitizedRaw := sanitizeConfigMap(cfg.Raw)
			sanitizedMap, _ := sanitizedRaw.(map[string]any)
			adaptersSummary := map[string]any{}
			if am, _ := sanitizedMap["adapters"].(map[string]any); am != nil {
				adaptersSummary = am
			}
			out := map[string]any{
				"profile":         nullIfBlank(cfg.Profile),
				"root":            cfg.Root(),
				"agent":           nullIfBlank(cfg.Agent()),
				"routes":          cfg.Routes(),
				"wire_codec":      cfg.WireCodec(),
				"wire_versions":   slices.Clone(version.WireVersions),
				"plain_language":  cfg.PlainLanguagePolicy().ToMap(),
				"sources":         cfg.Sources,
				"provenance":      cfg.Provenance,
				"project_ignored": cfg.ProjectIgnored,
				"backbone":        bus.BackboneSummary(cfg),
				"adapters":        adaptersSummary,
				"extensions":      extSummary,
				"effective":       sanitizedRaw,
			}
			return secrets.RedactDeep(out), false, nil
		},
	})

	// ---- Service Lifecycle & Updates ----
	reg.Register(ToolDef{
		Name:        "service_control",
		Description: "Install, start, stop, restart, or uninstall the local Agent Bus background service.",
		InputSchema: objSchema(map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"install", "start", "stop", "restart", "uninstall"},
				"description": "Service lifecycle action to execute.",
			},
			"profile":       strProp("Optional named profile.", profilePat),
			"root":          strProp("Optional Agent Bus state root directory.", map[string]any{"maxLength": 1024}),
			"external_nats": strProp("External NATS server URL(s) without embedded credentials.", map[string]any{"maxLength": 2048}),
			"host":          strProp("Bind host for embedded NATS server.", map[string]any{"maxLength": 256}),
			"port":          map[string]any{"type": "integer", "minimum": 1, "maximum": 65535, "description": "TCP port for embedded NATS server."},
			"namespace":     strProp("JetStream namespace slug.", nsPat),
			"ca_file":       strProp("Path to PEM TLS CA certificate file.", map[string]any{"maxLength": 1024}),
			"token_env":     strProp("Environment variable name holding a NATS auth token.", envVarPat),
			"user_env":      strProp("Environment variable name holding a NATS username.", envVarPat),
			"password_env":  strProp("Environment variable name holding a NATS password.", envVarPat),
			"creds_file":    strProp("Path to a NATS .creds authentication file.", map[string]any{"maxLength": 1024}),
			"no_tls":        boolProp("Disable TLS for loopback embedded NATS."),
			"write_profile": boolProp("Write or update trusted user profile during install/start."),
		}, "action"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			if err := rejectURLCredentials(strVal(args["external_nats"])); err != nil {
				return nil, false, err
			}
			if opts.ServiceControlFn == nil {
				return nil, false, buserr.New("unavailable", "service_control is not enabled on this MCP server instance")
			}
			res, err := opts.ServiceControlFn(ctx, opts.CWD, env, args)
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "service_logs",
		Description: "Read recent secret-scrubbed log lines from the local Agent Bus background service.",
		InputSchema: objSchema(map[string]any{
			"lines":   map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "description": "Maximum number of trailing log lines to return."},
			"profile": strProp("Optional named profile.", profilePat),
			"root":    strProp("Optional Agent Bus state root directory.", map[string]any{"maxLength": 1024}),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			if opts.ServiceLogsFn == nil {
				return nil, false, buserr.New("unavailable", "service_logs is not enabled on this MCP server instance")
			}
			res, err := opts.ServiceLogsFn(ctx, opts.CWD, env, args)
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "update_check",
		Description: "Check GitHub Releases for a signed Agent Bus binary update using configured channel and ETag cache.",
		InputSchema: objSchema(map[string]any{
			"profile": strProp("Optional named profile.", profilePat),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			if opts.UpdateCheckFn == nil {
				return nil, false, buserr.New("unavailable", "update_check is not enabled on this MCP server instance")
			}
			res, err := opts.UpdateCheckFn(ctx, opts.CWD, env, args)
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "update_apply",
		Description: "Verify Ed25519 signature and SHA-256 digest and apply (or dry-run stage) a signed Agent Bus binary update.",
		InputSchema: objSchema(map[string]any{
			"force":   boolProp("Apply even if version matches or auto-update policy is notify."),
			"dry_run": boolProp("Verify and stage the update without swapping the active binary."),
			"profile": strProp("Optional named profile.", profilePat),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			if opts.UpdateApplyFn == nil {
				return nil, false, buserr.New("unavailable", "update_apply is not enabled on this MCP server instance")
			}
			res, err := opts.UpdateApplyFn(ctx, opts.CWD, env, args)
			return res, false, err
		},
	})

	// ---- Blocking Wakeup & Delivery Recovery ----
	reg.Register(ToolDef{
		Name:        "wait",
		Description: "Block up to timeout_seconds (capped at 120s per call; session lease is automatically renewed while waiting) until one matching unread message arrives and return metadata only (without body). Re-arm wait or subscribe to agent-bus://inbox/unread for longer waits. Returns timed_out=true cleanly on timeout.",
		InputSchema: objSchema(map[string]any{
			"timeout_seconds": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     120,
				"description": "Maximum seconds to wait for a matching message (default 30, capped at 120 per call; re-arm for longer waits).",
			},
			"room":           strProp("Filter messages by room name.", map[string]any{"minLength": 1, "maxLength": 128}),
			"thread":         strProp("Filter messages by thread identifier.", map[string]any{"minLength": 1, "maxLength": 200}),
			"markers":        map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Filter messages by one or more uppercase marker names."},
			"needs":          needsProp("Filter messages by requested response type."),
			"mentioned_only": boolProp("Only messages that mention this mailbox."),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			timeoutSec := 30
			if ts, ok := strictSafeInt(args["timeout_seconds"]); ok {
				timeoutSec = ts
			}
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) { o.ReadOnly = true })
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Protocol != nil {
				if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
					return nil, false, err
				}
			}

			var roomPtr *string
			if rm := strVal(args["room"]); rm != "" {
				roomPtr = &rm
			}
			var markersList []string
			for _, m := range strSliceFromAny(args["markers"]) {
				markersList = append(markersList, strings.ToUpper(m))
			}
			var needsList []string
			if n := strVal(args["needs"]); n != "" {
				needsList = []string{n}
			}

			pollDur := 250 * time.Millisecond
			if cfgPoll := time.Duration(bc.Config.PollMS()) * time.Millisecond; cfgPoll > 0 && cfgPoll < pollDur {
				pollDur = cfgPoll
			}
			if pollDur < 25*time.Millisecond {
				pollDur = 25 * time.Millisecond
			}

			deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
			var matched map[string]any
			var errMu sync.Mutex
			var fatalErr error
			_, err = bus.WatchInbox(ctx, bc.Router, bus.WatchOptions{
				Filter: router.ReceiveFilter{
					Thread:        strVal(args["thread"]),
					Room:          roomPtr,
					Markers:       markersList,
					Needs:         needsList,
					MentionedOnly: boolArg(args["mentioned_only"]),
					DryRun:        true,
				},
				Once:     true,
				Limit:    1,
				Deadline: deadline,
				Interval: pollDur,
				OnBatch: func(items []router.InboxItem) {
					if matched == nil && len(items) > 0 {
						meta := router.WaitMetadata(items[:1])
						if len(meta) > 0 {
							matched = meta[0]
						}
					}
				},
				OnError: func(e error) {
					if e != nil && (buserr.HasCode(e, "identity") || buserr.HasCode(e, "lease_held")) {
						errMu.Lock()
						fatalErr = e
						errMu.Unlock()
					}
				},
			})
			if err != nil {
				return nil, false, err
			}
			if matched == nil {
				errMu.Lock()
				surfacedErr := fatalErr
				errMu.Unlock()
				if surfacedErr != nil {
					return nil, false, surfacedErr
				}
				return map[string]any{"timed_out": true, "message": nil}, false, nil
			}
			return map[string]any{"timed_out": false, "message": matched}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "retry",
		Description: "Retry failed routes for a durable outbox submission by submission_id.",
		InputSchema: objSchema(map[string]any{
			"submission_id": strProp("Durable outbox submission ID to retry.", map[string]any{"minLength": 1, "maxLength": 128}),
		}, "submission_id"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Protocol != nil {
				if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
					return nil, false, err
				}
			}
			subID := strVal(args["submission_id"])
			res, err := bc.Router.RetrySubmission(ctx, subID)
			if err != nil {
				return nil, false, err
			}
			out := bus.FormatSendResult(res, subID)
			return out, len(res.Failed) > 0, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "retry_acks",
		Description: "Flush pending failed ACK replies queued for retry.",
		InputSchema: objSchema(nil),
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Protocol != nil {
				if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
					return nil, false, err
				}
			}
			sent, failed, err := bus.FlushAcks(ctx, bc.Router)
			if err != nil {
				return nil, false, err
			}
			return map[string]any{"sent": sent, "failed": failed}, len(failed) > 0, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "compact",
		Description: "Preview (default apply=false) or prune expired local Agent Bus retention history.",
		InputSchema: objSchema(map[string]any{
			"days":        map[string]any{"type": "integer", "minimum": 1, "maximum": 36500, "description": "Message retention window in days (defaults to retention.days or 30)."},
			"replay_days": map[string]any{"type": "integer", "minimum": 1, "maximum": 36500, "description": "Replay/state retention window in days (defaults to retention.replay_days or 30)."},
			"apply":       boolProp("Delete eligible files when true; preview only (dry-run) when false or omitted."),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			apply := boolArg(args["apply"])
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = !apply
				o.NeedProtocol = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()

			days := 30.0
			replayDays := 30.0
			if retCfg, _ := bc.Config.Raw["retention"].(map[string]any); retCfg != nil {
				if d, ok := strictSafeInt(retCfg["days"]); ok && d > 0 {
					days = float64(d)
				}
				if rd, ok := strictSafeInt(retCfg["replay_days"]); ok && rd > 0 {
					replayDays = float64(rd)
				}
			}
			if d, ok := strictSafeInt(args["days"]); ok && d > 0 {
				days = float64(d)
			}
			if rd, ok := strictSafeInt(args["replay_days"]); ok && rd > 0 {
				replayDays = float64(rd)
			}

			res, err := state.CompactRoot(state.CompactOptions{
				Root:   bc.Config.Root(),
				Days:   days,
				DryRun: !apply,
			})
			if err != nil {
				return nil, false, err
			}
			return map[string]any{
				"cutoff":           res.Cutoff,
				"days":             res.Days,
				"replay_days":      replayDays,
				"dry_run":          res.DryRun,
				"applied":          !res.DryRun,
				"mailboxes":        res.Mailboxes,
				"messages_deleted": res.MessagesDeleted,
				"state_deleted":    res.StateDeleted,
			}, false, nil
		},
	})

	for _, op := range []struct {
		name   string
		paused bool
		desc   string
	}{
		{"adapter_pause", true, "Pause a named transport adapter or ALL routes (kill switch preventing sends and reads on that route)."},
		{"adapter_resume", false, "Resume a paused transport adapter or ALL routes."},
	} {
		paused := op.paused
		reg.Register(ToolDef{
			Name:        op.name,
			Description: op.desc,
			InputSchema: objSchema(map[string]any{
				"adapter": strProp("Configured adapter name (or ALL) to pause or resume.", adapterPat),
				"reason":  strProp("Optional operator reason recorded with pause state.", map[string]any{"maxLength": 512}),
			}, "adapter"),
			Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
				adapterName := strVal(args["adapter"])
				bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
					o.ReadOnly = false
					o.NeedProtocol = false
				})
				if err != nil {
					return nil, false, err
				}
				defer func() { _ = bc.Close() }()
				if adapterName != "ALL" {
					if _, exists := bc.Adapters[adapterName]; !exists {
						return nil, false, buserr.New("bad_config", "unknown adapter "+adapterName)
					}
				}
				reason := strings.TrimSpace(strVal(args["reason"]))
				pausedBy := bc.Agent
				if bc.Identity != nil && bc.Identity.Address != "" {
					pausedBy = bc.Identity.Address
				}
				if err := bc.State.SetPaused(ctx, adapterName, paused, reason, pausedBy); err != nil {
					return nil, false, err
				}
				out := map[string]any{"adapter": adapterName, "paused": paused}
				if paused {
					if reason != "" {
						out["reason"] = reason
					}
					if pausedBy != "" {
						out["paused_by"] = pausedBy
					}
				}
				return out, false, nil
			},
		})
	}

	// ---- Extensions & DLQ Operations ----
	reg.Register(ToolDef{
		Name:        "extension_health",
		Description: "Run a live health check across configured NATS backbone extensions (or one named extension).",
		InputSchema: objSchema(map[string]any{
			"name": strProp("Optional extension name filter.", extPat),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.NeedProtocol = true
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			rep, err := bus.CheckExtensionHealth(ctx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, strVal(args["name"]))
			if err != nil {
				return nil, false, err
			}
			okVal, _ := rep["ok"].(bool)
			return rep, !okVal, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_run",
		Description: "Run a bounded one-shot SyncOnce pass across configured NATS backbone extensions (or one named extension).",
		InputSchema: objSchema(map[string]any{
			"name": strProp("Optional extension name filter.", extPat),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.NeedProtocol = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			host, err := bus.CreateExtensionHostWithPool(ctx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, strVal(args["name"]))
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = host.Close(ctx) }()
			if err := host.Start(ctx); err != nil {
				return nil, false, err
			}
			if err := host.SyncOnce(ctx); err != nil {
				return nil, false, err
			}
			st, err := host.Status(ctx)
			return st, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_dlq",
		Description: "Inspect, replay, or purge dead-letter queue entries for configured backbone extensions.",
		InputSchema: objSchema(map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list", "replay", "purge"},
				"description": "Dead-letter queue operation to perform.",
			},
			"name":  strProp("Extension name (required for replay and purge, optional filter for list).", extPat),
			"id":    strProp("Optional dead-letter entry ID or sequence key to replay.", map[string]any{"minLength": 1, "maxLength": 128}),
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "description": "Maximum number of dead-letter entries to list or replay."},
		}, "action"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			action := strVal(args["action"])
			nameArg := strVal(args["name"])
			idArg := strVal(args["id"])
			limit := 0
			if l, ok := strictSafeInt(args["limit"]); ok && l > 0 {
				limit = l
			}

			switch action {
			case "list":
				cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
				if err != nil {
					return nil, false, err
				}
				items, err := bus.ListExtensionDeadLetters(ctx, cfg, env, nil, nameArg, limit)
				if err != nil {
					return nil, false, err
				}
				return items, false, nil

			case "purge":
				if nameArg == "" {
					return nil, false, buserr.New("usage", "extension_dlq purge requires name")
				}
				cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
				if err != nil {
					return nil, false, err
				}
				nPurged, err := bus.PurgeExtensionDeadLetters(ctx, cfg, env, nil, nameArg)
				if err != nil {
					return nil, false, err
				}
				return map[string]any{"extension": nameArg, "purged": nPurged}, false, nil

			case "replay":
				if nameArg == "" {
					return nil, false, buserr.New("usage", "extension_dlq replay requires name")
				}
				bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
					o.ReadOnly = false
					o.NeedProtocol = true
					o.SkipIdentity = true
				})
				if err != nil {
					return nil, false, err
				}
				defer func() { _ = bc.Close() }()
				res, err := bus.ReplayExtensionDeadLetters(ctx, bc.Config, bc.Env, bc.Identity, bc.Protocol, bc.Events, bc.Pool, nameArg, idArg, limit)
				if err != nil {
					return nil, false, err
				}
				failedInt, _ := res["failed"].(int)
				failedFloat, _ := res["failed"].(float64)
				return res, failedInt > 0 || failedFloat > 0, nil

			default:
				return nil, false, buserr.New("usage", "unknown extension_dlq action: "+action)
			}
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_install",
		Description: "Download a GitHub Release extension package (<owner/repo>[@vX.Y.Z]), verify checksums and SHA-256 digests fail-closed, store it in NATS JetStream (ABEXT_REGISTRY_<ns> + ABEXT_BLOBS_<ns>) or local fallback, and hydrate locally.",
		InputSchema: objSchema(map[string]any{
			"spec":     strProp("GitHub repository spec (<owner>/<repo> or <owner>/<repo>@vX.Y.Z).", map[string]any{"minLength": 3, "maxLength": 200}),
			"enabled":  boolProp("Enable extension for automatic startup on server boot (default true)."),
			"mode":     map[string]any{"type": "string", "enum": []string{"bridge", "replicate", "tap"}, "description": "Optional mode override (defaults to manifest default_mode)."},
			"rooms":    map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 80}, "description": "Optional room filter glob overrides."},
			"markers":  map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Optional marker filter overrides."},
			"env_vars": map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Optional allowlisted env var names forwarded to the subprocess."},
		}, "spec"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			enabled := true
			if v, ok := args["enabled"].(bool); ok {
				enabled = v
			}
			var rooms, markersList, envVars []string
			if _, ok := args["rooms"]; ok {
				rooms = strSliceFromAny(args["rooms"])
			}
			if _, ok := args["markers"]; ok {
				markersList = strSliceFromAny(args["markers"])
			}
			if _, ok := args["env_vars"]; ok {
				envVars = strSliceFromAny(args["env_vars"])
			}
			res, err := pm.Install(ctx, extensions.InstallPackageOptions{
				Spec:    strVal(args["spec"]),
				Enabled: enabled,
				Mode:    strVal(args["mode"]),
				Rooms:   rooms,
				Markers: markersList,
				EnvVars: envVars,
				Env:     bc.Env,
			})
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_installed",
		Description: "List deployable extension packages persisted in NATS JetStream (ABEXT_REGISTRY_<ns> + ABEXT_BLOBS_<ns>) or local fallback.",
		InputSchema: objSchema(map[string]any{}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			recs, err := pm.Store.ListRecords(ctx)
			if err != nil {
				return nil, false, err
			}
			if recs == nil {
				recs = []*extensions.InstalledExtensionRecord{}
			}
			regB, blobB := pm.Store.Buckets()
			return map[string]any{
				"storage_backend": pm.Store.Backend(),
				"registry_bucket": regB,
				"blobs_bucket":    blobB,
				"packages":        recs,
			}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_upgrade",
		Description: "Upgrade an installed extension package (by name or <owner/repo>[@vX.Y.Z]) to a newer verified GitHub Release.",
		InputSchema: objSchema(map[string]any{
			"target":   strProp("Installed extension name (optionally name@tag) or <owner/repo>[@tag].", map[string]any{"minLength": 1, "maxLength": 200}),
			"mode":     map[string]any{"type": "string", "enum": []string{"bridge", "replicate", "tap"}, "description": "Optional mode override."},
			"rooms":    map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 80}},
			"markers":  map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}},
			"env_vars": map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}},
		}, "target"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			var rooms, markersList, envVars []string
			if _, ok := args["rooms"]; ok {
				rooms = strSliceFromAny(args["rooms"])
			}
			if _, ok := args["markers"]; ok {
				markersList = strSliceFromAny(args["markers"])
			}
			if _, ok := args["env_vars"]; ok {
				envVars = strSliceFromAny(args["env_vars"])
			}
			res, err := pm.Upgrade(ctx, strVal(args["target"]), extensions.InstallPackageOptions{
				Mode:    strVal(args["mode"]),
				Rooms:   rooms,
				Markers: markersList,
				EnvVars: envVars,
				Env:     bc.Env,
			})
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_uninstall",
		Description: "Uninstall a persisted extension package from JetStream/local storage and clean up its unpacked cache (optionally purging data dir).",
		InputSchema: objSchema(map[string]any{
			"name":       strProp("Installed extension name.", extPat),
			"purge_data": boolProp("Also delete ${EXTENSION_DATA_DIR} persistent state (default false)."),
		}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			res, err := pm.Uninstall(ctx, strVal(args["name"]), boolArg(args["purge_data"]))
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_enable",
		Description: "Enable an installed extension package so it auto-loads on server start.",
		InputSchema: objSchema(map[string]any{
			"name": strProp("Installed extension name.", extPat),
		}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			rec, err := pm.Store.SetEnabled(ctx, strVal(args["name"]), true)
			if err != nil {
				return nil, false, err
			}
			return map[string]any{"name": rec.Name, "enabled": rec.Enabled, "version": rec.Version}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_disable",
		Description: "Disable an installed extension package without uninstalling it so it will not auto-load on server start.",
		InputSchema: objSchema(map[string]any{
			"name": strProp("Installed extension name.", extPat),
		}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			rec, err := pm.Store.SetEnabled(ctx, strVal(args["name"]), false)
			if err != nil {
				return nil, false, err
			}
			return map[string]any{"name": rec.Name, "enabled": rec.Enabled, "version": rec.Version}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_supervisor_status",
		Description: "Inspect live ExtensionSupervisor nodes, detected host runtimes, held distributed leases, and observed extension FSM states from ABEXT_STATE_<ns>.",
		InputSchema: objSchema(map[string]any{}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			snap, err := bus.SupervisorStatusSnapshot(ctx, bc.Config, bc.Env, bc.Pool)
			return snap, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_restart",
		Description: "Send a Control Bus RPC (<ns>.ext.ctrl.<name>.restart) to gracefully drain, reset backoff counters, and restart a supervised extension.",
		InputSchema: objSchema(map[string]any{
			"name": strProp("Installed extension name.", extPat),
		}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			js, cc, rel, err := bus.OpenNatsJS(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer rel()
			resp, err := extensions.ControlExtension(ctx, js, cc.Namespace, strVal(args["name"]), "restart", nil)
			if err != nil {
				return nil, false, err
			}
			okVal, _ := resp["ok"].(bool)
			return resp, !okVal, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_unquarantine",
		Description: "Send a Control Bus RPC (<ns>.ext.ctrl.<name>.unquarantine) to clear crash-loop quarantine/backoff and immediately reconcile a supervised extension.",
		InputSchema: objSchema(map[string]any{
			"name": strProp("Installed extension name.", extPat),
		}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			js, cc, rel, err := bus.OpenNatsJS(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer rel()
			resp, err := extensions.ControlExtension(ctx, js, cc.Namespace, strVal(args["name"]), "unquarantine", nil)
			if err != nil {
				return nil, false, err
			}
			okVal, _ := resp["ok"].(bool)
			return resp, !okVal, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_logs",
		Description: "Fetch secret-scrubbed stderr ring-buffer log lines from a supervised extension over the NATS Control Bus (or ABEXT_STATE_<ns> snapshot when stopped/quarantined).",
		InputSchema: objSchema(map[string]any{
			"name":  strProp("Installed extension name.", extPat),
			"lines": map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum number of trailing log lines to return (default 100)."},
		}, "name"),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			lines := 100
			if l, ok := strictSafeInt(args["lines"]); ok && l > 0 {
				lines = l
			}
			resp, err := bus.FetchExtensionLogs(ctx, bc.Config, bc.Env, bc.Pool, strVal(args["name"]), lines)
			return resp, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "extension_update_config",
		Description: "Hot-update runtime overrides (mode, rooms, markers, allowlisted env_vars) for an installed extension in ABEXT_REGISTRY_<ns>, triggering zero-restart KV Watch reconciliation.",
		InputSchema: objSchema(map[string]any{
			"name":     strProp("Installed extension name.", extPat),
			"mode":     map[string]any{"type": "string", "enum": []string{"bridge", "replicate", "tap"}, "description": "Optional mode override."},
			"rooms":    map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 80}, "description": "Room filter glob overrides (pass [] to clear)."},
			"markers":  map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Marker filter overrides (pass [] to clear)."},
			"env_vars": map[string]any{"type": "array", "maxItems": 64, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Allowlisted env var names forwarded to the subprocess (pass [] to clear)."},
		}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = false
				o.SkipIdentity = true
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			pm, pmClose, err := bus.OpenPackageManager(ctx, bc.Config, bc.Env, bc.Pool)
			if err != nil {
				return nil, false, err
			}
			defer pmClose()
			upd := extensions.UpdateConfigOptions{
				Mode: strVal(args["mode"]),
			}
			if _, ok := args["rooms"]; ok {
				upd.SetRooms = true
				upd.Rooms = strSliceFromAny(args["rooms"])
			}
			if _, ok := args["markers"]; ok {
				upd.SetMarkers = true
				upd.Markers = strSliceFromAny(args["markers"])
			}
			if _, ok := args["env_vars"]; ok {
				upd.SetEnvVars = true
				upd.EnvVars = strSliceFromAny(args["env_vars"])
			}
			rec, err := pm.UpdateConfig(ctx, strVal(args["name"]), upd)
			return rec, false, err
		},
	})

	// ---- Out-of-Band v2 Enrollment (Safe Non-Approving Subset ONLY) ----
	reg.Register(ToolDef{
		Name:        "enroll_key",
		Description: "Inspect or ensure this device's enrollment public keypair and fingerprint. Returns only public keys and fingerprints (never private keys).",
		InputSchema: objSchema(map[string]any{
			"agent": strProp("Optional agent id override.", agentPat),
		}),
		Annotations: map[string]any{"readOnlyHint": false},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			enr, store, bc, err := openMCPEnroller(ctx, opts, env, strVal(args["agent"]), false, true)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			info, err := enr.ApproverPublicKey()
			if err != nil {
				return nil, false, err
			}
			out := map[string]any{
				"agent":       info["approver"],
				"approver":    info["approver"],
				"public_key":  info["public_key"],
				"fingerprint": info["fingerprint"],
				"store":       store.Describe(),
			}
			if self, _ := info["approver"].(string); self != "" {
				if privPEM, ok, gErr := store.Get("enroll-key/" + self); gErr == nil && ok && privPEM != "" {
					if pubBytes, pErr := crypto.PublicFromPrivatePEM(privPEM); pErr == nil && len(pubBytes) == 32 {
						hash := crypto.FingerprintHash(pubBytes)
						words, _ := crypto.FingerprintWords(hash)
						out["x25519_public_key"] = hex.EncodeToString(pubBytes)
						out["x25519_fingerprint"] = words
					}
				}
			}
			return secrets.RedactDeep(out), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "enroll_request",
		Description: "Generate a cleartext agent-bus-enroll-request/2 line carrying a fresh X25519 public key and 8-word fingerprint (private key stays in local credential store).",
		InputSchema: objSchema(map[string]any{
			"agent":        strProp("Agent id requesting enrollment (defaults to active agent).", agentPat),
			"to":           strProp("Approver agent id (defaults to enroll.to or registry.approvers[0]).", agentPat),
			"role":         strProp("Optional requested advisory role name.", agentPat),
			"ttl":          strProp("Optional request TTL hint (e.g. 30m, 1h, 3600).", map[string]any{"pattern": `^\d+[smhd]?$`}),
			"adapters":     map[string]any{"type": "array", "maxItems": 16, "items": map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{0,31}$"}, "description": "Optional adapter names requested."},
			"approver_key": strProp("Optional 64-hex Ed25519 public key of the expected approver.", map[string]any{"pattern": "^[a-f0-9]{64}$"}),
			"post":         boolProp("Also post ENROLL-REQUEST over the bus (default false: out-of-band line only)."),
			"replace":      boolProp("Replace an existing unaccepted pending request for this agent."),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			ttlVal, err := bus.ParseTTLDuration(strVal(args["ttl"]))
			if err != nil {
				return nil, false, err
			}
			postFlag := boolArg(args["post"])
			agentOverride := strVal(args["agent"])
			enr, _, bc, err := openMCPEnroller(ctx, opts, env, agentOverride, false, !postFlag)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()

			to := strVal(args["to"])
			if to == "" {
				if enCfg, _ := bc.Config.Raw["enroll"].(map[string]any); enCfg != nil {
					to, _ = enCfg["to"].(string)
				}
			}
			if to == "" {
				if regCfg, _ := bc.Config.Raw["registry"].(map[string]any); regCfg != nil {
					if apps := strSliceFromAny(regCfg["approvers"]); len(apps) > 0 {
						to = apps[0]
					}
				}
			}
			toDefaulted := false
			if to == "" && !postFlag {
				to = "approver"
				if bc.Router.Self == to {
					to = "admin"
				}
				toDefaulted = true
			}

			r, err := enr.Request(ctx, enroll.RequestOptions{
				To:          to,
				Adapters:    strSliceFromAny(args["adapters"]),
				Post:        &postFlag,
				Replace:     boolArg(args["replace"]),
				ApproverKey: strVal(args["approver_key"]),
			})
			if err != nil {
				return nil, false, err
			}
			out := map[string]any{}
			for k, v := range r {
				out[k] = v
			}
			if blob, _ := r["blob"].(string); blob != "" {
				out["request"] = blob
			}
			if role := strVal(args["role"]); role != "" {
				out["role"] = role
			}
			if ttlVal != nil {
				out["ttl_seconds"] = *ttlVal
			}
			if toDefaulted {
				out["to_defaulted"] = true
			}
			return secrets.RedactDeep(out), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "enroll_pending",
		Description: "List pending local enrollment requests and any incoming ENROLL-REQUEST messages addressed to this identity.",
		InputSchema: objSchema(map[string]any{
			"agent": strProp("Optional agent id filter.", agentPat),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			agentFilter := strVal(args["agent"])
			enr, _, bc, err := openMCPEnroller(ctx, opts, env, "", true, false)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()

			localPending := readLocalPendingRequests(filepath.Join(bc.Config.Root(), "state", "enroll", "pending"), agentFilter)
			incoming := []enroll.OpenRequest{}
			if bc.Router != nil && bc.Router.Self != "" {
				if reqs, rErr := enr.Requests(ctx); rErr == nil {
					for _, req := range reqs {
						if agentFilter != "" && req.Agent != agentFilter {
							continue
						}
						incoming = append(incoming, req)
					}
				}
			}
			return secrets.RedactDeep(map[string]any{
				"local":    localPending,
				"incoming": incoming,
			}), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "enroll_accept",
		Description: "Verify the Ed25519 approver signature and unseal a pasted agent-bus-enroll-grant/2 line, installing credentials into the local credential store.",
		InputSchema: objSchema(map[string]any{
			"grant":                         strProp("Pasted agent-bus-enroll-grant/2 line.", map[string]any{"minLength": 1, "maxLength": 65536}),
			"expected_approver_fingerprint": strProp("Optional expected approver fingerprint (8-word phrase, 64-hex hash, or 64-hex Ed25519 public key).", map[string]any{"minLength": 1, "maxLength": 256}),
			"approver_key":                  strProp("Optional explicit 64-hex Ed25519 approver signing public key.", map[string]any{"pattern": "^[a-f0-9]{64}$"}),
			"agent":                         strProp("Optional agent id override matching the pending enrollment request.", agentPat),
		}, "grant"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			grantLine := strVal(args["grant"])
			expFP := strings.TrimSpace(strVal(args["expected_approver_fingerprint"]))
			approverKey := strVal(args["approver_key"])

			if expFP != "" {
				gb, err := enroll.DecodeGrant(grantLine)
				if err != nil {
					return nil, false, err
				}
				var hdr map[string]any
				if err := json.Unmarshal([]byte(gb.H), &hdr); err != nil || hdr == nil {
					return nil, false, buserr.New("grant_malformed", "the grant header is not valid JSON")
				}
				hKey, _ := hdr["approver_key"].(string)
				pubBytes, err := hex.DecodeString(hKey)
				if err != nil || len(pubBytes) != 32 {
					return nil, false, buserr.New("grant_malformed", "grant approver_key is malformed")
				}
				pubHash := crypto.FingerprintHash(pubBytes)
				pubWords, err := crypto.FingerprintWords(pubHash)
				if err != nil {
					return nil, false, err
				}
				lowExp := strings.ToLower(expFP)
				matched := crypto.NormalizeWords(expFP) == pubWords || lowExp == pubHash || lowExp == strings.ToLower(hKey)
				if !matched {
					return nil, false, buserr.New("grant_untrusted_signer", "grant approver key does not match expected_approver_fingerprint")
				}
				if approverKey != "" && !strings.EqualFold(approverKey, hKey) {
					return nil, false, buserr.New("grant_untrusted_signer", "grant approver key does not match approver_key")
				}
				if approverKey == "" {
					approverKey = hKey
				}
			}

			enr, _, bc, err := openMCPEnroller(ctx, opts, env, strVal(args["agent"]), false, true)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()

			res, err := enr.Accept(ctx, enroll.AcceptOptions{
				Blob:        &grantLine,
				ApproverKey: approverKey,
			})
			if err != nil {
				return nil, false, err
			}
			out := map[string]any{"ok": true}
			for k, v := range res {
				out[k] = v
			}
			return secrets.RedactDeep(out), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "enroll_auto_status",
		Description: "Inspect standing enrollment auto-approval rules, pause state, daily usage, and recent audit/refusal history.",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			enr, _, bc, err := openMCPEnroller(ctx, opts, env, "", true, true)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			st, err := enr.AutoStatus(ctx)
			return st, false, err
		},
	})

	// ---- Shared NATS Broker Provisioning & Grants ----
	reg.Register(ToolDef{
		Name:        "nats_provision",
		Description: "Idempotently provision namespace JetStream streams (ABUS_<ns>, ABNONCE_<ns>), identity/protocol/reaction KV buckets (AGENT_BUS_IDENTITIES, AGENT_BUS_PROTOCOL, ABREACT_<ns>), and all 6 extension supervisor buckets (ABEXT_REGISTRY/BLOBS/STATE/LEASES/CHECKPOINT/DLQ_<ns>) on the configured NATS broker.",
		InputSchema: objSchema(map[string]any{
			"namespace":       strProp("Optional JetStream namespace override (defaults to configured NATS adapter namespace or bus).", nsPat),
			"identity_bucket": strProp("Optional identity directory KV bucket override (default AGENT_BUS_IDENTITIES).", bucketPat),
			"protocol_bucket": strProp("Optional protocol registry KV bucket override (default AGENT_BUS_PROTOCOL).", bucketPat),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			cc, err := resolveNatsClientConfig(cfg)
			if err != nil {
				return nil, false, err
			}
			if nsArg := strVal(args["namespace"]); nsArg != "" {
				cc.Namespace = nsArg
			}
			ns, err := natsutil.ValidateNamespace(cc.Namespace)
			if err != nil {
				return nil, false, err
			}
			js, err := natsutil.OpenJetStream(ctx, cc, env)
			if err != nil {
				return nil, false, err
			}
			defer js.Close()
			evStream, nonceStream, err := js.ProvisionNamespaceStreams(ctx, ns)
			if err != nil {
				return nil, false, err
			}
			idBucket := strVal(args["identity_bucket"])
			if idBucket == "" {
				idBucket = resolveIdentityBucket(cfg)
			}
			protoBucket := strVal(args["protocol_bucket"])
			if protoBucket == "" {
				protoBucket = resolveProtocolBucket(cfg)
			}
			if _, err := js.KV(idBucket, true); err != nil {
				return nil, false, err
			}
			if _, err := js.KV(protoBucket, true); err != nil {
				return nil, false, err
			}
			extBuckets, err := js.ProvisionExtensionBuckets(ns)
			if err != nil {
				return nil, false, err
			}
			reactBucket, err := js.ProvisionReactionBucket(ns)
			if err != nil {
				return nil, false, err
			}
			return map[string]any{
				"namespace":                   ns,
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
			}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "nats_provision_mailbox",
		Description: "Pre-provision a scoped per-agent JetStream mailbox KV bucket and shared records KV bucket on the configured NATS broker.",
		InputSchema: objSchema(map[string]any{
			"agent":  strProp("Agent id or mailbox endpoint (defaults to configured agent).", agentPat),
			"bucket": strProp("Optional base mailbox bucket prefix (default AGENT_BUS_MAILBOX).", bucketPat),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			cc, err := resolveNatsClientConfig(cfg)
			if err != nil {
				return nil, false, err
			}
			agent := strVal(args["agent"])
			if agent == "" {
				agent = cfg.Agent()
			}
			if agent == "" {
				if bc, bErr := openBus(ctx, env, func(o *bus.OpenOptions) { o.NeedProtocol = false; o.Offline = true }); bErr == nil {
					agent = bc.Endpoint
					_ = bc.Close()
				}
			}
			if agent == "" {
				return nil, false, buserr.New("usage", "nats_provision_mailbox requires agent when no default agent is configured")
			}
			baseBucket := strVal(args["bucket"])
			if baseBucket == "" {
				if mbCfg, _ := cfg.Raw["mailbox"].(map[string]any); mbCfg != nil {
					if b, ok := mbCfg["bucket"].(string); ok && b != "" {
						baseBucket = b
					}
				}
			}
			if baseBucket == "" {
				baseBucket = natsutil.DefaultMailboxBucket
			}
			js, err := natsutil.OpenJetStream(ctx, cc, env)
			if err != nil {
				return nil, false, err
			}
			defer js.Close()
			buckets := natsutil.MailboxBuckets(baseBucket, agent)
			if _, err := js.KV(buckets.Mailbox, true); err != nil {
				return nil, false, err
			}
			if _, err := js.KV(buckets.Records, true); err != nil {
				return nil, false, err
			}
			return map[string]any{
				"agent":   agent,
				"mailbox": buckets.Mailbox,
				"records": buckets.Records,
			}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "nats_grants",
		Description: "Generate least-privilege NATS publish/subscribe subject allowlists for an agent, authority, extension, mailbox, directory, reactions, or supervisor role.",
		InputSchema: objSchema(map[string]any{
			"role": map[string]any{
				"type":        "string",
				"enum":        []string{"agent", "authority", "extension", "mailbox", "directory", "reactions", "supervisor"},
				"description": "Broker client role for which to compute subject grants.",
			},
			"namespace":    strProp("JetStream namespace slug (defaults to configured NATS namespace or bus).", nsPat),
			"agent":        strProp("Agent id (or * for wildcard messaging/extension bridge grants).", map[string]any{"minLength": 1, "maxLength": 128}),
			"inbox_prefix": strProp("Optional custom NATS _INBOX prefix (e.g. _INBOX.alpha).", map[string]any{"minLength": 1, "maxLength": 128}),
			"bucket":       strProp("Optional KV bucket name override (for mailbox or directory roles).", bucketPat),
			"bridge":       boolProp("For role=extension: include bidirectional bridge RPC/directory/protocol grants (default false: tap-only)."),
			"write":        boolProp("For role=directory, reactions, or supervisor: allow KV/Object Store writes (default true; set false for read-only)."),
		}, "role"),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, _ := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			var writePtr *bool
			if _, ok := args["write"]; ok {
				w := boolArg(args["write"])
				writePtr = &w
			}
			res, err := bus.ComputeNatsGrants(ctx, cfg, bus.NatsGrantsOptions{
				Role:        strVal(args["role"]),
				Namespace:   strVal(args["namespace"]),
				Agent:       strVal(args["agent"]),
				InboxPrefix: strVal(args["inbox_prefix"]),
				Bucket:      strVal(args["bucket"]),
				Bridge:      boolArg(args["bridge"]),
				Write:       writePtr,
				ResolveAgentFn: func(rCtx context.Context) string {
					if bc, bErr := openBus(rCtx, env, func(o *bus.OpenOptions) {
						o.ReadOnly = true
						o.NeedProtocol = false
						o.SkipIdentity = false
					}); bErr == nil && bc != nil {
						ep := bc.Endpoint
						_ = bc.Close()
						return ep
					}
					return ""
				},
			})
			return res, false, err
		},
	})
}

func readOnboardingDescriptor(root string) map[string]any {
	if root == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(root, "onboarding.json"))
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil
	}
	if mode, _ := m["mode"].(string); mode == "" {
		return nil
	}
	redacted, _ := secrets.RedactDeep(m).(map[string]any)
	return redacted
}

func activeNATSAdapter(cfg *config.Config) (string, map[string]any) {
	if cfg == nil {
		return "", nil
	}
	adMap, _ := cfg.Raw["adapters"].(map[string]any)
	if adMap == nil {
		return "", nil
	}
	for _, r := range cfg.Routes() {
		m, _ := adMap[r].(map[string]any)
		if m == nil {
			continue
		}
		tp, _ := m["type"].(string)
		if tp == "" {
			tp = r
		}
		if tp == "nats" {
			return r, m
		}
	}
	return "", nil
}

func anyNATSAdapter(cfg *config.Config) (string, map[string]any) {
	if name, m := activeNATSAdapter(cfg); m != nil {
		return name, m
	}
	if cfg == nil {
		return "", nil
	}
	adMap, _ := cfg.Raw["adapters"].(map[string]any)
	var names []string
	for name := range adMap {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		m, _ := adMap[name].(map[string]any)
		if m == nil {
			continue
		}
		tp, _ := m["type"].(string)
		if tp == "" {
			tp = name
		}
		if tp == "nats" {
			return name, m
		}
	}
	return "", nil
}

func resolveNatsClientConfig(cfg *config.Config) (natsutil.ClientConfig, error) {
	if _, m := anyNATSAdapter(cfg); m != nil {
		return natsutil.ClientConfigFromMap(m), nil
	}
	if cfg != nil {
		if mb, _ := cfg.Raw["mailbox"].(map[string]any); mb != nil && mb["type"] == "nats" {
			return natsutil.ClientConfigFromMap(mb), nil
		}
	}
	return natsutil.ClientConfig{}, buserr.New("bad_config", "no NATS adapter configured")
}

func resolveIdentityBucket(cfg *config.Config) string {
	if cfg != nil {
		if dirCfg, _ := cfg.Raw["directory"].(map[string]any); dirCfg != nil {
			if b, ok := dirCfg["bucket"].(string); ok && b != "" {
				return b
			}
		}
		if idCfg, _ := cfg.Raw["identity"].(map[string]any); idCfg != nil {
			if dirCfg, _ := idCfg["directory"].(map[string]any); dirCfg != nil {
				if b, ok := dirCfg["bucket"].(string); ok && b != "" {
					return b
				}
			}
		}
	}
	return natsutil.DefaultIdentityBucket
}

func resolveProtocolBucket(cfg *config.Config) string {
	if cfg != nil {
		if pCfg, _ := cfg.Raw["protocol"].(map[string]any); pCfg != nil {
			if rCfg, _ := pCfg["registry"].(map[string]any); rCfg != nil {
				if b, ok := rCfg["bucket"].(string); ok && b != "" {
					return b
				}
			}
		}
	}
	return natsutil.DefaultProtocolBucket
}

func isLoopbackNATSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return true
	}
	h := strings.ToLower(u.Hostname())
	return h == "" || h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func scrubNATSURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.User != nil {
		u.User = nil
		trimmed = u.String()
	}
	return secrets.ScrubText(trimmed)
}

func configuredExternalNATSURL(cfg *config.Config, desc map[string]any) string {
	_, m := activeNATSAdapter(cfg)
	if m == nil {
		return ""
	}
	cc := natsutil.ClientConfigFromMap(m)
	if len(cc.Servers) == 0 {
		return ""
	}
	rawURL := strings.TrimSpace(cc.Servers[0])
	if rawURL == "" {
		return ""
	}
	onboard := readOnboardingDescriptor(cfg.Root())
	onboardMode, _ := onboard["mode"].(string)
	installed, _ := desc["installed"].(bool)
	if !isLoopbackNATSURL(rawURL) || onboardMode == "external" || (!installed && onboardMode != "service") {
		return scrubNATSURL(rawURL)
	}
	return ""
}

func rejectURLCredentials(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if u, err := url.Parse(p); err == nil && u.User != nil {
			return buserr.New("secret_detected", "external_nats must not contain literal credentials; use token_env, user_env/password_env, or creds_file")
		}
		if hits := secrets.Scan(p); len(hits) > 0 {
			return buserr.New("secret_detected", "external_nats contains secret-shaped material ("+hits[0]+"); use env variable references or creds_file")
		}
	}
	return nil
}

var sensitiveConfigKeys = []string{
	"pass" + "word",
	"pass" + "wd",
	"tok" + "en",
	"sec" + "ret",
	"api_" + "key",
	"access_" + "key",
	"client_" + "secret",
}

func sanitizeConfigMap(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			low := strings.ToLower(k)
			if slices.Contains(sensitiveConfigKeys, low) {
				if s, ok := val.(string); ok && s != "" {
					out[k] = "[redacted]"
					continue
				}
			}
			out[k] = sanitizeConfigMap(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, item := range tv {
			out[i] = sanitizeConfigMap(item)
		}
		return out
	default:
		return v
	}
}

func openMCPEnroller(ctx context.Context, opts ServerOptions, env map[string]string, agentOverride string, readOnly, offline bool) (*enroll.Enroller, enroll.CredentialStore, *bus.Context, error) {
	skipIdent := agentOverride != ""
	if !skipIdent {
		if cfg, cErr := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env}); cErr == nil && cfg.Agent() != "" {
			skipIdent = true
		}
	}
	bc, err := bus.Open(ctx, bus.OpenOptions{
		CWD:          opts.CWD,
		Env:          env,
		Agent:        agentOverride,
		SkipIdentity: skipIdent,
		ReadOnly:     readOnly,
		Offline:      offline,
		NeedProtocol: false,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	credStore, err := enroll.OpenStore(enroll.OpenStoreOptions{
		Env:  bc.Env,
		Home: bc.Env["HOME"],
	})
	if err != nil {
		_ = bc.Close()
		return nil, nil, nil, err
	}
	userCfg := config.DefaultConfigPath(bc.Env, bc.Env["HOME"])
	if bc.Config.Profile != "" {
		if pp, pErr := config.ProfileConfigPath(userCfg, bc.Config.Profile); pErr == nil {
			userCfg = pp
		}
	}
	regPath := filepath.Join(filepath.Dir(userCfg), "registry.json")
	if rf, _ := bc.Config.Raw["registry_file"].(string); rf != "" {
		regPath = rf
	}
	var projFiles []string
	for _, s := range bc.Config.Sources {
		if s != userCfg && s != regPath {
			projFiles = append(projFiles, s)
		}
	}
	approverKeys := map[string][]string{}
	if reg, _ := bc.Config.Raw["registry"].(map[string]any); reg != nil {
		if agents, _ := reg["agents"].(map[string]any); agents != nil {
			for ag, rawEnt := range agents {
				if ent, _ := rawEnt.(map[string]any); ent != nil {
					for _, k := range strSliceFromAny(ent["approver_keys"]) {
						if k != "" {
							approverKeys[ag] = append(approverKeys[ag], k)
						}
					}
				}
			}
		}
	}
	if enCfg, _ := bc.Config.Raw["enroll"].(map[string]any); enCfg != nil {
		if akMap, _ := enCfg["approver_keys"].(map[string]any); akMap != nil {
			for ag, rawK := range akMap {
				switch v := rawK.(type) {
				case string:
					if v != "" {
						approverKeys[ag] = append(approverKeys[ag], v)
					}
				default:
					for _, ks := range strSliceFromAny(v) {
						if ks != "" {
							approverKeys[ag] = append(approverKeys[ag], ks)
						}
					}
				}
			}
		}
	}
	enr, err := enroll.New(enroll.Options{
		Router:         bc.Router,
		Store:          credStore,
		StateDir:       filepath.Join(bc.Config.Root(), "state"),
		RegistryPath:   regPath,
		UserConfigPath: userCfg,
		Env:            bc.Env,
		ProjectFiles:   projFiles,
		ApproverKeys:   approverKeys,
		AdapterFactory: func(name, adType, agent string) (adapters.Adapter, error) {
			return bus.AdapterFactory(bc.Config, bc.Env, name, adType, agent)
		},
	})
	if err != nil {
		_ = bc.Close()
		return nil, nil, nil, err
	}
	return enr, credStore, bc, nil
}

func readLocalPendingRequests(dir, agentFilter string) []map[string]any {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rErr != nil {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil || doc == nil {
			continue
		}
		ag, _ := doc["agent"].(string)
		if agentFilter != "" && ag != agentFilter {
			continue
		}
		out = append(out, doc)
	}
	sort.Slice(out, func(i, j int) bool {
		ci, _ := out[i]["created_at"].(string)
		cj, _ := out[j]["created_at"].(string)
		return ci > cj
	})
	return out
}

func nullIfBlank(s string) any {
	if s == "" {
		return nil
	}
	return s
}
