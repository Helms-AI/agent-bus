// Package bus provides the shared in-process runtime Facade used identically by
// CLI subcommands, the MCP stdio server, and the background service.
package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// OpenOptions configures bus.Open.
type OpenOptions struct {
	CWD             string
	Env             map[string]string
	Profile         string
	Scope           string
	Home            string
	Agent           string
	Host            string
	Session         string
	Address         string // Use a session already held on this device.
	Title           string
	Repository      string
	Rename          string
	Join            string
	Takeover        bool
	Metadata        map[string]string
	HasMetadata     bool
	ClearMeta       bool
	ActorKind       string
	Operator        *identity.OperatorInfo
	Presence        string
	ViewingRoom     string
	HasPresence     bool
	HasViewingRoom  bool
	Config          *config.Config
	ExistingSession bool // Read the bound session without creating or renewing a registration.
	SkipIdentity    bool
	NoRegister      bool
	NeedProtocol    bool
	// SessionTransport borrows only a matching live NATS connection.
	// Each invocation still opens its normal identity, policy and stores.
	SessionTransport *Context
	ReadOnly         bool
	IdentityWrite    bool
	Offline          bool
	Now              func() time.Time
	Events           *events.BusEventBus
	Directory        identity.Directory
	State            state.Store
	Sink             state.RecordSinkSPI
	Adapters         map[string]adapters.Adapter
}

type hostActorKey struct{}

// HostActor is the identity explicitly selected by a trusted process launcher.
// Only a launch-time --agent may link a principal to a human operator.
type HostActor struct {
	Kind      string
	Principal string
}

// WithHostActor carries the host binding into each request and subscription
// without creating an environment variable or a tool argument that can set it.
func WithHostActor(ctx context.Context, actor HostActor) context.Context {
	return context.WithValue(ctx, hostActorKey{}, actor)
}

// Context holds the initialized runtime collaborators for a single Agent Bus invocation or MCP session.
type Context struct {
	Config    *config.Config
	Env       map[string]string
	CWD       string
	Agent     string
	Principal string
	Endpoint  string
	Identity  *identity.Session
	Directory identity.Directory
	State     state.Store
	Sink      state.RecordSinkSPI
	Adapters  map[string]adapters.Adapter
	Registry  *protocol.Registry
	Protocol  *protocol.Runtime
	Router    *router.Router
	Events    *events.BusEventBus
	Pool      *natsutil.ConnectionPool
	Version   string
	Now       func() time.Time

	releases []func()
}

