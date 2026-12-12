package mcp

import (
	"context"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
)

const (
	URIProtocolActive = "agent-bus://protocol/active"
	URIInboxUnread    = "agent-bus://inbox/unread"
	URIInboxMentions  = "agent-bus://inbox/mentions"
	URIStatus         = "agent-bus://status"
)

var (
	roomParamRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)
	extParamRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	threadCtrlRe = regexp.MustCompile(`[\x00-\x1f\x7f]`)
)

// ResourceDef defines a static MCP resource (optionally subscribable).
type ResourceDef struct {
	URI          string                                                        `json:"uri"`
	Name         string                                                        `json:"name"`
	MimeType     string                                                        `json:"mimeType"`
	Subscribable bool                                                          `json:"-"`
	Read         func(ctx context.Context, env map[string]string) (any, error) `json:"-"`
}

// TemplateDef defines a parameterized URI Resource Template.
type TemplateDef struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
	vars        []string
	regex       *regexp.Regexp
	Validate    func(params map[string]string) bool                                                     `json:"-"`
	Read        func(ctx context.Context, env map[string]string, params map[string]string) (any, error) `json:"-"`
}

// ResourceRegistry stores static resources and compiled URI templates.
type ResourceRegistry struct {
	resOrder []string
	resMap   map[string]ResourceDef
	tplOrder []string
	tplMap   map[string]TemplateDef
}

func NewResourceRegistry() *ResourceRegistry {
	return &ResourceRegistry{
		resMap: make(map[string]ResourceDef),
		tplMap: make(map[string]TemplateDef),
	}
}

func (r *ResourceRegistry) RegisterResource(def ResourceDef) {
	if def.MimeType == "" {
		def.MimeType = "application/json"
	}
	if _, exists := r.resMap[def.URI]; !exists {
		r.resOrder = append(r.resOrder, def.URI)
	}
	r.resMap[def.URI] = def
}

func (r *ResourceRegistry) RegisterTemplate(def TemplateDef) {
	if def.MimeType == "" {
		def.MimeType = "application/json"
	}
	def.vars, def.regex = compileTemplateRegex(def.URITemplate)
	if _, exists := r.tplMap[def.URITemplate]; !exists {
		r.tplOrder = append(r.tplOrder, def.URITemplate)
	}
	r.tplMap[def.URITemplate] = def
}

func (r *ResourceRegistry) ListResources() []ResourceDef {
	out := make([]ResourceDef, 0, len(r.resOrder))
	for _, u := range r.resOrder {
		out = append(out, r.resMap[u])
	}
	return out
}

func (r *ResourceRegistry) ListTemplates() []TemplateDef {
	out := make([]TemplateDef, 0, len(r.tplOrder))
	for _, u := range r.tplOrder {
		out = append(out, r.tplMap[u])
	}
	return out
}

func (r *ResourceRegistry) GetResource(uri string) (ResourceDef, bool) {
	d, ok := r.resMap[uri]
	return d, ok
}

func (r *ResourceRegistry) ReadResource(ctx context.Context, env map[string]string, uri string) (string, string, int, error) {
	if res, ok := r.resMap[uri]; ok {
		raw, err := res.Read(ctx, env)
		if err != nil {
			return "", "", -32603, err
		}
		return formatResultText(raw), res.MimeType, 0, nil
	}
	for _, k := range r.tplOrder {
		tpl := r.tplMap[k]
		m := tpl.regex.FindStringSubmatch(uri)
		if m == nil {
			continue
		}
		params := make(map[string]string, len(tpl.vars))
		validDec := true
		for i, vn := range tpl.vars {
			dec, err := url.PathUnescape(m[i+1])
			if err != nil {
				validDec = false
				break
			}
			params[vn] = dec
		}
		if !validDec {
			continue
		}
		if tpl.Validate != nil && !tpl.Validate(params) {
			return "", "", buserr.MCPInvalidParams, buserr.New("usage", "Invalid resource URI parameters for "+uri)
		}
		raw, err := tpl.Read(ctx, env, params)
		if err != nil {
			return "", "", -32603, err
		}
		return formatResultText(raw), tpl.MimeType, 0, nil
	}
	return "", "", -32002, buserr.New("not_found", "Unknown Agent Bus resource")
}

