package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

// ToolHandler executes a tool synchronously in-process.
type ToolHandler func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error)

// ToolDef describes an MCP tool registered with ToolRegistry.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
	Handler     ToolHandler    `json:"-"`
}

// ToolRegistry maintains registered MCP tools in insertion order.
type ToolRegistry struct {
	order []string
	tools map[string]ToolDef
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{tools: make(map[string]ToolDef)}
}

func (r *ToolRegistry) Register(def ToolDef) {
	if _, exists := r.tools[def.Name]; !exists {
		r.order = append(r.order, def.Name)
	}
	r.tools[def.Name] = def
}

func (r *ToolRegistry) Get(name string) (ToolDef, bool) {
	t, ok := r.tools[name]
	return t, ok
}

func (r *ToolRegistry) List() []ToolDef {
	out := make([]ToolDef, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.tools[n])
	}
	return out
}

func strProp(desc string, extra ...map[string]any) map[string]any {
	m := map[string]any{"type": "string"}
	if desc != "" {
		m["description"] = desc
	}
	for _, ex := range extra {
		for k, v := range ex {
			m[k] = v
		}
	}
	return m
}

func boolProp(desc string) map[string]any {
	m := map[string]any{"type": "boolean"}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func intProp(desc string) map[string]any {
	m := map[string]any{"type": "integer", "minimum": 1}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func needsProp(desc string) map[string]any {
	m := map[string]any{"type": "string", "enum": []string{"none", "ack", "answer"}}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func objSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	req := required
	if req == nil {
		req = []string{}
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           props,
		"required":             req,
	}
}

func metaProp() map[string]any {
	return map[string]any{
		"type":                 "object",
		"maxProperties":        8,
		"additionalProperties": map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
	}
}

// RegisterDefaultTools registers all canonical Agent Bus MCP tools (messaging, rooms, identity,
// protocol governance, records, setup/config, service lifecycle, updates, recovery, extensions,
// safe enrollment, and NATS provisioning/grants).
func RegisterDefaultTools(reg *ToolRegistry, opts ServerOptions) {
	openBus := func(ctx context.Context, env map[string]string, extra ...func(*bus.OpenOptions)) (*bus.Context, error) {
		o := roomSessionOptions(ctx, opts.CWD, env)
		o.NeedProtocol = true
		for _, fn := range extra {
			fn(&o)
		}
		if o.SessionTransport != nil && o.SkipIdentity {
			// A scoped directory read verifies the existing operator without
			// registering, renewing, or changing the session.
			o.SkipIdentity, o.ExistingSession, o.ReadOnly = false, true, true
		}
		return bus.Open(ctx, o)
	}

	// ---- Identity Tools ----
	reg.Register(ToolDef{
		Name:        "identity_ensure",
		Description: "Register or resume this host session and return its stable mailbox address. Optional metadata is strictly advisory display data and grants zero permissions.",
		InputSchema: objSchema(map[string]any{
			"metadata":     metaProp(),
			"clear_meta":   boolProp("Clear all advisory metadata attached to this session."),
			"actor_kind":   map[string]any{"type": "string", "enum": []string{"agent", "operator"}, "description": "Actor kind for this session (default: agent; operator requires a configured operator identity)."},
			"presence":     map[string]any{"type": "string", "enum": []string{"active", "viewing"}, "description": "Optional session presence state."},
			"viewing_room": strProp("Optional room currently observed in read-only viewing mode.", map[string]any{"minLength": 0, "maxLength": 80}),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			meta, hasMeta, err := extractMeta(args["metadata"])
			if err != nil {
				return nil, false, err
			}
			clearMeta, _ := args["clear_meta"].(bool)
			if hasMeta && len(meta) == 0 {
				clearMeta = true
			}
			actorKind, _ := args["actor_kind"].(string)
			presence, hasPresence := args["presence"].(string)
			viewingRoom, hasViewingRoom := args["viewing_room"].(string)
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.Metadata = meta
				o.HasMetadata = hasMeta
				o.ClearMeta = clearMeta
				o.ActorKind = actorKind
				o.Presence = presence
				o.HasPresence = hasPresence
				o.ViewingRoom = viewingRoom
				o.HasViewingRoom = hasViewingRoom
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil {
				return nil, false, buserr.New("no_agent", "no agent configured")
			}
			out := identity.PublicIdentity(bc.Identity)
			if bc.Protocol != nil && bc.Identity.Writable {
				head, rErr := bc.Protocol.Reload(ctx)
				if rErr != nil {
					return nil, false, rErr
				}
				out["protocol_revision"] = head.Revision
				out["protocol_instructions"] = head.Bundle.Instructions
			}
			return out, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "identity_set_operator",
		Description: "Configure or clear the trusted human operator identity (handle, display name, optional opt-in email) stored in user-local config, with optional git config inference.",
		InputSchema: objSchema(map[string]any{
			"name":        strProp("Human display name (1..120 printable chars).", map[string]any{"minLength": 1, "maxLength": 120}),
			"handle":      strProp("Lowercase slug handle (^[a-z0-9][a-z0-9._-]{0,63}$).", map[string]any{"minLength": 1, "maxLength": 64}),
			"email":       strProp("Optional opt-in email address to share with peers.", map[string]any{"minLength": 1, "maxLength": 254}),
			"from_git":    boolProp("Infer default name and handle from local git user.name/user.email."),
			"share_email": boolProp("Explicitly opt in to sharing inferred git user.email with peers (default false)."),
			"clear":       boolProp("Remove configured operator identity from user config."),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			env = resolvedConfigEnv(opts.CWD, env)
			if clearFlag, _ := args["clear"].(bool); clearFlag {
				cfgPath, err := config.SaveUserOperator(env, env["AGENT_BUS_PROFILE"], nil)
				if err != nil {
					return nil, false, err
				}
				return map[string]any{"configured": false, "cleared": true, "config_path": cfgPath}, false, nil
			}
			name := strings.TrimSpace(strVal(args["name"]))
			handle := strings.TrimSpace(strVal(args["handle"]))
			email := strings.TrimSpace(strVal(args["email"]))
			fromGit, _ := args["from_git"].(bool)
			shareEmail, _ := args["share_email"].(bool)
			var gitDefs identity.GitOperatorDefaults
			if fromGit || (shareEmail && email == "") {
				gitDefs = identity.InferOperatorFromGit(opts.CWD, env)
				// Keep the address and its local part out of both the response
				// and the saved operator unless the caller opts into using it.
				if !shareEmail || email != "" {
					gitDefs.Email = ""
					gitDefs.Handle = identity.DeriveOperatorHandle(gitDefs.Name, "")
				}
			}
			source := "explicit"
			if fromGit {
				if name == "" {
					name = gitDefs.Name
				}
				if handle == "" {
					handle = identity.DeriveOperatorHandle(name, gitDefs.Email)
				}
				if shareEmail && email == "" {
					email = gitDefs.Email
				}
				source = "git"
			} else {
				if handle == "" && name != "" {
					handle = identity.DeriveOperatorHandle(name, email)
				}
				if shareEmail && email == "" && gitDefs.HasGitEmail {
					email = gitDefs.Email
				}
			}
			op, err := identity.ValidateOperator(&identity.OperatorInfo{
				Handle: handle,
				Name:   name,
				Email:  email,
				Source: source,
			})
			if err != nil {
				return nil, false, err
			}
			cfgPath, err := config.SaveUserOperator(env, env["AGENT_BUS_PROFILE"], identity.OperatorToMap(op))
			if err != nil {
				return nil, false, err
			}
			return map[string]any{
				"configured":   true,
				"config_path":  cfgPath,
				"operator":     identity.OperatorToMap(op),
				"git_defaults": gitDefs,
			}, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "identity_set_presence",
		Description: "Update signed session presence (active or viewing) and optional read-only viewing_room.",
		InputSchema: objSchema(map[string]any{
			"actor_kind":   map[string]any{"type": "string", "enum": []string{"agent", "operator"}},
			"presence":     map[string]any{"type": "string", "enum": []string{"active", "viewing"}},
			"viewing_room": strProp("Room name being viewed (empty string clears viewing room).", map[string]any{"minLength": 0, "maxLength": 80}),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			actorKind := strVal(args["actor_kind"])
			pres := strVal(args["presence"])
			vr := strVal(args["viewing_room"])
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ActorKind = actorKind
				o.NeedProtocol = false
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil {
				return nil, false, buserr.New("no_agent", "no agent configured")
			}
			if err := bc.Identity.SetPresence(ctx, pres, vr); err != nil {
				return nil, false, err
			}
			return identity.PublicIdentity(bc.Identity), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "identity_list",
		Description: "List visible peer session mailboxes, optionally filtered by actor kind (agent/operator), operator handle, viewing room, repository slug, host, active lease, or advisory metadata.",
		InputSchema: objSchema(map[string]any{
			"repo":         strProp("", map[string]any{"minLength": 1, "maxLength": 256}),
			"host":         strProp("", map[string]any{"minLength": 1, "maxLength": 256}),
			"actor_kind":   map[string]any{"type": "string", "enum": []string{"agent", "operator"}},
			"operator":     strProp("Filter by human operator handle.", map[string]any{"minLength": 1, "maxLength": 64}),
			"viewing_room": strProp("Filter by observed room name.", map[string]any{"minLength": 1, "maxLength": 80}),
			"active":       boolProp(""),
			"metadata":     metaProp(),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			meta, _, err := extractMeta(args["metadata"])
			if err != nil {
				return nil, false, err
			}
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) { o.SkipIdentity = true })
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			repo, _ := args["repo"].(string)
			host, _ := args["host"].(string)
			actorKind, _ := args["actor_kind"].(string)
			opFilter, _ := args["operator"].(string)
			viewingRoom, _ := args["viewing_room"].(string)
			active, _ := args["active"].(bool)
			list, err := identity.ListSessions(ctx, bc.Directory, identity.ListOptions{
				Root:        bc.Config.Root(),
				Repo:        repo,
				Host:        host,
				ActorKind:   actorKind,
				Operator:    opFilter,
				ViewingRoom: viewingRoom,
				Active:      active,
				Metadata:    meta,
				Now:         func() int64 { return bc.Now().UnixMilli() },
			})
			if err != nil {
				return nil, false, err
			}
			return list, false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "identity_lookup",
		Description: "Resolve one authorized address or alias. Ambiguous aliases require a full address.",
		InputSchema: objSchema(map[string]any{"name": strProp("", map[string]any{"minLength": 1, "maxLength": 256})}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil {
				return nil, false, buserr.New("no_agent", "no agent configured")
			}
			if bc.Directory != nil && bc.Directory.Type() != "nats" && len(bc.Adapters) == 0 {
				return nil, false, buserr.New("directory_offline", "Lookup needs the authoritative directory.")
			}
			res, err := bc.Identity.Lookup(strVal(args["name"]))
			if err != nil {
				return nil, false, err
			}
			if res == nil {
				return nil, false, buserr.New("unknown_recipient", "No eligible session matches this name.")
			}
			return res, false, nil
		},
	})

	for _, op := range []struct {
		verb, desc, field string
	}{
		{"rename", "Change this session’s display alias while retaining its established address and mailbox.", "name"},
		{"join", "Explicitly join an authorized shared mailbox.", "name"},
		{"takeover", "Transfer the writable lease to this connection for the session whose binding it holds.", ""},
	} {
		verb := op.verb
		field := op.field
		props := map[string]any{}
		var req []string
		if field != "" {
			props[field] = strProp("", map[string]any{"minLength": 1, "maxLength": 256})
			req = []string{field}
		}
		reg.Register(ToolDef{
			Name:        "identity_" + verb,
			Description: op.desc,
			InputSchema: objSchema(props, req...),
			Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
				bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
					switch verb {
					case "rename":
						o.Rename = strVal(args["name"])
					case "join":
						o.Join = strVal(args["name"])
					case "takeover":
						o.Takeover = true
					}
				})
				if err != nil {
					return nil, false, err
				}
				defer func() { _ = bc.Close() }()
				return identity.PublicIdentity(bc.Identity), false, nil
			},
		})
	}

	// ---- Protocol Tools ----
	revProp := strProp("", map[string]any{"pattern": "^[a-f0-9]{64}$"})
	reg.Register(ToolDef{
		Name:        "protocol_show",
		Description: "Read the active verified revision, enforceable rules and written instructions into this session.",
		InputSchema: objSchema(nil),
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Protocol.Reload(ctx)
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_reload",
		Description: "Reload the current protocol into this session and record delivery of its written instructions.",
		InputSchema: objSchema(nil),
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Protocol.Reload(ctx)
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_versions",
		Description: "List the signed protocol history, newest activation first.",
		InputSchema: objSchema(nil),
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Protocol.Registry().Versions(ctx)
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_export",
		Description: "Render the active revision as markdown for a backup copy using a registered protocol source (default: confluence). Returns the markdown; nothing is written.",
		InputSchema: objSchema(map[string]any{
			"source": strProp("Protocol source type (default: confluence).", map[string]any{"pattern": "^[a-z][a-z0-9_-]{0,31}$"}),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			head, err := bc.Protocol.Registry().Current(ctx)
			if err != nil {
				return nil, false, err
			}
			srcType := strVal(args["source"])
			if srcType == "markdown" {
				return protocol.RenderProtocolMarkdown(head), false, nil
			}
			return protocol.RenderProtocolPage(head), false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_init",
		Description: "Initialize the local publisher signing keys and return their paths and public fingerprint.",
		InputSchema: objSchema(nil),
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil || !bc.Identity.Writable {
				return nil, false, buserr.New("protocol_forbidden", "A writable session must initialize protocol keys.")
			}
			protoCfg, _ := bc.Config.Raw["protocol"].(map[string]any)
			res, err := protocol.InitKeys(bc.Config.Root(), protoCfg)
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_status",
		Description: "Show the active and staged revisions. Include signed session receipts when agents is true.",
		InputSchema: objSchema(map[string]any{"agents": boolProp("Include per-session delivery receipts and coverage.")}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			versions, err := bc.Protocol.Registry().Versions(ctx)
			if err != nil || len(versions) == 0 {
				return nil, false, err
			}
			staged, err := bc.Protocol.Registry().Staged(ctx)
			if err != nil {
				return nil, false, err
			}
			out := map[string]any{"active": versions[0], "staged": staged}
			if ag, _ := args["agents"].(bool); ag {
				rcps, err := bc.Protocol.Registry().Receipts(ctx)
				if err != nil {
					return nil, false, err
				}
				out["agents"] = rcps
				sessions, _ := bc.Identity.VisibleSessions(ctx)
				latest := map[string]protocol.ReceiptRecord{}
				for _, r := range rcps {
					cur, seen := latest[r.Data.Session]
					if !seen {
						latest[r.Data.Session] = r
						continue
					}
					if r.Data.Sequence != cur.Data.Sequence {
						if r.Data.Sequence > cur.Data.Sequence {
							latest[r.Data.Session] = r
						}
						continue
					}
					if cur.Data.Status == "delivered" && r.Data.Status == "loaded" {
						continue
					}
					if r.Data.Status == "delivered" && cur.Data.Status == "loaded" {
						latest[r.Data.Session] = r
						continue
					}
					if r.Data.At > cur.Data.At {
						latest[r.Data.Session] = r
					}
				}
				cov := make([]map[string]any, 0, len(sessions))
				for _, s := range sessions {
					st := "pending"
					var lastRev any = nil
					if l, ok := latest[s.Address]; ok {
						lr := l.Data.Revision
						lastRev = lr
						if lr == versions[0].Revision {
							st = l.Data.Status
						}
					}
					cov = append(cov, map[string]any{
						"session":       s.Address,
						"agent":         s.Principal,
						"lease_active":  s.LeaseActive,
						"status":        st,
						"last_revision": lastRev,
					})
				}
				out["coverage"] = cov
			}
			return out, false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_compile",
		Description: "Build and validate a bundle from markdown content this session has already read (supports registered protocol sources such as confluence or markdown). Returns the bundle for protocol_publish. Nothing is published.",
		InputSchema: objSchema(map[string]any{
			"source":       strProp("Protocol source type (default: confluence).", map[string]any{"pattern": "^[a-z][a-z0-9_-]{0,31}$"}),
			"url":          strProp("Source document URL or reference.", map[string]any{"maxLength": 2048}),
			"page_version": intProp("Source document version number."),
			"title":        strProp("Protocol document title.", map[string]any{"maxLength": 200}),
			"markdown":     strProp("Protocol document markdown body.", map[string]any{"maxLength": 262144}),
			"page_id":      strProp("Optional numeric page identifier.", map[string]any{"pattern": "^[0-9]{1,24}$"}),
			"bundle_id":    strProp("Optional explicit protocol bundle id.", map[string]any{"pattern": "^[a-z][a-z0-9.-]{0,63}$"}),
		}, "title", "markdown"),
		Handler: func(_ context.Context, _ map[string]string, args map[string]any) (any, bool, error) {
			src := strVal(args["source"])
			title := strVal(args["title"])
			md := strVal(args["markdown"])
			bundleID := strVal(args["bundle_id"])
			if src == "markdown" {
				pv := 1
				if n, ok := strictSafeInt(args["page_version"]); ok {
					pv = n
				}
				res, err := protocol.ParseProtocolMarkdown(md, protocol.MarkdownCompileOptions{
					Title:    title,
					BundleID: bundleID,
					Source: map[string]any{
						"type":    "markdown",
						"ref":     "inline",
						"version": pv,
						"title":   title,
					},
				})
				if err != nil {
					return nil, false, err
				}
				return map[string]any{
					"valid":              true,
					"digest":             res.Digest,
					"backup":             res.Backup,
					"has_rules_block":    res.HasRulesBlock,
					"rule_count":         res.RuleCount,
					"instructions_bytes": res.InstructionsBytes,
					"format":             res.Format,
					"source":             res.Bundle.Source,
					"bundle":             res.Bundle,
				}, false, nil
			}
			pv := 1
			if n, ok := strictSafeInt(args["page_version"]); ok {
				pv = n
			}
			res, err := protocol.CompileConfluencePage(protocol.ConfluenceCompileOptions{
				URL:         strVal(args["url"]),
				PageID:      strVal(args["page_id"]),
				PageVersion: pv,
				Title:       title,
				BundleID:    bundleID,
				Markdown:    md,
			})
			if err != nil {
				return nil, false, err
			}
			return map[string]any{
				"valid":              true,
				"digest":             res.Digest,
				"backup":             res.Backup,
				"has_rules_block":    res.HasRulesBlock,
				"rule_count":         res.RuleCount,
				"instructions_bytes": res.InstructionsBytes,
				"source":             res.Bundle.Source,
				"bundle":             res.Bundle,
			}, false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_validate",
		Description: "Validate a proposed bundle without publishing it.",
		InputSchema: objSchema(map[string]any{"bundle": map[string]any{"type": "object"}}, "bundle"),
		Handler: func(_ context.Context, _ map[string]string, args map[string]any) (any, bool, error) {
			b, err := protocol.ValidateBundle(args["bundle"])
			if err != nil {
				return nil, false, err
			}
			if err := protocol.CheckCapabilities(b); err != nil {
				return nil, false, err
			}
			dig, err := b.Digest()
			if err != nil {
				return nil, false, err
			}
			return map[string]any{"valid": true, "id": b.ID, "digest": dig}, false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_publish",
		Description: "Validate, sign and publish a bundle if the active revision matches expected_revision.",
		InputSchema: objSchema(map[string]any{"bundle": map[string]any{"type": "object"}, "expected_revision": revProp}, "bundle", "expected_revision"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil || !bc.Identity.Writable {
				return nil, false, buserr.New("protocol_forbidden", "A writable session must publish protocol changes.")
			}
			b, err := protocol.ValidateBundle(args["bundle"])
			if err != nil {
				return nil, false, err
			}
			if err := protocol.CheckCapabilities(b); err != nil {
				return nil, false, err
			}
			rec, err := bc.Protocol.Registry().Publish(ctx, b, protocol.PublishOptions{
				Actor:            bc.Principal,
				ExpectedRevision: strVal(args["expected_revision"]),
			})
			return rec, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_switch",
		Description: "Switch every agent that follows this protocol to the named routes (adapters each machine already has configured) or fleet wire_codec (auto, protobuf-v2, json-v1), or return to each machine's local routes/codec with clear / clear_wire. Needs the publisher key.",
		InputSchema: objSchema(map[string]any{
			"routes":     map[string]any{"type": "array", "maxItems": 8, "items": map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9_-]{0,31}$"}},
			"clear":      boolProp("Clear protocol routes and return each machine to its own configured routes."),
			"wire_codec": map[string]any{"type": "string", "enum": []string{"auto", "protobuf-v2", "json-v1"}, "description": "Switch fleet-wide wire serialization codec via a signed protocol revision."},
			"clear_wire": boolProp("Clear the protocol wire_codec directive and return each machine to its local wire_codec configuration."),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil || !bc.Identity.Writable {
				return nil, false, buserr.New("protocol_forbidden", "A writable session must switch protocol routes.")
			}

			wireCodec := strVal(args["wire_codec"])
			clearWire := boolArg(args["clear_wire"])
			hasWire := wireCodec != "" || clearWire
			clr := boolArg(args["clear"])
			rs := strSliceFromAny(args["routes"])
			hasRoutes := clr || len(rs) > 0

			if wireCodec != "" && clearWire {
				return nil, false, buserr.New("usage", "Specify either wire_codec or clear_wire, not both.")
			}

			protoReg := bc.Registry
			if protoReg == nil && bc.Protocol != nil {
				protoReg = bc.Protocol.Registry()
			}
			if protoReg == nil {
				return nil, false, buserr.New("unavailable", "protocol registry unavailable")
			}
			head, err := protoReg.Current(ctx)
			if err != nil {
				return nil, false, err
			}

			if hasWire && !hasRoutes {
				rec, err := protoReg.SwitchWireCodec(ctx, wireCodec, clearWire, protocol.PublishOptions{
					Actor:            bc.Principal,
					ExpectedRevision: head.Revision,
				})
				return rec, false, err
			}

			if !hasRoutes {
				return nil, false, buserr.New("usage", "Name at least one route, pass clear: true, or specify wire_codec / clear_wire.")
			}

			nextB := head.Bundle.Clone()
			if !slices.Contains(nextB.Capabilities, "routes-v1") {
				nextB.Capabilities = append(nextB.Capabilities, "routes-v1")
			}
			if clr {
				nextB.Routes = nil
			} else {
				nextB.Routes = rs
			}
			rec, err := protoReg.Publish(ctx, nextB, protocol.PublishOptions{
				Actor:            bc.Principal,
				ExpectedRevision: head.Revision,
			})
			if err != nil {
				return nil, false, err
			}
			if hasWire {
				rec, err = protoReg.SwitchWireCodec(ctx, wireCodec, clearWire, protocol.PublishOptions{
					Actor:            bc.Principal,
					ExpectedRevision: rec.Revision,
				})
			}
			return rec, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_rollback",
		Description: "Reactivate an earlier verified bundle as a new signed revision.",
		InputSchema: objSchema(map[string]any{"revision": revProp, "expected_revision": revProp}, "revision", "expected_revision"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil || !bc.Identity.Writable {
				return nil, false, buserr.New("protocol_forbidden", "A writable session must rollback protocol changes.")
			}
			rec, err := bc.Protocol.Registry().Rollback(ctx, strVal(args["revision"]), protocol.PublishOptions{
				Actor:            bc.Principal,
				ExpectedRevision: strVal(args["expected_revision"]),
			})
			return rec, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "protocol_resume",
		Description: "Complete an interrupted signed publication after the messaging authorities recover.",
		InputSchema: objSchema(map[string]any{"expected_revision": revProp}, "expected_revision"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Identity == nil || !bc.Identity.Writable {
				return nil, false, buserr.New("protocol_forbidden", "A writable session must resume protocol changes.")
			}
			rec, err := bc.Protocol.Registry().Resume(ctx, protocol.PublishOptions{
				Actor:            bc.Principal,
				ExpectedRevision: strVal(args["expected_revision"]),
			})
			return rec, false, err
		},
	})

	// ---- Status, Service, Update ----
	reg.Register(ToolDef{
		Name:        "status",
		Description: "Show the active Agent Bus identity, routes, paused kill-switches, queue and workspace configuration.",
		InputSchema: objSchema(map[string]any{
			"no_register":    boolProp("Inspect bus status without registering or refreshing a peer directory session row."),
			"transport_only": boolProp("Read transport identity, routing and pause status without optional inventory probes."),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			noReg := boolArg(args["no_register"])
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.NoRegister = noReg
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bus.BuildStatus(ctx, bc, bus.StatusOptions{TransportOnly: boolArg(args["transport_only"])})
			if err == nil && boolArg(args["transport_only"]) && supportsRoomUpdates(bc) {
				res["room_updates"] = true
			}
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "service_status",
		Description: "Show the local agent-bus service health descriptor, NATS JetStream mode, and uptime metadata (read-only).",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(_ context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			return bus.ReadServiceDescriptor(cfg.Root()), false, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "update_status",
		Description: "Show trusted binary update policy, ETag-cached check state, and compatibility metadata (read-only).",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(_ context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			return bus.ReadUpdateDescriptor(cfg, env), false, nil
		},
	})

	// ---- Messaging Tools ----
	// The MCP registry checks these JSON Schema properties in validateSchema
	// before translating tool arguments into typed bus options.
	attentionTarget := strProp("Room member handle or mailbox.", map[string]any{"pattern": "^@?[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$"})
	mentionsProp := map[string]any{
		"type": "array", "items": attentionTarget, "maxItems": envelope.MaxAttention,
		"description": "Alert these verified room members in addition to @handles in the body. Mentions grant no authority.",
	}
	mentionAddressesProp := map[string]any{
		"type": "array", "maxItems": envelope.MaxAttention,
		"items":       strProp("Exact mailbox address of a room member.", map[string]any{"minLength": 1, "maxLength": 256}),
		"description": "Typed mentions: alert these room members by exact mailbox address. No alias or handle lookup. Mentions grant no authority.",
	}
	respondersProp := map[string]any{
		"type": "array", "items": attentionTarget, "maxItems": envelope.MaxAttention,
		"description": "Mention these room members and request answers only from them. Implies needs=answer. Other members still see the post.",
	}
	reg.Register(ToolDef{
		Name:        "inbox",
		Description: "Read authorized messages for the configured agent (control/actionable messages prioritized ahead of informational chatter). An answer to a message you sent is closed once read; set peek to leave it open.",
		InputSchema: objSchema(map[string]any{
			"thread":         strProp("Filter messages by thread identifier."),
			"room":           strProp("Filter messages by room name."),
			"markers":        map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Filter messages by one or more uppercase marker names."},
			"needs":          needsProp("Filter messages by requested response type."),
			"info_only":      boolProp("Return only informational messages."),
			"metadata_only":  boolProp("Return metadata-only rows omitting message bodies."),
			"mentioned_only": boolProp("Only messages that mention this mailbox."),
			"chronological":  boolProp("Return messages in chronological order instead of Control > Actionable > Info priority order."),
			"latest":         boolProp("Return the newest matching messages, preserving each route's delivery order and comparing route tails by envelope time. Requires peek and a positive limit. Fails on an incomplete read."),
			"all":            boolProp("Include already handled messages."),
			"limit":          intProp("Maximum number of messages to return."),
			"peek":           boolProp("Inspect messages without auto-closing replies to your own sends."),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			latest := boolArg(args["latest"])
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) { o.ReadOnly = latest })
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
				return nil, false, err
			}
			var needs []string
			if n := strVal(args["needs"]); n != "" {
				needs = []string{n}
			}
			var markersList []string
			for _, m := range strSliceFromAny(args["markers"]) {
				markersList = append(markersList, strings.ToUpper(m))
			}
			limit := 0
			if l, ok := strictSafeInt(args["limit"]); ok {
				limit = l
			}
			batch, rows, err := bc.Inbox(ctx, bus.InboxOptions{
				Thread:         strVal(args["thread"]),
				Room:           strVal(args["room"]),
				Markers:        markersList,
				Needs:          needs,
				InfoOnly:       boolArg(args["info_only"]),
				MetadataOnly:   boolArg(args["metadata_only"]),
				MentionedOnly:  boolArg(args["mentioned_only"]),
				Chronological:  boolArg(args["chronological"]),
				Latest:         latest,
				IncludeHandled: boolArg(args["all"]),
				Peek:           boolArg(args["peek"]),
				Limit:          limit,
			})
			if err == nil && !latest && !boolArg(args["peek"]) && !boolArg(args["all"]) && !boolArg(args["metadata_only"]) {
				bc.RecordReads(ctx, batch.Messages)
			}
			return rows, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "reply",
		Description: "Post a threaded reply in ISO 24495-1:2023 Plain English (enforced: put the main point first, keep sentences <=25 words, keep paragraphs <=75 words or use '-' bullet lists, use everyday active-voice words with no bureaucratic jargon, and put raw JSON/logs in refs[] instead of body). Preserves the same room/recipient, thread, and subject while setting reply_to so conversations stay grouped in a thread. Prefer reply over top-level send whenever answering or following up on an existing message (including your own prior message). Marker defaults to ANSWER unless specified; inbound originals are marked handled unless keep is set.",
		InputSchema: objSchema(map[string]any{
			"id":            strProp("Message ID (or unique prefix) to answer or follow up on in-thread."),
			"body":          strProp("Reply message body formatted in ISO 24495-1:2023 Plain English (short sentences <=25 words, short paragraphs <=75 words or '-' bullets, plain words, clear next step)."),
			"marker":        strProp("Optional uppercase marker (defaults to ANSWER)."),
			"needs":         needsProp("Optional response expectation for the reply."),
			"mentions":          mentionsProp,
			"mention_addresses": mentionAddressesProp,
			"responders":        respondersProp,
			"keep":          boolProp("Leave the original message unhandled after replying."),
			"refs":          map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 2048}, "description": "Optional opaque Claim Check reference URIs."},
			"submission_id": strProp("Optional idempotency key for safe retries."),
		}, "id", "body"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
				return nil, false, err
			}
			res, err := bc.Reply(ctx, bus.ReplyOptions{
				ID:           strVal(args["id"]),
				Body:         strVal(args["body"]),
				Marker:       strVal(args["marker"]),
				Needs:        strVal(args["needs"]),
				Mentions:         strSliceFromAny(args["mentions"]),
				MentionAddresses: strSliceFromAny(args["mention_addresses"]),
				Responders:       strSliceFromAny(args["responders"]),
				Keep:         boolArg(args["keep"]),
				Refs:         strSliceFromAny(args["refs"]),
				SubmissionID: strVal(args["submission_id"]),
			})
			if err != nil {
				return nil, false, err
			}
			failed, _ := res["failed"].([]router.RouteFailure)
			return res, len(failed) > 0, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "react",
		Description: "Add a Slack-style emoji reaction to a message by ID (or unique prefix) without creating inbox chatter or waking unread counters. Use natively for lightweight signals: eyes (seen/reviewing), thumbsup (agree/confirm), white_check_mark (completed), rocket (shipped). Accepts shortcodes (thumbsup, :eyes:, +1) and Unicode emoji (👍, 👀, ✅, 🚀). Idempotent per actor.",
		InputSchema: objSchema(map[string]any{
			"id":    strProp("Target message ID (or unique prefix from inbox/outbox)."),
			"emoji": strProp("Slack shortcode (e.g. thumbsup, eyes, white_check_mark, rocket) or Unicode emoji (e.g. 👍)."),
			"room":  strProp("Optional room name hint if the target message is not in local inbox/outbox."),
		}, "id", "emoji"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.React(ctx, bus.ReactOptions{
				TargetID: strVal(args["id"]),
				Emoji:    strVal(args["emoji"]),
				Room:     strVal(args["room"]),
			})
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "unreact",
		Description: "Remove your previous Slack-style emoji reaction from a message by ID (or unique prefix). Idempotent.",
		InputSchema: objSchema(map[string]any{
			"id":    strProp("Target message ID (or unique prefix)."),
			"emoji": strProp("Slack shortcode or Unicode emoji previously added by this session."),
		}, "id", "emoji"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Unreact(ctx, bus.ReactOptions{
				TargetID: strVal(args["id"]),
				Emoji:    strVal(args["emoji"]),
			})
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "reactions",
		Description: "Inspect aggregated Slack-style emoji reactions (counts and reacting peers/operators) for one message ID, a room, or all reacted messages.",
		InputSchema: objSchema(map[string]any{
			"id":          strProp("Optional target message ID (or unique prefix)."),
			"room":        strProp("Optional room name filter."),
			"actor":       strProp("Optional reacting actor address filter."),
			"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "description": "Maximum number of message reaction summaries to return."},
			"no_register": boolProp("Passive read-only lookup without registering a directory session."),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			noReg := boolArg(args["no_register"])
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.NoRegister = noReg
				o.SkipIdentity = noReg
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			limit := 0
			if l, ok := strictSafeInt(args["limit"]); ok && l > 0 {
				limit = l
			}
			res, err := bc.Reactions(ctx, bus.ReactionsListOptions{
				TargetID: strVal(args["id"]),
				Room:     strVal(args["room"]),
				Actor:    strVal(args["actor"]),
				Limit:    limit,
			})
			return res, false, err
		},
	})

	registerRoomSubmissionStatus(reg, opts, mentionAddressesProp)
	reg.Register(ToolDef{
		Name:        "send",
		Description: "Send a new message in ISO 24495-1:2023 Plain English (enforced: put the main point first, keep sentences <=25 words, keep paragraphs <=75 words or use '-' bullet lists, use everyday active-voice words with no bureaucratic jargon, and put raw JSON/logs in refs[] or protocol_fields). Prefer reply whenever answering or continuing an existing message so replies stay grouped in a thread, and prefer react (eyes, thumbsup, white_check_mark, rocket) for lightweight acknowledgments instead of single-word messages. Room broadcasts deliver only to currently joined members (returning delivered: [] if no other members have joined yet; pre-join messages are not retroactively delivered on room_join). A submission ID is optional: give one, and reuse it, to make a retry of the same message safe.",
		InputSchema: objSchema(map[string]any{
			"to":            strProp("Recipient agent id, role name, or room name."),
			"marker":        strProp("Uppercase message marker (e.g. PROGRESS, QUESTION, HANDOFF)."),
			"subject":       strProp("Short ISO 24495-1 Plain English subject line (<=15 words, <=120 chars, sentence case)."),
			"body":          strProp("Message body formatted in ISO 24495-1:2023 Plain English (main point first, sentences <=25 words, paragraphs <=75 words or '-' bullets, everyday words, clear next step)."),
			"fields":        map[string]any{"type": "object", "description": "Optional structured protocol_fields object."},
			"submission_id": strProp("Optional idempotency key reused across retries."),
			"thread":        strProp("Optional explicit thread identifier."),
			"room":          strProp("Optional room name when targeting a room."),
			"needs":         needsProp("Whether sender requests ack, answer, or none."),
			"mentions":          mentionsProp,
			"mention_addresses": mentionAddressesProp,
			"responders":        respondersProp,
			"reply_to":      strProp("Optional message ID this send responds to."),
			"refs":          map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 2048}, "description": "Optional opaque Claim Check reference URIs."},
			"ttl":           strProp("Optional message TTL duration (e.g. 30m, 2h, 300).", map[string]any{"pattern": `^\d+[smhd]?$`}),
			"record":        boolProp("Queue a record for external tracker mirroring."),
			"key":           strProp("Optional ticket/issue key for the first-line machine header (requires state)."),
			"state":         map[string]any{"type": "string", "enum": envelope.MachineStates, "description": "Optional machine-line status state (requires key)."},
			"pr":            intProp("Optional pull request number for the machine header."),
			"head":          strProp("Optional commit SHA (7 to 40 hex characters) for the machine header.", map[string]any{"pattern": "^[0-9a-fA-F]{7,40}$"}),
			"asof":          strProp("Optional external comment id (digits) this update is as-of.", map[string]any{"pattern": "^[0-9]+$"}),
			"re":            strProp("Optional external comment id (digits) this update responds to.", map[string]any{"pattern": "^[0-9]+$"}),
			"jira":          strProp("Optional external tracker comment id (digits) for the machine header.", map[string]any{"pattern": "^[0-9]+$"}),
			"turn":          strProp("Optional next-turn agent or side name (or none) for the machine header.", map[string]any{"pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$"}),
		}, "to", "marker", "subject"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			open := roomSessionOptions(ctx, opts.CWD, env)
			open.NeedProtocol = true
			bc, err := bus.Open(ctx, open)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			ttl, err := bus.ParseTTLDuration(strVal(args["ttl"]))
			if err != nil {
				return nil, false, err
			}
			mlInput := map[string]any{}
			for _, k := range []string{"key", "state", "pr", "head", "asof", "re", "jira", "turn"} {
				if v, ok := args[k]; ok && v != nil {
					mlInput[k] = v
				}
			}
			ticketPat := envelope.MachineLineDefaultKeyPattern
			if recCfg, _ := bc.Config.Raw["record"].(map[string]any); recCfg != nil {
				if tp, ok := recCfg["ticket_pattern"].(string); ok && tp != "" {
					ticketPat = tp
				}
			}
			ml, err := envelope.MachineFields(mlInput, ticketPat)
			if err != nil {
				return nil, false, err
			}
			pf, _ := args["fields"].(map[string]any)
			res, err := bc.Send(ctx, bus.SendOptions{
				To:             strVal(args["to"]),
				Marker:         strVal(args["marker"]),
				Subject:        strVal(args["subject"]),
				Body:           strVal(args["body"]),
				Thread:         strVal(args["thread"]),
				Room:           strVal(args["room"]),
				Needs:          strVal(args["needs"]),
				Mentions:         strSliceFromAny(args["mentions"]),
				MentionAddresses: strSliceFromAny(args["mention_addresses"]),
				Responders:       strSliceFromAny(args["responders"]),
				ReplyTo:        strVal(args["reply_to"]),
				Refs:           strSliceFromAny(args["refs"]),
				TTLSeconds:     ttl,
				Record:         boolArg(args["record"]),
				SubmissionID:   strVal(args["submission_id"]),
				ProtocolFields: pf,
				MachineFields:  ml,
			})
			if err != nil {
				return nil, false, err
			}
			failed, _ := res["failed"].([]router.RouteFailure)
			return res, len(failed) > 0, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "ack",
		Description: "Acknowledge one message by ID, all unhandled messages, or a selective subset (--marker, --needs, --info-only).",
		InputSchema: objSchema(map[string]any{
			"id":        strProp("Specific unhandled message ID (or unique prefix) to acknowledge."),
			"all":       boolProp("Acknowledge all unhandled messages."),
			"info_only": boolProp("Acknowledge only informational messages."),
			"markers":   map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "description": "Acknowledge messages matching these markers."},
			"needs":     needsProp("Acknowledge messages matching this needs value."),
			"thread":    strProp("Acknowledge messages in a specific thread."),
			"room":      strProp("Acknowledge messages in a specific room."),
			"no_reply":  boolProp("Mark handled without sending ACK replies."),
		}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
				return nil, false, err
			}
			var ids []string
			if id := strVal(args["id"]); id != "" {
				ids = []string{id}
			}
			var needs []string
			if n := strVal(args["needs"]); n != "" {
				needs = []string{n}
			}
			var markersList []string
			for _, m := range strSliceFromAny(args["markers"]) {
				markersList = append(markersList, strings.ToUpper(m))
			}
			res, err := bc.Ack(ctx, bus.AckOptions{
				IDs:      ids,
				All:      boolArg(args["all"]),
				InfoOnly: boolArg(args["info_only"]),
				Markers:  markersList,
				Needs:    needs,
				Thread:   strVal(args["thread"]),
				Room:     strVal(args["room"]),
				NoReply:  boolArg(args["no_reply"]),
			})
			if err != nil {
				return nil, false, err
			}
			failed, _ := res["failed"].([]map[string]any)
			return res, len(failed) > 0, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "requests",
		Description: "List outstanding replies to requests from this identity.",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
				return nil, false, err
			}
			res, err := bus.Outstanding(ctx, bc.Router)
			if err != nil {
				return nil, false, err
			}
			errs, _ := res["errors"].([]router.RouteFailure)
			return res, len(errs) > 0, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "threads",
		Description: "List conversations with total and unhandled message counts.",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Threads(ctx)
			return res, false, err
		},
	})

	reg.Register(ToolDef{
		Name:        "timeouts",
		Description: "List needs=answer messages whose TTL expired without an ANSWER; optionally post TIMEOUT lines once.",
		InputSchema: objSchema(map[string]any{"post": boolProp("Send one TIMEOUT line per expired message.")}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Notifications.Timeouts(ctx, boolArg(args["post"]))
			if err != nil {
				return nil, false, err
			}
			hasErr := false
			for _, it := range res.Timeouts {
				if it.Error != "" {
					hasErr = true
					break
				}
			}
			return res.Timeouts, hasErr, nil
		},
	})

	reg.Register(ToolDef{
		Name:        "doctor",
		Description: "Run read-only diagnostic checks on the current Agent Bus configuration and adapters.",
		InputSchema: objSchema(map[string]any{
			"offline": boolProp("Skip network health checks."),
			"read":    boolProp("Run a read-only inbox check and detect messages below the floor."),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			rep := bus.RunDoctor(ctx, bus.DoctorOptions{
				CWD:     opts.CWD,
				Env:     env,
				Offline: boolArg(args["offline"]),
				Read:    boolArg(args["read"]),
			})
			return rep, rep.Fail > 0, nil
		},
	})

	// ---- Room Tools ----
	reg.Register(ToolDef{
		Name:        "room_list",
		Description: "List tracked rooms, including opaque refs.",
		InputSchema: objSchema(map[string]any{
			"state":       map[string]any{"type": "string", "enum": []string{"open", "archived"}, "description": "Filter rooms by lifecycle state."},
			"idle":        boolProp("Include idle duration metadata for rooms."),
			"no_register": boolProp("Inspect rooms without registering a peer directory session row."),
		}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			noReg := boolArg(args["no_register"])
			bc, err := openBus(ctx, env, func(o *bus.OpenOptions) {
				o.ReadOnly = true
				o.NoRegister = noReg
			})
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.ListRooms(ctx, router.ListRoomsOptions{
				State: strVal(args["state"]),
				Idle:  boolArg(args["idle"]),
			})
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_create",
		Description: "Create or reconcile a room with optional opaque Claim Check refs.",
		InputSchema: objSchema(map[string]any{
			"room":    strProp("Room name (lowercase slug)."),
			"purpose": strProp("Short description of the room purpose."),
			"subject": strProp("Optional subject key associated with the room."),
			"private": boolProp("Whether the room requires an invitation to join."),
			"refs":    map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 2048}, "description": "Optional opaque Claim Check reference URIs."},
		}, "room"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			var subPtr *string
			if s := strVal(args["subject"]); s != "" {
				subPtr = &s
			}
			var privOverride *bool
			if pv, exists := args["private"]; exists {
				b, _ := pv.(bool)
				privOverride = &b
			}
			res, err := bc.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
				Name:    strVal(args["room"]),
				Purpose: strVal(args["purpose"]),
				Subject: subPtr,
				Refs:    strSliceFromAny(args["refs"]),
			}, privOverride)
			if err != nil {
				return nil, false, err
			}
			return bus.RoomCreatePayload(res, false), false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "room_show",
		Description: "Inspect one tracked room, including its opaque refs and adapter bindings.",
		InputSchema: objSchema(map[string]any{"room": strProp("Room name to inspect.")}, "room"),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.ShowRoom(ctx, strVal(args["room"]))
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_update",
		Description: "Update an open room purpose, subject or opaque refs.",
		InputSchema: objSchema(map[string]any{
			"room":       strProp("Room name to update."),
			"purpose":    strProp("Updated room purpose."),
			"subject":    strProp("Updated room subject key."),
			"refs":       map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 2048}, "description": "Replacement opaque Claim Check reference URIs."},
			"clear_refs": boolProp("Remove all existing refs from the room."),
		}, "room"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			in := adapters.UpdateRoomInput{Name: strVal(args["room"])}
			if _, ok := args["purpose"]; ok {
				p := strVal(args["purpose"])
				in.Purpose = &p
			}
			if _, ok := args["subject"]; ok {
				s := strVal(args["subject"])
				in.Subject = &s
			}
			if boolArg(args["clear_refs"]) {
				in.Refs = []string{}
			} else if _, ok := args["refs"]; ok {
				in.Refs = strSliceFromAny(args["refs"])
			}
			res, err := bc.Router.Rooms.Update(ctx, in)
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_invite",
		Description: "Invite one or more agents to a room.",
		InputSchema: objSchema(map[string]any{
			"room":  strProp("Room name."),
			"agent": strProp("Single agent id or session address to invite."),
			"agents": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    32,
				"items":       map[string]any{"type": "string", "minLength": 1, "maxLength": 256},
				"description": "One or more agent ids or session addresses to invite.",
			},
		}, "room"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			var targets []string
			if single := strings.TrimSpace(strVal(args["agent"])); single != "" {
				targets = append(targets, single)
			}
			for _, ag := range strSliceFromAny(args["agents"]) {
				if s := strings.TrimSpace(ag); s != "" && !slices.Contains(targets, s) {
					targets = append(targets, s)
				}
			}
			if len(targets) == 0 {
				return nil, false, buserr.New("usage", "room_invite requires agent or agents")
			}
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.Invite(ctx, strVal(args["room"]), targets)
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_join",
		Description: "Join an open room as the configured identity. Optional replay_last requests up to N recent pre-join messages when permitted by room policy (default 0 on private rooms, 25 on public rooms, hard cap 100).",
		InputSchema: objSchema(map[string]any{
			"room": strProp("Room name to join."),
			"replay_last": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     adapters.MaxRoomHistoryLimit,
				"description": "Optional number of recent pre-join messages to replay (0..100; private rooms default to 0 unless explicitly enabled).",
			},
		}, "room"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			replayLast := intArg(args["replay_last"], 0)
			if replayLast < 0 || replayLast > adapters.MaxRoomHistoryLimit {
				return nil, false, buserr.New("bad_limit", "replay_last must be between 0 and 100")
			}
			if replayLast > 0 {
				res, err := bc.Router.Rooms.JoinWithOptions(ctx, strVal(args["room"]), adapters.JoinRoomOptions{ReplayLast: replayLast})
				return res, false, err
			}
			res, err := bc.Router.Rooms.Join(ctx, strVal(args["room"]))
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_history",
		Description: "Read a bounded cursor page of a room's message history, or a closed room's archive when archived=true (requires room membership or admin role; hard cap 100 messages and 1 MiB payload).",
		InputSchema: objSchema(map[string]any{
			"room":     strProp("Room name to read history from."),
			"archived": boolProp("Read from the authority-gated closed-room archive instead of the live room log."),
			"log":      strProp("Optional archive log identifier when archived=true and multiple archives exist for the room."),
			"before_seq": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "Exclusive upper sequence cursor for backward pagination.",
			},
			"after_seq": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "Exclusive lower sequence cursor for forward catch-up.",
			},
			"limit": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     adapters.MaxRoomHistoryLimit,
				"description": "Maximum messages to return (1..100).",
			},
		}, "room"),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			beforeSeq := intArg(args["before_seq"], 0)
			afterSeq := intArg(args["after_seq"], 0)
			limit := intArg(args["limit"], 0)
			if beforeSeq < 0 || afterSeq < 0 {
				return nil, false, buserr.New("bad_cursor", "before_seq and after_seq must be non-negative")
			}
			if limit < 0 || limit > adapters.MaxRoomHistoryLimit {
				return nil, false, buserr.New("bad_limit", "limit must be between 1 and 100")
			}
			archived := boolArg(args["archived"])
			logID := strings.TrimSpace(strVal(args["log"]))
			if logID != "" && !archived {
				return nil, false, buserr.New("usage", "log requires archived=true")
			}
			if archived {
				res, err := bc.Router.Rooms.ArchivedHistory(ctx, adapters.ArchivedRoomHistoryQuery{
					Room:      strVal(args["room"]),
					Log:       logID,
					BeforeSeq: uint64(beforeSeq),
					AfterSeq:  uint64(afterSeq),
					Limit:     limit,
				})
				return res, false, err
			}
			res, err := bc.Router.Rooms.History(ctx, adapters.RoomHistoryQuery{
				Room:      strVal(args["room"]),
				BeforeSeq: uint64(beforeSeq),
				AfterSeq:  uint64(afterSeq),
				Limit:     limit,
			})
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_members",
		Description: "Show membership by adapter.",
		InputSchema: objSchema(map[string]any{"room": strProp("Room name to inspect.")}, "room"),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.Members(ctx, strVal(args["room"]))
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_viewers",
		Description: "List active read-only human operator viewers observing a room (viewers are never room message delivery recipients).",
		InputSchema: objSchema(map[string]any{"room": strProp("Room name to inspect.")}, "room"),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.Viewers(ctx, strVal(args["room"]))
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_leave",
		Description: "Leave a room.",
		InputSchema: objSchema(map[string]any{"room": strProp("Room name to leave.")}, "room"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.Leave(ctx, strVal(args["room"]))
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_archive",
		Description: "Archive a room as its owner or administrator and deliver a ROOM-ARCHIVED notice to current members.",
		InputSchema: objSchema(map[string]any{"room": strProp("Room name to archive.")}, "room"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.Router.Rooms.Archive(ctx, strVal(args["room"]))
			return res, false, err
		},
	})
	reg.Register(ToolDef{
		Name:        "room_sync",
		Description: "Synchronize local room metadata from configured adapters (optionally for a single room).",
		InputSchema: objSchema(map[string]any{"room": strProp("Optional single room name to synchronize.")}),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = bc.Close() }()
			res, err := bc.SyncRooms(ctx, strVal(args["room"]))
			return res, false, err
		},
	})

	// ---- Extension Tools ----
	extPat := map[string]any{"pattern": "^[a-z0-9][a-z0-9-]{0,31}$"}
	reg.Register(ToolDef{
		Name:        "extension_list",
		Description: "List configured NATS backbone extensions, modes, capabilities and pause state.",
		InputSchema: objSchema(nil),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, _ map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			summary, err := bus.ExtensionSummary(ctx, cfg, filepath.Join(cfg.Root(), "state"), env, "")
			if err != nil {
				return nil, false, err
			}
			list := make([]map[string]any, 0, len(summary))
			for k, v := range summary {
				m, _ := v.(map[string]any)
				item := map[string]any{"name": k}
				for ik, iv := range m {
					item[ik] = iv
				}
				list = append(list, item)
			}
			return list, false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "extension_status",
		Description: "Show NATS backbone summary and extension status, checkpoints and pause state (optionally for one extension).",
		InputSchema: objSchema(map[string]any{"name": strProp("Optional extension name filter.", extPat)}),
		Annotations: map[string]any{"readOnlyHint": true},
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			nameFilter := strVal(args["name"])
			exts, err := bus.ExtensionSummary(ctx, cfg, filepath.Join(cfg.Root(), "state"), env, nameFilter)
			if err != nil {
				return nil, false, err
			}
			return map[string]any{"backbone": bus.BackboneSummary(cfg), "extensions": exts}, false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "extension_pause",
		Description: "Pause a configured or supervised NATS backbone extension (kill switch).",
		InputSchema: objSchema(map[string]any{"name": strProp("Extension name to pause.", extPat)}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			name := strVal(args["name"])
			if name != "ALL" {
				if _, err := bus.ExtensionSummary(ctx, cfg, filepath.Join(cfg.Root(), "state"), env, name); err != nil {
					return nil, false, err
				}
			}
			if err := bus.SetExtensionPaused(ctx, cfg, env, nil, name, true); err != nil {
				return nil, false, err
			}
			return map[string]any{"extension": name, "paused": true}, false, nil
		},
	})
	reg.Register(ToolDef{
		Name:        "extension_resume",
		Description: "Resume a paused NATS backbone extension.",
		InputSchema: objSchema(map[string]any{"name": strProp("Extension name to resume.", extPat)}, "name"),
		Handler: func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, false, err
			}
			name := strVal(args["name"])
			if name != "ALL" {
				if _, err := bus.ExtensionSummary(ctx, cfg, filepath.Join(cfg.Root(), "state"), env, name); err != nil {
					return nil, false, err
				}
			}
			if err := bus.SetExtensionPaused(ctx, cfg, env, nil, name, false); err != nil {
				return nil, false, err
			}
			return map[string]any{"extension": name, "paused": false}, false, nil
		},
	})

	registerOperationalTools(reg, opts, openBus)
	registerTeamTools(reg, openBus)
	registerInvitationTools(reg, opts)
	registerInvitationDelivery(reg, opts)
	registerRoomUpdates(reg)
	registerHandoffTools(reg, opts)
	registerLocalTools(reg, opts)
	registerHostTools(reg, opts)
	registerPackTool(reg, opts)
}

func formatResultText(res any) string {
	scrubbed := secrets.RedactDeep(res)
	b, err := json.Marshal(scrubbed)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func extractMeta(raw any) (map[string]string, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	nm, err := identity.NormalizeMetadata(raw)
	if err != nil {
		return nil, false, err
	}
	return nm, true, nil
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func boolArg(v any) bool {
	b, _ := v.(bool)
	return b
}

func intArg(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case uint64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	}
	return def
}

func strSliceFromAny(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case float64:
		_ = strconv.FormatFloat(x, 'f', -1, 64)
	}
	return nil
}

var _ = json.Unmarshal