// Open initializes Config, Directory, Identity, Mailbox/Sink, Adapters, Protocol Runtime, and Router in-process.
func Open(ctx context.Context, opts OpenOptions) (*Context, error) {
	if host, bound := ctx.Value(hostActorKey{}).(HostActor); bound && !opts.SkipIdentity {
		if (opts.ActorKind != "" && opts.ActorKind != host.Kind) || (opts.Agent != "" && opts.Agent != host.Principal) {
			return nil, buserr.New("usage", "requested identity conflicts with the host connection")
		}
		opts.ActorKind, opts.Agent = host.Kind, host.Principal
	}
	env := opts.Env
	if env == nil {
		env = envFromOS()
	}
	cwd := opts.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cfg := opts.Config
	var err error
	if cfg == nil {
		cfg, err = config.LoadConfig(config.LoadOptions{
			CWD:     cwd,
			Env:     env,
			Profile: opts.Profile,
			Scope:   opts.Scope,
			Home:    opts.Home,
		})
		if err != nil {
			return nil, err
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	evBus := opts.Events
	if evBus == nil {
		evBus = events.NewBus()
	}

	principal := opts.Agent
	if principal == "" {
		principal = cfg.Agent()
	}
	root := cfg.Root()
	var lookup natsutil.CredentialLookup
	if isolated, _ := cfg.Raw["isolated"].(bool); isolated && cfg.Profile != "" && !opts.Offline && env["AGENT_BUS_INVITE_SERVER"] != "" {
		lookup = invitation.GuestLookup(env, cwd, cfg.Profile)
	}
	pool := natsutil.NewCredentialPool(lookup)
	if source := opts.SessionTransport; source != nil {
		if source.Pool == nil || source.Identity == nil || cwd != source.CWD || !maps.Equal(env, source.Env) ||
			!reflect.DeepEqual(cfg, source.Config) || opts.Offline || opts.SkipIdentity {
			return nil, buserr.New("forbidden", "room operation requires its original session")
		}
		pool = source.Pool.BorrowConnected(lookup)
	}
	var releases []func()
	cleanupPartial := func(dir identity.Directory) {
		if dir != nil {
			_ = dir.Close()
		}
		for _, rel := range releases {
			if rel != nil {
				rel()
			}
		}
		pool.CloseAll()
	}

	dir := opts.Directory
	if dir == nil {
		dirCfg, _ := cfg.Raw["directory"].(map[string]any)
		if dirCfg == nil {
			if idCfg, _ := cfg.Raw["identity"].(map[string]any); idCfg != nil {
				dirCfg, _ = idCfg["directory"].(map[string]any)
			}
		}
		mbCfg, _ := cfg.Raw["mailbox"].(map[string]any)
		dirType := ""
		if dirCfg != nil {
			dirType, _ = dirCfg["type"].(string)
		}
		fellBackToMailbox := false
		if dirType == "" && mbCfg != nil && mbCfg["type"] == "nats" {
			dirType = "nats"
			dirCfg = mbCfg
			fellBackToMailbox = true
		}
		if dirType == "nats" && dirCfg != nil && !opts.Offline {
			cc := natsutil.ClientConfigFromMap(dirCfg)
			if opts.ExistingSession {
				cc.Provision = false
			}
			if fellBackToMailbox {
				cc.Bucket = ""
			}
			d, dErr := identity.OpenNatsDirectoryWithPool(ctx, pool, cc, env)
			if dErr != nil {
				cleanupPartial(nil)
				return nil, dErr
			}
			dir = d
		} else {
			dir = identity.NewFileDirectory(filepath.Join(root, "identity", "directory"))
		}
	}

	var sess *identity.Session
	endpoint := principal
	noRegister := opts.NoRegister || isTruthyEnv(env["AGENT_BUS_NO_REGISTER"])
	if opts.ExistingSession || (!opts.SkipIdentity && !noRegister) {
		idCfg, _ := cfg.Raw["identity"].(map[string]any)
		policy := ""
		if idCfg != nil {
			policy, _ = idCfg["collision_policy"].(string)
		}
		regMap, _ := cfg.Raw["registry"].(map[string]any)
		launched := identity.LaunchIdentity(identity.LaunchOptions{Root: root, CWD: cwd, Env: env})
		hostVal := opts.Host
		if hostVal == "" && launched != nil {
			hostVal = launched.Host
		}
		address := opts.Address
		if address == "" && opts.Session == "" {
			address = env["AGENT_BUS_ADDRESS"]
		}
		sessVal := opts.Session
		if sessVal == "" && address == "" && launched != nil {
			sessVal = launched.SessionID
		}
		titleVal := opts.Title
		if titleVal == "" && launched != nil {
			titleVal = launched.Title
		}
		actorKind := opts.ActorKind
		if actorKind == "" {
			actorKind = env["AGENT_BUS_ACTOR_KIND"]
		}
		// Standalone human operator sessions must not inherit a configured AI agent principal
		// unless --agent was explicitly requested.
		sessionPrincipal := principal
		if strings.EqualFold(strings.TrimSpace(actorKind), identity.ActorKindOperator) && opts.Agent == "" {
			sessionPrincipal = ""
			principal = ""
		}
		opInfo := opts.Operator
		if opInfo == nil {
			var opErr error
			opInfo, opErr = identity.OperatorFromEnv(env)
			if opErr != nil {
				if dir != nil {
					_ = dir.Close()
				}
				return nil, opErr
			}
		}
		if opInfo == nil {
			var opErr error
			opInfo, opErr = identity.OperatorFromMap(cfg.OperatorMap())
			if opErr != nil {
				if dir != nil {
					_ = dir.Close()
				}
				return nil, opErr
			}
		}
		presence := opts.Presence
		hasPresence := opts.HasPresence || presence != ""
		if presence == "" && env["AGENT_BUS_PRESENCE"] != "" {
			presence = env["AGENT_BUS_PRESENCE"]
			hasPresence = true
		}
		viewingRoom := opts.ViewingRoom
		hasViewingRoom := opts.HasViewingRoom || viewingRoom != ""
		if viewingRoom == "" && env["AGENT_BUS_VIEWING_ROOM"] != "" {
			viewingRoom = env["AGENT_BUS_VIEWING_ROOM"]
			hasViewingRoom = true
		}

		var subscription *identity.Session
		if opts.SessionTransport != nil {
			subscription = opts.SessionTransport.Identity
		}
		sess, err = identity.EnsureIdentity(ctx, identity.EnsureOptions{
			Subscription:    subscription,
			ExistingOnly:    opts.ExistingSession,
			Root:            root,
			CWD:             cwd,
			Principal:       sessionPrincipal,
			Host:            hostVal,
			Session:         sessVal,
			Address:         address,
			Title:           titleVal,
			Rename:          opts.Rename,
			Join:            opts.Join,
			Takeover:        opts.Takeover,
			CollisionPolicy: policy,
			Metadata:        opts.Metadata,
			HasMetadata:     opts.HasMetadata || opts.Metadata != nil,
			ClearMeta:       opts.ClearMeta,
			ActorKind:       actorKind,
			Operator:        opInfo,
			Presence:        presence,
			ViewingRoom:     viewingRoom,
			HasPresence:     hasPresence,
			HasViewingRoom:  hasViewingRoom,
			Registry:        regMap,
			Directory:       dir,
			Now:             func() int64 { return nowFn().UnixMilli() },
		})
		if err != nil {
			cleanupPartial(dir)
			return nil, err
		}
		if address != "" {
			principal = sess.Principal
		}
		if sess.Legacy && sess.Principal != "" {
			endpoint = sess.Principal
		} else if sess.Mailbox != "" {
			endpoint = sess.Mailbox
		} else {
			endpoint = sess.Agent
		}
		if principal == "" {
			principal = endpoint
		}
	}

	if source := opts.SessionTransport; source != nil &&
		(sess == nil || source.Identity == nil || sess.ID != source.Identity.ID || endpoint != source.Endpoint || sess.IsViewer()) {
		cleanupPartial(dir)
		return nil, buserr.New("forbidden", "room session changed")
	}
	st := opts.State
	sink := opts.Sink
	if st == nil || sink == nil {
		mbCfg, _ := cfg.Raw["mailbox"].(map[string]any)
		mbType := "filesystem"
		if mbCfg != nil {
			if t, ok := mbCfg["type"].(string); ok && t != "" {
				mbType = t
			}
		}
		recCfg, _ := cfg.Raw["record"].(map[string]any)
		ticketPat := envelope.MachineLineDefaultKeyPattern
		if recCfg != nil {
			if tp, ok := recCfg["ticket_pattern"].(string); ok && tp != "" {
				ticketPat = tp
			}
		}
		fsFallback := state.NewFileState(filepath.Join(root, "state"), nowFn)
		if mbType == "nats" && mbCfg != nil && !opts.Offline {
			cc := natsutil.ClientConfigFromMap(mbCfg)
			jsClient, jsRel, jErr := pool.Acquire(ctx, cc, env)
			if jErr != nil {
				cleanupPartial(dir)
				return nil, jErr
			}
			releases = append(releases, jsRel)
			mbBase := cc.Bucket
			if mbBase == "" {
				mbBase = natsutil.DefaultMailboxBucket
			}
			buckets := natsutil.MailboxBuckets(mbBase, endpoint)
			provision := cc.Provision && !opts.ReadOnly

			needState := st == nil && !(opts.ReadOnly && endpoint == "")
			needSink := sink == nil
			if st == nil && opts.ReadOnly && endpoint == "" {
				st = fsFallback
			}

			var stateRows *state.NatsKVRows
			var recRows *state.NatsKVRows
			var sErr, rErr error
			if needState && needSink {
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					stateRows, sErr = state.NewNatsKVRows(jsClient, buckets.Mailbox, provision)
				}()
				go func() {
					defer wg.Done()
					recRows, rErr = state.NewNatsKVRows(jsClient, buckets.Records, provision)
				}()
				wg.Wait()
			} else {
				if needState {
					stateRows, sErr = state.NewNatsKVRows(jsClient, buckets.Mailbox, provision)
				}
				if needSink {
					recRows, rErr = state.NewNatsKVRows(jsClient, buckets.Records, provision)
				}
			}

			if needState {
				if sErr != nil {
					if opts.ReadOnly && !opts.ExistingSession && strings.Contains(sErr.Error(), "bucket not found") {
						st = fsFallback
					} else {
						cleanupPartial(dir)
						return nil, sErr
					}
				} else {
					st = state.NewKVState(stateRows, endpoint, fsFallback, nowFn)
				}
			}
			if needSink {
				if rErr != nil {
					if opts.ReadOnly && strings.Contains(rErr.Error(), "bucket not found") {
						sink = state.NewRecordSink(cfg.RecordQueueDir(), ticketPat, nowFn)
					} else {
						cleanupPartial(dir)
						return nil, rErr
					}
				} else {
					sink = state.NewKVRecordSink(recRows, ticketPat, nowFn)
				}
			}
		} else {
			if st == nil {
				st = fsFallback
			}
			if sink == nil {
				sink = state.NewRecordSink(cfg.RecordQueueDir(), ticketPat, nowFn)
			}
		}
	}

	ads := opts.Adapters
	if ads == nil {
		ads = make(map[string]adapters.Adapter)
		adCfgMap, _ := cfg.Raw["adapters"].(map[string]any)
		admins := resolveRoomAdmins(cfg.Raw)
		for name, rawAd := range adCfgMap {
			am, ok := rawAd.(map[string]any)
			if !ok {
				continue
			}
			adapterEndpoint := endpoint
			adapterPrincipal := principal
			if adapterEndpoint == "" && (opts.SkipIdentity || noRegister) {
				adapterEndpoint = "status-probe"
				adapterPrincipal = "status-probe"
			}
			ad, aErr := createAdapter(name, am, adapterDeps{
				Agent:     adapterEndpoint,
				Principal: adapterPrincipal,
				Identity:  sess,
				Root:      root,
				Admins:    admins,
				Env:       env,
				Pool:      pool,
				WireCodec: cfg.WireCodec(),
			})
			if aErr != nil {
				return nil, aErr
			}
			ads[name] = ad
		}
	}

	var protoReg *protocol.Registry
	var protoRT *protocol.Runtime
	if !opts.Offline && (opts.NeedProtocol || opts.Config != nil || cfg.Raw["protocol"] != nil) {
		protoCfg, _ := cfg.Raw["protocol"].(map[string]any)
		var ri protocol.ReceiptIdentity
		if sess != nil {
			ri = sessionReceiptIdentity{sess: sess}
		}
		activeRoutes := cfg.Routes()
		beforeActivate := func(pCtx context.Context, prev, next *protocol.ActivationRecord, staged map[string]any) error {
			names := make([]string, 0, len(ads))
			for name := range ads {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				na, ok := ads[name].(*adapters.NatsAdapter)
				if !ok || na == nil {
					continue
				}
				if !isNatsAdapterActiveForBarrier(name, activeRoutes, prev, next) {
					continue
				}
				if _, bErr := na.ProtocolBarrier(pCtx, prev, next, staged); bErr != nil {
					return bErr
				}
			}
			return nil
		}
		protoReg, err = protocol.OpenRegistry(protocol.RegistryOptions{
			Root:           root,
			ProtoConfig:    protoCfg,
			Env:            env,
			Pool:           pool,
			Identity:       ri,
			BeforeActivate: beforeActivate,
		})
		if err != nil {
			cleanupPartial(dir)
			return nil, err
		}
		sessID := ""
		if sess != nil {
			sessID = sess.Address
		}
		protoRT = protocol.OpenRuntime(protoReg, sessID)
		for _, ad := range ads {
			if na, ok := ad.(*adapters.NatsAdapter); ok {
				rtProto := protoRT
				na.SetProtocolRef(func(pCtx context.Context) (*envelope.ProtocolRef, error) {
					head, pErr := rtProto.ReadyForWork(pCtx)
					if pErr != nil {
						return nil, pErr
					}
					if head == nil {
						return nil, nil
					}
					return &envelope.ProtocolRef{
						ID:       head.Bundle.ID,
						Sequence: head.Sequence,
						Revision: head.Revision,
						Digest:   head.Digest,
					}, nil
				})
				na.SetWireCodecFn(rtProto.ActiveWireCodec)
			}
		}
	}

	verTag := version.SenderTag(env)
	rt := router.New(router.Options{
		RawConfig: cfg.Raw,
		Adapters:  ads,
		Routes:    cfg.Routes(),
		Self:      endpoint,
		State:     st,
		Sink:      sink,
		Identity:  sess,
		Protocol:  protoRT,
		Events:    evBus,
		Version:   verTag,
		Env:       env,
		Now:       nowFn,
	})

	return &Context{
		Config:    cfg,
		Env:       env,
		CWD:       cwd,
		Agent:     principal,
		Principal: principal,
		Endpoint:  endpoint,
		Identity:  sess,
		Directory: dir,
		State:     st,
		Sink:      sink,
		Adapters:  ads,
		Registry:  protoReg,
		Protocol:  protoRT,
		Router:    rt,
		Events:    evBus,
		Pool:      pool,
		Version:   verTag,
		Now:       nowFn,
		releases:  releases,
	}, nil
}

// Close shuts down adapters, state, protocol registry, and NATS pools cleanly.
func (c *Context) Close() error {
	if c == nil {
		return nil
	}
	for _, ad := range c.Adapters {
		if ad != nil {
			_ = ad.Close()
		}
	}
	if c.Protocol != nil {
		_ = c.Protocol.Close()
	} else if c.Registry != nil {
		_ = c.Registry.Close()
	}
	if c.Directory != nil {
		_ = c.Directory.Close()
	}
	if c.State != nil {
		_ = c.State.Close()
	}
	for _, rel := range c.releases {
		if rel != nil {
			rel()
		}
	}
	if c.Pool != nil {
		c.Pool.CloseAll()
	}
	return nil
}

// AddressFor resolves the adapter-native address for an agent ID.
func (c *Context) AddressFor(agent string, ad adapters.Adapter) string {
	reg, _ := c.Config.Raw["registry"].(map[string]any)
	if reg != nil {
		if agMap, _ := reg["agents"].(map[string]any); agMap != nil {
			if ae, _ := agMap[agent].(map[string]any); ae != nil {
				if addrs, _ := ae["addresses"].(map[string]any); addrs != nil && ad != nil {
					if mapped, ok := addrs[ad.Name()].(string); ok && mapped != "" {
						return mapped
					}
				}
			}
		}
	}
	return agent
}

// PrincipalOf maps a session address or alias back to its principal if known, or returns addr.
func (c *Context) PrincipalOf(addr string) string {
	if addr == "" {
		return ""
	}
	if c.Identity != nil {
		if owner := c.Identity.OwnerOf(addr); owner != "" {
			return owner
		}
	}
	return addr
}

type adapterDeps struct {
	Agent     string
	Principal string
	Identity  *identity.Session
	Root      string
	Admins    []string
	Env       map[string]string
	Pool      *natsutil.ConnectionPool
	WireCodec string
}

// AdapterFactory instantiates an Adapter from the fixed type table (local, slack, nats, fake).
func AdapterFactory(cfg *config.Config, env map[string]string, name, adType, agent string) (adapters.Adapter, error) {
	adCfg := map[string]any{"type": adType}
	if cfg != nil {
		if ads, _ := cfg.Raw["adapters"].(map[string]any); ads != nil {
			if raw, _ := ads[name].(map[string]any); raw != nil {
				for k, v := range raw {
					adCfg[k] = v
				}
				if adType != "" {
					adCfg["type"] = adType
				}
			}
		}
	}
	return createAdapter(name, adCfg, adapterDeps{
		Agent:     agent,
		Principal: agent,
		Root:      cfg.Root(),
		Admins:    resolveRoomAdmins(cfg.Raw),
		Env:       env,
		WireCodec: cfg.WireCodec(),
	})
}

func createAdapter(name string, cfg map[string]any, deps adapterDeps) (adapters.Adapter, error) {
	adType, _ := cfg["type"].(string)
	if adType == "" {
		adType = name
	}
	switch adType {
	case "local":
		root, _ := cfg["root"].(string)
		if root == "" {
			root = filepath.Join(deps.Root, "local")
		}
		maxSz, _ := intFromAny(cfg["max_size"])
		return adapters.NewLocalAdapter(adapters.LocalOptions{
			Name:    name,
			Agent:   deps.Agent,
			Root:    root,
			MaxSize: maxSz,
			Admins:  deps.Admins,
		})
	case "slack":
		ch, _ := cfg["channel"].(string)
		apiBase, _ := cfg["api_base"].(string)
		humanTo, _ := cfg["human_to"].(string)
		maxSz, _ := intFromAny(cfg["max_size"])
		return adapters.NewSlackAdapter(adapters.SlackOptions{
			Name:         name,
			Agent:        deps.Agent,
			Channel:      ch,
			APIBase:      apiBase,
			HumanTo:      humanTo,
			MaxSize:      maxSz,
			Users:        strMapFromAny(cfg["users"]),
			DisplayNames: strMapFromAny(cfg["display_names"]),
			Env:          deps.Env,
		}), nil
	case "nats":
		cc := natsutil.ClientConfigFromMap(cfg)
		maxSz, _ := intFromAny(cfg["max_size"])
		pollMS, _ := intFromAny(cfg["poll_ms"])
		enrollDir, _ := cfg["enrollment_credentials_dir"].(string)
		wireCodec := deps.WireCodec
		if adWC, ok := cfg["wire_codec"].(string); ok && strings.TrimSpace(adWC) != "" {
			wireCodec = strings.TrimSpace(adWC)
		}
		return adapters.NewNatsAdapter(adapters.NatsOptions{
			Name:                     name,
			Agent:                    deps.Agent,
			Principal:                deps.Principal,
			Config:                   cc,
			Identity:                 deps.Identity,
			Env:                      deps.Env,
			MaxSize:                  maxSz,
			PollMS:                   pollMS,
			Pool:                     deps.Pool,
			EnrollmentCredentialsDir: enrollDir,
			WireCodec:                wireCodec,
		})
	case "fake":
		return adapters.NewFakeAdapter(adapters.FakeOptions{
			Name:   name,
			Agent:  deps.Agent,
			Admins: deps.Admins,
		}), nil
	default:
		return nil, buserr.New("bad_config", fmt.Sprintf("adapter %q has unknown type %q", name, adType))
	}
}

func resolveRoomAdmins(raw map[string]any) []string {
	rmCfg, _ := raw["rooms"].(map[string]any)
	regCfg, _ := raw["registry"].(map[string]any)
	var roles map[string]any
	if regCfg != nil {
		roles, _ = regCfg["roles"].(map[string]any)
	}
	if rmCfg == nil {
		return nil
	}
	var out []string
	for _, a := range anyToStrings(rmCfg["admins"]) {
		if roles != nil && roles[a] != nil {
			out = append(out, anyToStrings(roles[a])...)
		} else {
			out = append(out, a)
		}
	}
	return out
}

func anyToStrings(v any) []string {
	switch x := v.(type) {
	case string:
		if x != "" {
			return []string{x}
		}
	case []string:
		return slices.Clone(x)
	case []any:
		var out []string
		for _, it := range x {
			if s, ok := it.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func strMapFromAny(v any) map[string]string {
	m, _ := v.(map[string]any)
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}

func intFromAny(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	case json.Number:
		i, err := tv.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

func isTruthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func envFromOS() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func isNatsAdapterActiveForBarrier(name string, cfgRoutes []string, prev, next *protocol.ActivationRecord) bool {
	if len(cfgRoutes) == 0 {
		return true
	}
	if slices.Contains(cfgRoutes, name) {
		return true
	}
	if prev != nil && prev.Bundle != nil && slices.Contains(prev.Bundle.Routes, name) {
		return true
	}
	if next != nil && next.Bundle != nil && slices.Contains(next.Bundle.Routes, name) {
		return true
	}
	return false
}

type sessionReceiptIdentity struct {
	sess *identity.Session
}

func (s sessionReceiptIdentity) Address() string   { return s.sess.Address }
func (s sessionReceiptIdentity) AgentName() string { return s.sess.Principal }
func (s sessionReceiptIdentity) SignProtocolReceipt(data map[string]any) (any, error) {
	return s.sess.SignProtocolReceipt(data)
}
func (s sessionReceiptIdentity) VerifyProtocolReceipt(data map[string]any, proof any) bool {
	return s.sess.VerifyProtocolReceipt(data, proof)
}