func compileTemplateRegex(tmpl string) ([]string, *regexp.Regexp) {
	var vars []string
	var pat strings.Builder
	pat.WriteString("^")
	for i := 0; i < len(tmpl); {
		if tmpl[i] == '{' {
			end := strings.IndexByte(tmpl[i:], '}')
			if end > 1 {
				name := tmpl[i+1 : i+end]
				vars = append(vars, name)
				pat.WriteString("([^/]+)")
				i += end + 1
				continue
			}
		}
		pat.WriteString(regexp.QuoteMeta(tmpl[i : i+1]))
		i++
	}
	pat.WriteString("$")
	return vars, regexp.MustCompile(pat.String())
}

// RegisterDefaultResources wires the active protocol, unread and personal inboxes,
// and URI templates for status, rooms, threads, and extensions.
func RegisterDefaultResources(reg *ResourceRegistry, opts ServerOptions) {
	openBus := func(ctx context.Context, env map[string]string) (*bus.Context, error) {
		return bus.Open(ctx, bus.OpenOptions{CWD: opts.CWD, Env: env, NeedProtocol: true, ReadOnly: true})
	}

	reg.RegisterResource(ResourceDef{
		URI:          URIProtocolActive,
		Name:         "Active Agent Bus protocol",
		MimeType:     "application/json",
		Subscribable: true,
		Read: func(ctx context.Context, env map[string]string) (any, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, err
			}
			defer func() { _ = bc.Close() }()
			if bc.Protocol == nil {
				return nil, buserr.New("not_found", "Protocol runtime is not available")
			}
			return bc.Protocol.Reload(ctx)
		},
	})

	for _, inbox := range []ResourceDef{
		{URI: URIInboxUnread, Name: "Unread Agent Bus inbox"},
		{URI: URIInboxMentions, Name: "Personal mentions in the bound Agent Bus mailbox"},
	} {
		reg.RegisterResource(ResourceDef{
			URI:          inbox.URI,
			Name:         inbox.Name,
			MimeType:     "application/json",
			Subscribable: true,
			Read: func(ctx context.Context, env map[string]string) (any, error) {
				bc, err := openBus(ctx, env)
				if err != nil {
					return nil, err
				}
				defer func() { _ = bc.Close() }()
				if inbox.URI == URIInboxMentions {
					return readMentions(ctx, bc)
				}
				rcv, err := bc.Router.Receive(ctx, router.ReceiveFilter{DryRun: true})
				if err != nil {
					return nil, err
				}
				return router.WaitMetadata(rcv.Messages), nil
			},
		})

	}
	reg.RegisterTemplate(TemplateDef{
		URITemplate: URIStatus,
		Name:        "Agent Bus live status",
		Description: "Live Agent Bus identity, routes, adapters, extensions, and queue summary.",
		MimeType:    "application/json",
		Read: func(ctx context.Context, env map[string]string, _ map[string]string) (any, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, err
			}
			defer func() { _ = bc.Close() }()
			return bus.BuildStatus(ctx, bc)
		},
	})

	reg.RegisterTemplate(TemplateDef{
		URITemplate: "agent-bus://rooms/{name}",
		Name:        "Agent Bus room",
		Description: "Room metadata, refs, and adapter bindings for a tracked room.",
		MimeType:    "application/json",
		Validate:    func(p map[string]string) bool { return roomParamRe.MatchString(p["name"]) },
		Read: func(ctx context.Context, env map[string]string, p map[string]string) (any, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, err
			}
			defer func() { _ = bc.Close() }()
			return bc.Router.Rooms.ShowRoom(ctx, p["name"])
		},
	})

	reg.RegisterTemplate(TemplateDef{
		URITemplate: "agent-bus://threads/{thread}",
		Name:        "Agent Bus thread metadata",
		Description: "Metadata-only inbox messages for a specific thread (non-consuming peek).",
		MimeType:    "application/json",
		Validate: func(p map[string]string) bool {
			t := p["thread"]
			return len(t) >= 1 && len(t) <= 200 && !threadCtrlRe.MatchString(t)
		},
		Read: func(ctx context.Context, env map[string]string, p map[string]string) (any, error) {
			bc, err := openBus(ctx, env)
			if err != nil {
				return nil, err
			}
			defer func() { _ = bc.Close() }()
			rcv, err := bc.Router.Receive(ctx, router.ReceiveFilter{Thread: p["thread"], DryRun: true})
			if err != nil {
				return nil, err
			}
			return router.WaitMetadata(rcv.Messages), nil
		},
	})

	reg.RegisterTemplate(TemplateDef{
		URITemplate: "agent-bus://extensions/{name}",
		Name:        "Agent Bus extension status",
		Description: "Checkpoint, mode, and pause status for a configured backbone extension.",
		MimeType:    "application/json",
		Validate:    func(p map[string]string) bool { return extParamRe.MatchString(p["name"]) },
		Read: func(ctx context.Context, env map[string]string, p map[string]string) (any, error) {
			cfg, err := config.LoadConfig(config.LoadOptions{CWD: opts.CWD, Env: env})
			if err != nil {
				return nil, err
			}
			extName := p["name"]
			exts, err := bus.ExtensionSummary(ctx, cfg, filepath.Join(cfg.Root(), "state"), env, extName)
			if err != nil {
				return nil, err
			}
			return map[string]any{"backbone": bus.BackboneSummary(cfg), "extensions": exts}, nil
		},
	})
}

// subManager tracks active resource subscriptions for a single MCP stdio connection.
type subManager struct {
	mu      sync.Mutex
	baseCtx context.Context
	cwd     string
	notify  func(uri string)
	onError func(uri string, err error)
	cancels map[string]context.CancelFunc
}

func newSubManager(baseCtx context.Context, cwd string, notify func(uri string), onError func(uri string, err error)) *subManager {
	return &subManager{
		baseCtx: baseCtx,
		cwd:     cwd,
		notify:  notify,
		onError: onError,
		cancels: make(map[string]context.CancelFunc),
	}
}

func (m *subManager) Subscribe(ctx context.Context, uri string, env map[string]string) error {
	m.Unsubscribe(uri)
	parentCtx := m.baseCtx
	if parentCtx == nil {
		parentCtx = ctx
	}
	subCtx, cancel := context.WithCancel(parentCtx)
	bc, err := bus.Open(subCtx, bus.OpenOptions{CWD: m.cwd, Env: env, NeedProtocol: true, ReadOnly: true})
	if err != nil {
		cancel()
		return err
	}

	switch uri {
	case URIProtocolActive:
		if bc.Protocol == nil {
			cancel()
			_ = bc.Close()
			return buserr.New("not_found", "Protocol runtime is not available")
		}
		lastRev := ""
		if cur, err := bc.Protocol.Reload(subCtx); err == nil && cur != nil {
			lastRev = cur.Revision
		}
		unsub, err := bc.Protocol.Registry().Store().Subscribe(subCtx, func() {
			cur, rErr := bc.Protocol.Reload(subCtx)
			if rErr != nil {
				if m.onError != nil {
					m.onError(uri, rErr)
				}
				return
			}
			if cur != nil && cur.Revision != lastRev {
				lastRev = cur.Revision
				m.notify(uri)
			}
		})
		if err != nil {
			cancel()
			_ = bc.Close()
			return err
		}
		var hbDone chan struct{}
		if bc.Identity != nil {
			hbDone = make(chan struct{})
			hbDur := bc.Identity.LeaseTTL() / 3
			if hbDur < 50*time.Millisecond {
				hbDur = 50 * time.Millisecond
			}
			go func() {
				defer close(hbDone)
				hbTicker := time.NewTicker(hbDur)
				defer hbTicker.Stop()
				for {
					select {
					case <-subCtx.Done():
						return
					case <-hbTicker.C:
						if rErr := bc.Identity.RenewLease(subCtx); rErr != nil && subCtx.Err() == nil && m.onError != nil {
							m.onError(uri, rErr)
						}
					}
				}
			}()
		}
		m.mu.Lock()
		m.cancels[uri] = func() {
			cancel()
			unsub()
			if hbDone != nil {
				<-hbDone
			}
			_ = bc.Close()
		}
		m.mu.Unlock()
		return nil

	case URIInboxUnread, URIInboxMentions:
		filter := router.ReceiveFilter{DryRun: true, MentionedOnly: uri == URIInboxMentions}
		if filter.MentionedOnly && !personalMailbox(bc) {
			cancel()
			_ = bc.Close()
			return buserr.New("forbidden", "personal mentions require a bound mailbox")
		}
		// Perform non-consuming initial read before reporting subscribe success.
		seen := map[string]struct{}{}
		if rcv, err := bc.Router.Receive(subCtx, filter); err == nil {
			for _, it := range rcv.Messages {
				if it.Envelope != nil && !it.Held {
					seen[it.Envelope.ID] = struct{}{}
				}
			}
		} else {
			cancel()
			_ = bc.Close()
			return err
		}

		wakeCh := make(chan struct{}, 1)
		var unsubs []func()
		for _, route := range bc.Router.Routes {
			ad := bc.Router.Adapters[route]
			if ad == nil {
				continue
			}
			if u, uErr := adapters.SubscribeInboxWake(subCtx, ad, adapters.HistoryFilter{
				Address: bc.Router.Self,
				Box:     "inbox",
				OnError: func(e error) {
					if subCtx.Err() == nil && m.onError != nil {
						m.onError(uri, e)
					}
				},
			}, func() {
				select {
				case wakeCh <- struct{}{}:
				default:
				}
			}); uErr == nil && u != nil {
				unsubs = append(unsubs, u)
			}
		}

		pollDur := 250 * time.Millisecond
		if cfgPoll := time.Duration(bc.Config.PollMS()) * time.Millisecond; cfgPoll > 0 && cfgPoll < pollDur {
			pollDur = cfgPoll
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(pollDur)
			defer ticker.Stop()
			var hbTicker *time.Ticker
			var hbCh <-chan time.Time
			if bc.Identity != nil {
				hbDur := bc.Identity.LeaseTTL() / 3
				if hbDur < 50*time.Millisecond {
					hbDur = 50 * time.Millisecond
				}
				hbTicker = time.NewTicker(hbDur)
				defer hbTicker.Stop()
				hbCh = hbTicker.C
			}
			defer func() {
				for _, u := range unsubs {
					u()
				}
				_ = bc.Close()
			}()
			check := func() {
				rcv, err := bc.Router.Receive(subCtx, filter)
				if err != nil {
					if subCtx.Err() == nil && m.onError != nil {
						m.onError(uri, err)
					}
					return
				}
				if len(rcv.Errors) > 0 && subCtx.Err() == nil && m.onError != nil {
					for _, rf := range rcv.Errors {
						m.onError(uri, buserr.New(rf.Code, rf.Error))
					}
				}
				curIDs := make(map[string]struct{}, len(rcv.Messages))
				hasNew := false
				for _, it := range rcv.Messages {
					if it.Envelope == nil || it.Held {
						continue
					}
					curIDs[it.Envelope.ID] = struct{}{}
					if _, old := seen[it.Envelope.ID]; !old {
						hasNew = true
					}
				}
				seen = curIDs
				if hasNew && subCtx.Err() == nil {
					m.notify(uri)
				}
			}
			for {
				select {
				case <-subCtx.Done():
					return
				case <-hbCh:
					if rErr := bc.Identity.RenewLease(subCtx); rErr != nil && subCtx.Err() == nil && m.onError != nil {
						m.onError(uri, rErr)
					}
				case <-wakeCh:
					check()
				case <-ticker.C:
					check()
				}
			}
		}()

		m.mu.Lock()
		m.cancels[uri] = func() {
			cancel()
			<-done
		}
		m.mu.Unlock()
		return nil

	default:
		cancel()
		_ = bc.Close()
		return buserr.New("bad_config", "resource does not support subscription")
	}
}

func (m *subManager) Unsubscribe(uri string) {
	m.mu.Lock()
	c := m.cancels[uri]
	delete(m.cancels, uri)
	m.mu.Unlock()
	if c != nil {
		c()
	}
}

func (m *subManager) CloseAll() {
	m.mu.Lock()
	list := make([]context.CancelFunc, 0, len(m.cancels))
	for k, c := range m.cancels {
		list = append(list, c)
		delete(m.cancels, k)
	}
	m.mu.Unlock()
	for _, c := range list {
		c()
	}
}
