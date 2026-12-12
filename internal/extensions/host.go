package extensions

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/events"
	agentbusv2 "github.com/ryanhelms/agent-bus/internal/gen/agentbus/v2"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/interceptors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/protocol"
	"github.com/ryanhelms/agent-bus/internal/secrets"
	"github.com/ryanhelms/agent-bus/internal/wire"
)

const (
	defaultBatchSize          = 50
	defaultMaxEventsPerTick   = 200
	defaultPollInterval       = 250 * time.Millisecond
	defaultMaxRetries         = 3
	defaultRetryBase          = 100 * time.Millisecond
	defaultCircuitThreshold   = 5
	defaultCircuitCooldown    = 5 * time.Second
	maxReadAheadSpans         = 16
)

// EventSource abstracts reading canonical backbone events and publishing bridged inbound envelopes.
type EventSource interface {
	Name() string
	ReadAfter(ctx context.Context, afterSeq uint64, limit int) ([]BackboneEvent, error)
	Subscribe(ctx context.Context, wake func()) (func(), error)
	Publish(ctx context.Context, env *envelope.Envelope, meta map[string]any) error
	Health(ctx context.Context) (map[string]any, error)
	Close() error
}

// MemoryEventSource implements EventSource in memory for tests and embedded wiring.
type MemoryEventSource struct {
	mu     sync.Mutex
	name   string
	events []BackboneEvent
	subs   map[uint64]func()
	nextID uint64
}

func NewMemoryEventSource(name string) *MemoryEventSource {
	if name == "" {
		name = "memory"
	}
	return &MemoryEventSource{
		name: name,
		subs: make(map[uint64]func()),
	}
}

func (m *MemoryEventSource) Name() string { return m.name }

// Append stores an event, assigns sequential seq+cursor, and wakes subscribers.
func (m *MemoryEventSource) Append(ev BackboneEvent) uint64 {
	m.mu.Lock()
	seq := uint64(len(m.events) + 1)
	ev.Seq = &seq
	ev.Cursor = natsutil.CursorFor(seq)
	if ev.Source == "" {
		ev.Source = m.name
	}
	if ev.TS == "" {
		ev.TS = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	m.events = append(m.events, ev)
	subs := make([]func(), 0, len(m.subs))
	for _, fn := range m.subs {
		subs = append(subs, fn)
	}
	m.mu.Unlock()
	for _, fn := range subs {
		fn()
	}
	return seq
}

func (m *MemoryEventSource) ReadAfter(_ context.Context, afterSeq uint64, limit int) ([]BackboneEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if int(afterSeq) >= len(m.events) {
		return nil, nil
	}
	start := int(afterSeq)
	end := len(m.events)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	out := make([]BackboneEvent, end-start)
	copy(out, m.events[start:end])
	return out, nil
}

func (m *MemoryEventSource) Subscribe(_ context.Context, wake func()) (func(), error) {
	m.mu.Lock()
	m.nextID++
	id := m.nextID
	m.subs[id] = wake
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.subs, id)
		m.mu.Unlock()
	}, nil
}

func (m *MemoryEventSource) Publish(_ context.Context, env *envelope.Envelope, meta map[string]any) error {
	var origin map[string]any
	if om, ok := meta["origin"].(map[string]any); ok {
		origin = om
	}
	m.Append(BackboneEvent{
		Kind:     "post",
		TS:       env.TS,
		Source:   m.name,
		Envelope: env,
		Targets:  []string{env.To},
		Origin:   origin,
	})
	return nil
}

func (m *MemoryEventSource) Health(context.Context) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{"ok": true, "stream": m.name, "last_seq": len(m.events)}, nil
}

func (m *MemoryEventSource) Close() error { return nil }

// NatsEventSourceOptions configures NewNatsEventSource.
type NatsEventSourceOptions struct {
	Name         string
	Config       natsutil.ClientConfig
	Env          map[string]string
	Agent        string
	Principal    string
	Identity     *identity.Session
	PublishHook  func(ctx context.Context, env *envelope.Envelope, meta map[string]any) error
	MaxAdapters  int
}

// NatsEventSource tails the canonical `ABUS_<namespace>` JetStream event stream.
type NatsEventSource struct {
	mu           sync.Mutex
	name         string
	cfg          natsutil.ClientConfig
	env          map[string]string
	agent        string
	principal    string
	identity     *identity.Session
	paths        natsutil.NamespaceSubjects
	publishHook  func(ctx context.Context, env *envelope.Envelope, meta map[string]any) error
	maxAdapters  int
	client       *natsutil.JSClient
	adapters     map[string]*adapters.NatsAdapter
	adapterOrder []string
}

func NewNatsEventSource(opts NatsEventSourceOptions) *NatsEventSource {
	name := opts.Name
	if name == "" {
		name = "nats"
	}
	maxAd := opts.MaxAdapters
	if maxAd <= 0 {
		maxAd = defaultMaxSlackAdapters
	}
	paths, _ := natsutil.Subjects(opts.Config.Namespace)
	return &NatsEventSource{
		name:        name,
		cfg:         opts.Config,
		env:         opts.Env,
		agent:       opts.Agent,
		principal:   opts.Principal,
		identity:    opts.Identity,
		paths:       paths,
		publishHook: opts.PublishHook,
		maxAdapters: maxAd,
		adapters:    make(map[string]*adapters.NatsAdapter),
	}
}

func (n *NatsEventSource) Name() string { return n.name }

func (n *NatsEventSource) connect(ctx context.Context) (*natsutil.JSClient, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.client != nil && !n.client.Conn.IsClosed() {
		return n.client, nil
	}
	cfg := n.cfg
	if cfg.Name == "" {
		cfg.Name = "agent-bus-extension-host"
	}
	c, err := natsutil.OpenJetStream(ctx, cfg, n.env)
	if err != nil {
		return nil, err
	}
	n.client = c
	return c, nil
}

func (n *NatsEventSource) ReadAfter(ctx context.Context, afterSeq uint64, limit int) ([]BackboneEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c, err := n.connect(ctx)
	if err != nil {
		return nil, err
	}
	info, err := c.JS.StreamInfo(n.paths.Stream, nats.Context(ctx))
	if err != nil {
		if stderrors.Is(err, nats.ErrStreamNotFound) {
			return nil, nil
		}
		return nil, err
	}
	lastSeq := info.State.LastSeq
	if lastSeq <= afterSeq || info.State.Msgs == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = defaultBatchSize
	}
	// A checkpoint can predate retained history. Count readable events, not
	// sequence slots, or an entire page of holes looks like the live end.
	first := max(afterSeq+1, info.State.FirstSeq)
	eventsOut := make([]BackboneEvent, 0, min(uint64(limit), info.State.Msgs))
	for seq := first; seq != 0 && seq <= lastSeq && len(eventsOut) < limit; seq++ {
		msg, err := c.JS.GetMsg(n.paths.Stream, seq, nats.Context(ctx))
		if err != nil {
			if stderrors.Is(err, nats.ErrMsgNotFound) {
				continue
			}
			return eventsOut, err
		}
		ev, err := decodeNatsBackboneMsg(seq, msg.Data, msg.Time, n.name)
		if err == nil {
			eventsOut = append(eventsOut, ev)
		}
	}
	return eventsOut, nil
}

func decodeNatsBackboneMsg(seq uint64, data []byte, msgTime time.Time, source string) (BackboneEvent, error) {
	if wire.IsProtobufV2(data) {
		return decodeProtoNatsBackboneMsg(seq, data, msgTime, source)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return BackboneEvent{}, err
	}
	s := seq
	fallbackTS := msgTime.UTC().Format("2006-01-02T15:04:05.000Z")
	ev := BackboneEvent{
		Seq:    &s,
		Cursor: natsutil.CursorFor(seq),
		Kind:   strVal(raw["kind"]),
		Source: source,
		TS:     fallbackTS,
	}
	switch ev.Kind {
	case "post":
		if rawEnv, ok := raw["envelope"]; ok && rawEnv != nil {
			b, _ := json.Marshal(rawEnv)
			var envObj envelope.Envelope
			if json.Unmarshal(b, &envObj) == nil {
				ev.Envelope = &envObj
				if envObj.TS != "" {
					ev.TS = envObj.TS
				}
			}
		}
		ev.Targets = strSliceVal(raw["targets"])
		if om, ok := raw["origin"].(map[string]any); ok {
			ev.Origin = om
		}
		ev.SenderKind = strVal(raw["sender_kind"])
	case "create":
		if rm, ok := raw["room"].(map[string]any); ok {
			ev.Room = rm
			if ct, ok := rm["created_at"].(string); ok && ct != "" {
				ev.TS = ct
			}
		}
	case "update":
		ev.Name = strVal(raw["name"])
		ev.Changes = raw["changes"]
	case "members":
		ev.Name = strVal(raw["name"])
		ev.Changes = raw["changes"]
	case "archive":
		ev.Name = strVal(raw["name"])
		ev.At = strVal(raw["at"])
		if ev.At != "" {
			ev.TS = ev.At
		} else {
			ev.At = fallbackTS
		}
	case "protocol":
		ev.Previous = raw["previous"]
		ev.Ref = raw["ref"]
	case "binding":
		ev.Endpoint = raw["endpoint"]
		ev.Principal = raw["principal"]
	default:
		ev.Data = raw
	}
	return ev, nil
}

func decodeProtoNatsBackboneMsg(seq uint64, data []byte, msgTime time.Time, source string) (BackboneEvent, error) {
	pbEv, err := wire.NewProtobufV2Codec().UnmarshalBackboneEvent(data)
	if err != nil {
		return BackboneEvent{}, err
	}
	if pbEv == nil || pbEv.Body == nil {
		return BackboneEvent{}, buserr.New("bad_event", "protobuf-v2 backbone event missing body")
	}
	s := seq
	if s == 0 && pbEv.Seq > 0 {
		s = pbEv.Seq
	}
	fallbackTS := msgTime.UTC().Format("2006-01-02T15:04:05.000Z")
	ts := pbEv.Ts
	if ts == "" && pbEv.TsUnixNs != 0 {
		ts = time.Unix(0, pbEv.TsUnixNs).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if ts == "" {
		ts = fallbackTS
	}
	src := source
	if src == "" {
		src = pbEv.Source
	}
	cursor := pbEv.Cursor
	if s > 0 {
		cursor = natsutil.CursorFor(s)
	}
	ev := BackboneEvent{
		Seq:    &s,
		Cursor: cursor,
		TS:     ts,
		Source: src,
	}
	switch b := pbEv.Body.(type) {
	case *agentbusv2.BackboneEvent_Post:
		ev.Kind = "post"
		if b.Post != nil {
			if b.Post.Envelope != nil {
				envObj := wire.EnvelopeFromProto(b.Post.Envelope)
				ev.Envelope = envObj
				if envObj.TS != "" {
					ev.TS = envObj.TS
				}
			}
			targets := []string{}
			if len(b.Post.Targets) > 0 {
				targets = slices.Clone(b.Post.Targets)
			}
			ev.Targets = targets
		}
	case *agentbusv2.BackboneEvent_CreateRoom:
		ev.Kind = "create"
		if b.CreateRoom != nil && b.CreateRoom.Room != nil {
			rm := wire.RoomFromProto(b.CreateRoom.Room)
			refs := make([]any, len(rm.Refs))
			for i, r := range rm.Refs {
				refs[i] = r
			}
			var subject any
			if rm.Subject != nil {
				subject = *rm.Subject
			}
			var archivedAt any
			if rm.ArchivedAt != nil {
				archivedAt = *rm.ArchivedAt
			}
			ev.Room = map[string]any{
				"name":        rm.Name,
				"purpose":     rm.Purpose,
				"subject":     subject,
				"private":     rm.Private,
				"owner":       rm.Owner,
				"state":       rm.State,
				"created_at":  rm.CreatedAt,
				"archived_at": archivedAt,
				"refs":        refs,
			}
			if rm.CreatedAt != "" {
				ev.TS = rm.CreatedAt
			}
		}
	case *agentbusv2.BackboneEvent_UpdateRoom:
		ev.Kind = "update"
		changes := map[string]any{}
		if b.UpdateRoom != nil {
			ev.Name = b.UpdateRoom.Name
			if c := b.UpdateRoom.Changes; c != nil {
				if c.Purpose != nil {
					changes["purpose"] = *c.Purpose
				}
				if c.ClearSubject {
					changes["subject"] = nil
				} else if c.Subject != nil {
					changes["subject"] = *c.Subject
				}
				if c.ReplaceRefs || len(c.Refs) > 0 {
					refs := make([]any, len(c.Refs))
					for i, r := range c.Refs {
						refs[i] = r
					}
					changes["refs"] = refs
				}
			}
		}
		ev.Changes = changes
	case *agentbusv2.BackboneEvent_Members:
		ev.Kind = "members"
		pairs := make([]any, 0)
		if b.Members != nil {
			ev.Name = b.Members.Name
			for _, ch := range b.Members.Changes {
				if ch != nil {
					pairs = append(pairs, []any{ch.Address, ch.Status})
				}
			}
		}
		ev.Changes = pairs
	case *agentbusv2.BackboneEvent_ArchiveRoom:
		ev.Kind = "archive"
		if b.ArchiveRoom != nil {
			ev.Name = b.ArchiveRoom.Name
			ev.At = b.ArchiveRoom.At
		}
		if ev.At != "" {
			ev.TS = ev.At
		} else {
			ev.At = ev.TS
		}
	case *agentbusv2.BackboneEvent_ProtocolBarrier:
		ev.Kind = "protocol"
		if b.ProtocolBarrier != nil {
			ev.Previous = b.ProtocolBarrier.Previous
			if b.ProtocolBarrier.Ref != nil {
				ev.Ref = map[string]any{
					"id":       b.ProtocolBarrier.Ref.Id,
					"sequence": b.ProtocolBarrier.Ref.Sequence,
					"revision": b.ProtocolBarrier.Ref.Revision,
					"digest":   b.ProtocolBarrier.Ref.Digest,
				}
			}
		}
	case *agentbusv2.BackboneEvent_Binding:
		ev.Kind = "binding"
		if b.Binding != nil {
			ev.Endpoint = b.Binding.Endpoint
			ev.Principal = b.Binding.Principal
		}
	case *agentbusv2.BackboneEvent_Runtime:
		ev.Kind = "runtime"
		if b.Runtime != nil {
			ev.ID = b.Runtime.Id
			ev.EventType = b.Runtime.EventType
			ev.Tier = b.Runtime.Tier
			if b.Runtime.Actor != "" {
				actor := b.Runtime.Actor
				ev.Actor = &actor
			}
			if b.Runtime.DataJson != "" {
				var dataMap map[string]any
				if json.Unmarshal([]byte(b.Runtime.DataJson), &dataMap) == nil && dataMap != nil {
					ev.Data = dataMap
				}
			}
		}
	default:
		return BackboneEvent{}, buserr.New("bad_event", "unsupported protobuf-v2 backbone event body")
	}
	return ev, nil
}

func (n *NatsEventSource) Subscribe(ctx context.Context, wake func()) (func(), error) {
	c, err := n.connect(ctx)
	if err != nil {
		return nil, err
	}
	sub, err := c.Conn.Subscribe(n.paths.Events, func(_ *nats.Msg) {
		if wake != nil {
			wake()
		}
	})
	if err != nil {
		// Restricted clients without subscribe privilege fall back to polling.
		return func() {}, nil
	}
	_ = c.Conn.FlushTimeout(c.Timeout)
	return func() { _ = sub.Unsubscribe() }, nil
}

func (n *NatsEventSource) adapterFor(from string) (*adapters.NatsAdapter, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ad, ok := n.adapters[from]; ok {
		return ad, nil
	}
	if len(n.adapters) >= n.maxAdapters && len(n.adapterOrder) > 0 {
		oldKey := n.adapterOrder[0]
		n.adapterOrder = n.adapterOrder[1:]
		if old := n.adapters[oldKey]; old != nil {
			delete(n.adapters, oldKey)
			_ = old.Close()
		}
	}
	var sess *identity.Session
	principal := from
	if n.identity != nil && (n.identity.Principal == from || n.identity.Mailbox == from) {
		sess = n.identity
		principal = n.identity.Principal
	} else if n.principal == from {
		principal = n.principal
	}
	ad, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Name:      n.name,
		Agent:     from,
		Principal: principal,
		Identity:  sess,
		Config:    n.cfg,
		Env:       n.env,
	})
	if err != nil {
		return nil, err
	}
	n.adapters[from] = ad
	n.adapterOrder = append(n.adapterOrder, from)
	return ad, nil
}

func (n *NatsEventSource) Publish(ctx context.Context, env *envelope.Envelope, meta map[string]any) error {
	if n.publishHook != nil {
		return n.publishHook(ctx, env, meta)
	}
	from := env.From
	if from == "" {
		from = n.agent
	}
	if from == "" || !envelope.AgentRe.MatchString(from) {
		return buserr.New("no_agent", "cannot bridge inbound envelope without a valid sender")
	}
	ad, err := n.adapterFor(from)
	if err != nil {
		return err
	}
	opts := adapters.SendOptions{}
	if rec, ok := meta["recipients"].([]string); ok {
		opts.Recipients = rec
	}
	if sys, ok := meta["system"].(bool); ok {
		opts.System = sys
	}
	_, err = ad.Send(ctx, env, opts)
	return err
}

func (n *NatsEventSource) Health(ctx context.Context) (map[string]any, error) {
	start := time.Now()
	c, err := n.connect(ctx)
	if err != nil {
		return map[string]any{"ok": false, "ms": time.Since(start).Milliseconds(), "code": "nats_unavailable", "detail": secrets.ScrubText(err.Error())}, nil
	}
	info, err := c.JS.StreamInfo(n.paths.Stream)
	if err != nil {
		if stderrors.Is(err, nats.ErrStreamNotFound) {
			return map[string]any{"ok": true, "ms": time.Since(start).Milliseconds(), "stream": n.paths.Stream, "last_seq": 0, "detail": "stream not yet created"}, nil
		}
		return map[string]any{"ok": false, "ms": time.Since(start).Milliseconds(), "code": "nats_unavailable", "detail": secrets.ScrubText(err.Error())}, nil
	}
	return map[string]any{"ok": true, "ms": time.Since(start).Milliseconds(), "stream": n.paths.Stream, "last_seq": info.State.LastSeq}, nil
}

func (n *NatsEventSource) Close() error {
	n.mu.Lock()
	ads := make([]*adapters.NatsAdapter, 0, len(n.adapters))
	for _, a := range n.adapters {
		ads = append(ads, a)
	}
	n.adapters = map[string]*adapters.NatsAdapter{}
	n.adapterOrder = nil
	c := n.client
	n.client = nil
	n.mu.Unlock()
	for _, a := range ads {
		_ = a.Close()
	}
	if c != nil {
		c.Close()
	}
	return nil
}

// HostOptions configures NewExtensionHost.
type HostOptions struct {
	EventSource         EventSource
	Store               Store
	Identity            *identity.Session
	Protocol            *protocol.Runtime
	Events              *events.BusEventBus
	AttachRuntimeOnStart bool
	PollInterval        time.Duration
	BatchSize           int
	MaxEventsPerTick    int
	MaxRetries          int
	RetryBaseDelay      time.Duration
	CircuitThreshold    int
	CircuitCooldown     time.Duration
	DeadLetterOnExhaust *bool
	Now                 func() time.Time
	OnError             func(fault map[string]any)
}

type hostCircuit struct {
	State               string
	ConsecutiveFailures int
	OpenedAt            *string
	NextProbeAt         time.Time
}

type hostRetry struct {
	HasSeq      bool
	Seq         uint64
	Attempts    int
	NextRetryAt time.Time
}

type hostEntry struct {
	Extension   Extension
	Started     bool
	Healthy     bool
	LastError   map[string]any
	Circuit     hostCircuit
	Retry       hostRetry
	Delivered   int
	Batches     int
	Retried     int
	DeadLetter  int
	Errors      int
	Inbound     int
	InboundErrs int
	SkipPaused  int
	SkipLoop    int
	SkipFilter  int
	SkipCircuit int
	SkipBackoff int
	SkipInLoop  int
	RuntimeEvs  int

	// Only the serialized outbound pump accesses this per-page flag.
	checkpointPage bool
}

// ExtensionHost is the GoF Facade orchestrating backbone tailing, fault isolation,
// pipelines, durable checkpoints, DLQ management, and inbound bridge ingress.
type ExtensionHost struct {
	mu                  sync.Mutex
	pumpMu              sync.Mutex
	eventSource         EventSource
	store               Store
	identity            *identity.Session
	protocol            *protocol.Runtime
	events              *events.BusEventBus
	attachRuntime       bool
	pollInterval        time.Duration
	batchSize           int
	maxEventsPerTick    int
	maxRetries          int
	retryBase           time.Duration
	circuitThreshold    int
	circuitCooldown     time.Duration
	deadLetterOnExhaust bool
	now                 func() time.Time
	onError             func(map[string]any)

	entries          map[string]*hostEntry
	entryOrder       []string
	running          bool
	cancelRun        context.CancelFunc
	unsubSource      func()
	unsubRuntime     func()
	OutboundPipeline *interceptors.Pipeline
	InboundPipeline  *interceptors.Pipeline
}

// NewExtensionHost constructs an ExtensionHost facade.
func NewExtensionHost(opts HostOptions) *ExtensionHost {
	st := opts.Store
	if st == nil {
		st = NewMemoryExtensionStore(opts.Now)
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	bs := opts.BatchSize
	if bs <= 0 {
		bs = defaultBatchSize
	}
	maxTick := opts.MaxEventsPerTick
	if maxTick <= 0 {
		maxTick = defaultMaxEventsPerTick
	}
	maxRet := opts.MaxRetries
	if maxRet == 0 {
		maxRet = defaultMaxRetries
	}
	retBase := opts.RetryBaseDelay
	if retBase <= 0 {
		retBase = defaultRetryBase
	}
	circThresh := opts.CircuitThreshold
	if circThresh <= 0 {
		circThresh = defaultCircuitThreshold
	}
	circCool := opts.CircuitCooldown
	if circCool <= 0 {
		circCool = defaultCircuitCooldown
	}
	dlqExhaust := true
	if opts.DeadLetterOnExhaust != nil {
		dlqExhaust = *opts.DeadLetterOnExhaust
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	h := &ExtensionHost{
		eventSource:         opts.EventSource,
		store:               st,
		identity:            opts.Identity,
		protocol:            opts.Protocol,
		events:              opts.Events,
		attachRuntime:       opts.AttachRuntimeOnStart,
		pollInterval:        poll,
		batchSize:           bs,
		maxEventsPerTick:    maxTick,
		maxRetries:          maxRet,
		retryBase:           retBase,
		circuitThreshold:    circThresh,
		circuitCooldown:     circCool,
		deadLetterOnExhaust: dlqExhaust,
		now:                 nowFn,
		onError:             opts.OnError,
		entries:             make(map[string]*hostEntry),
	}
	h.OutboundPipeline = h.buildOutboundPipeline()
	h.InboundPipeline = h.buildInboundPipeline()
	return h
}

// Register adds a validated extension to the host.
func (h *ExtensionHost) Register(ext Extension) error {
	if err := CheckExtension(ext); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, exists := h.entries[ext.Name()]; exists {
		return buserr.New("bad_extension", fmt.Sprintf("duplicate extension name %q", ext.Name()))
	}
	h.entries[ext.Name()] = &hostEntry{
		Extension: ext,
		Healthy:   true,
		Circuit:   hostCircuit{State: "closed"},
	}
	h.entryOrder = append(h.entryOrder, ext.Name())
	return nil
}

// Start starts all enabled extensions, subscribes to backbone/runtime events, and begins tailing.
func (h *ExtensionHost) Start(ctx context.Context) error {
	h.mu.Lock()
	if h.running {
		h.mu.Unlock()
		return nil
	}
	h.running = true
	runCtx, cancel := context.WithCancel(ctx)
	h.cancelRun = cancel
	order := slices.Clone(h.entryOrder)
	h.mu.Unlock()

	hasEnabled, hasStarted := false, false
	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil || !entry.Extension.Enabled() {
			continue
		}
		hasEnabled = true
		if err := entry.Extension.Start(ctx, h.contextFor(entry)); err != nil {
			h.recordFault(entry, "start", err)
			continue
		}
		hasStarted = true
		h.mu.Lock()
		entry.Started = true
		entry.Healthy = true
		h.mu.Unlock()
		h.emitEvent("extension.started", map[string]any{
			"extension": name,
			"type":      entry.Extension.Type(),
			"mode":      entry.Extension.Mode(),
		})
	}

	// Even a sole failed sink needs the poll and wake worker to retry.
	if !hasEnabled {
		return nil
	}

	// A notification is a hint to reread the durable stream. A single
	// pending wake covers every arrival while the previous tick is busy.
	wakes := make(chan struct{}, 1)
	wake := func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	}
	if h.eventSource != nil {
		if unsub, err := h.eventSource.Subscribe(runCtx, wake); err == nil {
			h.mu.Lock()
			h.unsubSource = unsub
			h.mu.Unlock()
		}
	}
	if h.attachRuntime && h.events != nil {
		h.attachRuntimeEvents()
	}
	tick := func() {
		if h.syncTick(runCtx) {
			wake()
		}
	}
	if hasStarted {
		tick()
	}

	go func() {
		ticker := time.NewTicker(h.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			case <-wakes:
			}
			tick()
		}
	}()
	return nil
}

func (h *ExtensionHost) attachRuntimeEvents() {
	sub := h.events.On("*", func(ev *events.Event) error {
		if ev == nil || ev.Tier != events.TierRuntime {
			return nil
		}
		rawEv := BackboneEvent{
			ID:        ev.ID,
			Kind:      "runtime",
			EventType: ev.Type,
			Tier:      ev.Tier,
			TS:        ev.TS,
			Source:    ev.Source,
			Actor:     ev.Actor,
			Data:      ev.Data,
		}
		prepared := ScrubEvent(rawEv)
		h.mu.Lock()
		order := slices.Clone(h.entryOrder)
		h.mu.Unlock()
		for _, name := range order {
			entry := h.entryByName(name)
			if entry == nil || !entry.Extension.Enabled() {
				continue
			}
			caps := entry.Extension.Capabilities()
			if entry.Extension.Mode() != ModeTap || !caps.Tap {
				continue
			}
			h.mu.Lock()
			started := entry.Started
			circOpen := entry.Circuit.State == "open"
			h.mu.Unlock()
			if !started || circOpen {
				continue
			}
			paused, _ := h.store.IsPaused(context.Background(), name)
			if paused {
				continue
			}
			if _, err := entry.Extension.OnEvent(context.Background(), prepared, h.contextFor(entry)); err != nil {
				h.recordFault(entry, "runtime_tap", err)
			} else {
				h.mu.Lock()
				entry.RuntimeEvs++
				h.mu.Unlock()
			}
		}
		return nil
	})
	h.mu.Lock()
	h.unsubRuntime = sub.Close
	h.mu.Unlock()
}

// SyncOnce executes a coalesced outbound + inbound replication synchronization tick.
func (h *ExtensionHost) SyncOnce(ctx context.Context) error {
	h.syncTick(ctx)
	return ctx.Err()
}

// syncTick reports when another bounded pass can make progress immediately.
func (h *ExtensionHost) syncTick(ctx context.Context) bool {
	h.pumpMu.Lock()
	defer h.pumpMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	h.retryPendingStarts(ctx)
	more := h.pumpOutbound(ctx)
	if ctx.Err() == nil && h.pumpInbound(ctx) > 0 {
		more = h.pumpOutbound(ctx) || more
	}
	return more
}

func (h *ExtensionHost) retryPendingStarts(ctx context.Context) {
	h.mu.Lock()
	order := slices.Clone(h.entryOrder)
	h.mu.Unlock()
	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil || !entry.Extension.Enabled() {
			continue
		}
		h.mu.Lock()
		started := entry.Started
		h.mu.Unlock()
		if started {
			continue
		}
		if err := entry.Extension.Start(ctx, h.contextFor(entry)); err == nil {
			h.mu.Lock()
			entry.Started = true
			entry.Healthy = true
			entry.LastError = nil
			h.mu.Unlock()
			h.emitEvent("extension.started", map[string]any{"extension": name, "recovered": true})
		}
	}
}

type readSpan struct {
	afterSeq uint64
	lastSeq  uint64
	eof      bool
	events   []BackboneEvent
}

func (h *ExtensionHost) pumpOutbound(ctx context.Context) bool {
	if h.eventSource == nil {
		return false
	}
	type todoItem struct {
		entry *hostEntry
		seq   uint64
	}
	now := h.now()
	var eligible []todoItem
	h.mu.Lock()
	order := slices.Clone(h.entryOrder)
	h.mu.Unlock()

	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil || !entry.Extension.Enabled() {
			continue
		}
		h.mu.Lock()
		started := entry.Started
		circState := entry.Circuit.State
		nextProbe := entry.Circuit.NextProbeAt
		nextRetry := entry.Retry.NextRetryAt
		h.mu.Unlock()
		if !started {
			continue
		}
		if paused, _ := h.store.IsPaused(ctx, name); paused {
			continue
		}
		if circState == "open" {
			if !now.Before(nextProbe) {
				h.mu.Lock()
				entry.Circuit.State = "half-open"
				h.mu.Unlock()
			} else {
				h.mu.Lock()
				entry.SkipCircuit++
				h.mu.Unlock()
				continue
			}
		}
		if !nextRetry.IsZero() && now.Before(nextRetry) {
			h.mu.Lock()
			entry.SkipBackoff++
			h.mu.Unlock()
			continue
		}
		cp, err := h.store.GetCheckpoint(ctx, name)
		if err != nil {
			continue
		}
		eligible = append(eligible, todoItem{entry: entry, seq: cp.Seq})
	}
	if len(eligible) == 0 {
		return false
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].seq < eligible[j].seq })

	var spans []readSpan
	readRange := func(afterSeq uint64, limit int) ([]BackboneEvent, bool, error) {
		for _, sp := range spans {
			if sp.afterSeq <= afterSeq && (afterSeq < sp.lastSeq || (afterSeq == sp.lastSeq && sp.eof)) {
				var slice []BackboneEvent
				for _, ev := range sp.events {
					if ev.Seq != nil && *ev.Seq > afterSeq {
						slice = append(slice, ev)
						if len(slice) >= limit {
							break
						}
					}
				}
				if len(slice) == limit || sp.eof {
					return slice, sp.eof && (afterSeq+uint64(len(slice)) >= sp.lastSeq || len(slice) < limit), nil
				}
			}
		}
		evs, err := h.eventSource.ReadAfter(ctx, afterSeq, limit)
		if err != nil {
			return nil, false, err
		}
		lastSeq := afterSeq
		if len(evs) > 0 && evs[len(evs)-1].Seq != nil {
			lastSeq = *evs[len(evs)-1].Seq
		}
		eof := len(evs) < limit
		spans = append(spans, readSpan{afterSeq: afterSeq, lastSeq: lastSeq, eof: eof, events: evs})
		if len(spans) > maxReadAheadSpans {
			spans = spans[1:]
		}
		return evs, eof, nil
	}

	more := false
	for _, item := range eligible {
		entry := item.entry
		cursor := item.seq
		processed := 0
		batchExt, hasBatch := entry.Extension.(BatchExtension)
		for processed < h.maxEventsPerTick {
			if ctx.Err() != nil {
				return false
			}
			limit := min(h.batchSize, h.maxEventsPerTick-processed)
			// Only a file tap that can deduplicate a replay on restart may
			// defer its checkpoint. Keep even custom page sizes bounded.
			tap, isTap := entry.Extension.(*WiretapExtension)
			entry.checkpointPage = isTap && tap.replayableFile()
			if entry.checkpointPage {
				limit = min(limit, defaultBatchSize)
			}
			page, eof, err := readRange(cursor, limit)
			if ctx.Err() != nil {
				return false
			}
			if err != nil {
				if h.onError != nil {
					h.onError(map[string]any{"phase": "backbone_read", "code": buserr.Classify(err).Code, "message": secrets.ScrubText(err.Error())})
				}
				break
			}
			if len(page) == 0 {
				break
			}
			h.mu.Lock()
			circState := entry.Circuit.State
			h.mu.Unlock()
			halted := false
			canBatch := hasBatch && len(page) > 1 && h.batchSize > 1 && circState != "half-open"

			if canBatch {
				type prepPair struct {
					ev   BackboneEvent
					prep BackboneEvent
				}
				var pending []prepPair
				flushBatch := func() bool {
					if len(pending) == 0 {
						return true
					}
					prepList := make([]BackboneEvent, len(pending))
					for i, p := range pending {
						prepList[i] = p.prep
					}
					_, bErr := batchExt.OnBatch(ctx, prepList, h.contextFor(entry))
					if bErr == nil {
						h.resetRecovery(entry)
						last := *pending[len(pending)-1].ev.Seq
						_, _ = h.store.SetCheckpoint(ctx, entry.Extension.Name(), &last, nil)
						h.mu.Lock()
						entry.Delivered += len(pending)
						entry.Batches++
						h.mu.Unlock()
						cursor = last
						pending = nil
						return true
					}
					if h.isPermanent(bErr) {
						// Isolate poison pill item by item
						for _, p := range pending {
							adv, circOpen := h.deliverSingle(ctx, entry, p.ev, p.prep)
							if !adv || circOpen {
								halted = true
								pending = nil
								return false
							}
							cursor = *p.ev.Seq
						}
						pending = nil
						return true
					}
					adv, _ := h.handleOutboundErr(ctx, entry, pending[0].ev, bErr)
					if adv {
						cursor = *pending[0].ev.Seq
					} else {
						halted = true
					}
					pending = nil
					return adv && !halted
				}

				for _, ev := range page {
					if ctx.Err() != nil {
						return false
					}
					if ev.Seq != nil && *ev.Seq <= cursor {
						continue
					}
					processed++
					out := h.runOutboundChain(ctx, entry, ev, true)
					if def, _ := out["deferred"].(bool); def {
						prepEv, _ := out["prepared"].(BackboneEvent)
						pending = append(pending, prepPair{ev: ev, prep: prepEv})
						if len(pending) >= h.batchSize && !flushBatch() {
							break
						}
					} else {
						if !flushBatch() {
							break
						}
						if adv, _ := out["advance"].(bool); adv && ev.Seq != nil {
							seq := *ev.Seq
							_, _ = h.store.SetCheckpoint(ctx, entry.Extension.Name(), &seq, nil)
							cursor = seq
						} else {
							halted = true
							break
						}
					}
				}
				if !halted {
					_ = flushBatch()
				}
			} else {
				pageStart := cursor
				for _, ev := range page {
					if ctx.Err() != nil {
						halted = true
						break
					}
					if ev.Seq != nil && *ev.Seq <= cursor {
						continue
					}
					processed++
					h.mu.Lock()
					wasHalf := entry.Circuit.State == "half-open"
					h.mu.Unlock()
					out := h.runOutboundChain(ctx, entry, ev, false)
					adv, _ := out["advance"].(bool)
					deliv, _ := out["delivered"].(bool)
					reason, _ := out["reason"].(string)
					circOpen, _ := out["circuitOpen"].(bool)
					if adv {
						if !entry.checkpointPage && !deliv && reason != "dead_lettered" && ev.Seq != nil {
							seq := *ev.Seq
							_, _ = h.store.SetCheckpoint(ctx, entry.Extension.Name(), &seq, nil)
						}
						if ev.Seq != nil {
							cursor = *ev.Seq
						}
						h.mu.Lock()
						stillHalf := entry.Circuit.State == "half-open"
						h.mu.Unlock()
						if circOpen {
							halted = true
							break
						}
						if wasHalf && !deliv && stillHalf {
							continue
						}
					} else {
						halted = true
						break
					}
				}
				// The cursor covers only the acknowledged prefix, including
				// filtered events before a pause or delivery failure.
				if entry.checkpointPage && cursor > pageStart {
					if _, err := h.store.SetCheckpoint(ctx, entry.Extension.Name(), &cursor, nil); err != nil {
						h.recordFault(entry, "checkpoint", err)
						break
					}
				}
			}
			if halted || eof || len(page) < limit {
				break
			}
			// Don't wait for a fresh publish or poll after exhausting the
			// budget. Require durable progress to avoid spinning on a failed
			// checkpoint or a worker that has lost its lease.
			if processed >= h.maxEventsPerTick && cursor > item.seq {
				cp, err := h.store.GetCheckpoint(ctx, entry.Extension.Name())
				if err == nil && cp.Seq >= cursor {
					more = true
				}
			}
		}
	}
	return more
}

func (h *ExtensionHost) deliverSingle(ctx context.Context, entry *hostEntry, rawEv, prepared BackboneEvent) (advance bool, circOpen bool) {
	_, err := entry.Extension.OnEvent(ctx, prepared, h.contextFor(entry))
	if err != nil {
		return h.handleOutboundErr(ctx, entry, rawEv, err)
	}
	h.resetRecovery(entry)
	h.mu.Lock()
	entry.Delivered++
	h.mu.Unlock()
	if !entry.checkpointPage && rawEv.Seq != nil {
		seq := *rawEv.Seq
		_, _ = h.store.SetCheckpoint(ctx, entry.Extension.Name(), &seq, nil)
	}
	return true, false
}

func (h *ExtensionHost) handleOutboundErr(ctx context.Context, entry *hostEntry, ev BackboneEvent, err error) (advance bool, circOpen bool) {
	h.recordFault(entry, "outbound", err)
	if h.isPermanent(err) {
		h.deadLetterEvent(ctx, entry, ev, err, "permanent", 1)
		return true, false
	}
	h.mu.Lock()
	if ev.Seq != nil && entry.Retry.HasSeq && entry.Retry.Seq == *ev.Seq {
		entry.Retry.Attempts++
		entry.Retried++
	} else {
		entry.Retry.HasSeq = ev.Seq != nil
		if ev.Seq != nil {
			entry.Retry.Seq = *ev.Seq
		}
		entry.Retry.Attempts = 1
	}
	attempts := entry.Retry.Attempts
	entry.Circuit.ConsecutiveFailures++
	shouldOpen := entry.Circuit.State == "half-open" || entry.Circuit.ConsecutiveFailures >= h.circuitThreshold
	if shouldOpen {
		entry.Circuit.State = "open"
		ts := h.now().UTC().Format("2006-01-02T15:04:05.000Z")
		entry.Circuit.OpenedAt = &ts
		entry.Circuit.NextProbeAt = h.now().Add(h.circuitCooldown)
	}
	failures := entry.Circuit.ConsecutiveFailures
	h.mu.Unlock()

	if shouldOpen {
		h.emitEvent("extension.circuit_open", map[string]any{
			"extension":   entry.Extension.Name(),
			"seq":         ev.Seq,
			"failures":    failures,
			"cooldown_ms": h.circuitCooldown.Milliseconds(),
			"code":        buserr.Classify(err).Code,
		})
	}
	if attempts > h.maxRetries && h.deadLetterOnExhaust {
		h.deadLetterEvent(ctx, entry, ev, err, "retries_exhausted", attempts)
		return true, shouldOpen
	}
	backoff := h.retryBase * time.Duration(1<<uint(min(attempts-1, 6)))
	h.mu.Lock()
	entry.Retry.NextRetryAt = h.now().Add(backoff)
	h.mu.Unlock()
	return false, shouldOpen
}

func (h *ExtensionHost) deadLetterEvent(ctx context.Context, entry *hostEntry, ev BackboneEvent, err error, reason string, attempts int) {
	rec, nErr := NormalizeDeadLetter(entry.Extension.Name(), &ev, err, attempts, "", h.now().UTC().Format("2006-01-02T15:04:05.000Z"))
	if nErr == nil {
		_, _ = h.store.AddDeadLetter(ctx, entry.Extension.Name(), rec)
	}
	h.mu.Lock()
	entry.DeadLetter++
	entry.Retry = hostRetry{}
	h.mu.Unlock()
	h.emitEvent("extension.dead_lettered", map[string]any{
		"extension": entry.Extension.Name(),
		"seq":       ev.Seq,
		"id":        rec.ID,
		"code":      buserr.Classify(err).Code,
		"reason":    reason,
		"attempts":  attempts,
	})
	if !entry.checkpointPage && ev.Seq != nil {
		seq := *ev.Seq
		_, _ = h.store.SetCheckpoint(ctx, entry.Extension.Name(), &seq, nil)
	}
}

func (h *ExtensionHost) resetRecovery(entry *hostEntry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry.Healthy = true
	entry.LastError = nil
	entry.Retry = hostRetry{}
	entry.Circuit = hostCircuit{State: "closed"}
}

func (h *ExtensionHost) recordFault(entry *hostEntry, phase string, err error) {
	msg := secrets.ScrubText(err.Error())
	code := buserr.Classify(err).Code
	if be, ok := buserr.AsBusError(err); ok && be.Code != "" {
		code = be.Code
	}
	ts := h.now().UTC().Format("2006-01-02T15:04:05.000Z")
	h.mu.Lock()
	entry.Healthy = false
	entry.LastError = map[string]any{"phase": phase, "code": code, "message": msg, "at": ts}
	if phase == "inbound" {
		entry.InboundErrs++
	} else {
		entry.Errors++
	}
	h.mu.Unlock()
	if h.onError != nil {
		h.onError(map[string]any{"extension": entry.Extension.Name(), "phase": phase, "code": code, "message": msg})
	}
	h.emitEvent("extension.fault", map[string]any{"extension": entry.Extension.Name(), "phase": phase, "code": code, "message": msg})
}

func (h *ExtensionHost) isPermanent(err error) bool {
	if be, ok := buserr.AsBusError(err); ok {
		switch be.Code {
		case "bad_extension", "invalid_envelope", "bad_config", "secret_detected", "invalid_url", "ssrf_blocked":
			return true
		}
	}
	return !buserr.IsRetryable(err) && buserr.Classify(err).Category == "validation"
}

func (h *ExtensionHost) buildOutboundPipeline() *interceptors.Pipeline {
	return interceptors.NewPipeline("extension-outbound", interceptors.ExtensionOutboundSlots, map[string]interceptors.Handler{
		"core_pause": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			if paused, _ := h.store.IsPaused(ctx, entry.Extension.Name()); paused {
				h.mu.Lock()
				entry.SkipPaused++
				h.mu.Unlock()
				return map[string]any{"delivered": false, "reason": "paused", "advance": false}, nil
			}
			return next()
		},
		"core_gate": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			caps := entry.Extension.Capabilities()
			mode := entry.Extension.Mode()
			ev := st["event"].(BackboneEvent)
			skip := false
			reason := ""
			switch ev.Kind {
			case "protocol", "binding":
				if mode != ModeTap && !caps.Tap {
					skip, reason = true, "tap_only_event"
				}
			case "create", "update", "members", "archive":
				if !caps.Rooms || (mode == ModeTap && !caps.Tap) || (mode != ModeTap && !caps.Replicate) {
					skip, reason = true, "rooms_unsupported"
				}
			case "post":
				if (mode == ModeTap && !caps.Tap) || (mode != ModeTap && !caps.Replicate) {
					skip, reason = true, "direction_mode_gate"
				}
			default:
				if mode != ModeTap && !caps.Tap {
					skip, reason = true, "tap_only_event"
				}
			}
			if skip {
				h.mu.Lock()
				entry.SkipFilter++
				h.mu.Unlock()
				return map[string]any{"delivered": false, "reason": reason, "advance": true}, nil
			}
			return next()
		},
		"core_loop": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			ev := st["event"].(BackboneEvent)
			if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, entry.Extension.Name()) {
				h.mu.Lock()
				entry.SkipLoop++
				h.mu.Unlock()
				return map[string]any{"delivered": false, "reason": "loop", "advance": true}, nil
			}
			return next()
		},
		"core_filter": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			ev := st["event"].(BackboneEvent)
			rooms := entry.Extension.RoomFilters()
			if len(rooms) > 0 {
				if rn, ok := roomNameOf(ev); ok && !matchesGlobList(rooms, rn) {
					h.mu.Lock()
					entry.SkipFilter++
					h.mu.Unlock()
					return map[string]any{"delivered": false, "reason": "room_filtered", "advance": true}, nil
				}
			}
			markersList := entry.Extension.MarkerFilters()
			if len(markersList) > 0 && ev.Kind == "post" && ev.Envelope != nil {
				if !slices.Contains(markersList, strings.ToUpper(ev.Envelope.Marker)) {
					h.mu.Lock()
					entry.SkipFilter++
					h.mu.Unlock()
					return map[string]any{"delivered": false, "reason": "marker_filtered", "advance": true}, nil
				}
			}
			return next()
		},
		"core_scrub": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			ev := st["event"].(BackboneEvent)
			st["prepared"] = ScrubEvent(ev)
			return next()
		},
		"core_deliver": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			prep := st["prepared"].(BackboneEvent)
			if deferDeliv, _ := st["deferDeliver"].(bool); deferDeliv {
				st["result"] = map[string]any{"deferred": true, "prepared": prep}
				return next()
			}
			raw := st["rawEvent"].(BackboneEvent)
			adv, circOpen := h.deliverSingle(ctx, entry, raw, prep)
			deliv := adv && h.isDelivered(entry, raw)
			if errRes := entry.LastError; errRes != nil && !entry.Healthy {
				st["result"] = map[string]any{"delivered": false, "advance": adv, "circuitOpen": circOpen, "reason": "error"}
			} else {
				_ = deliv
				st["result"] = map[string]any{"delivered": true, "advance": adv, "circuitOpen": circOpen}
			}
			return next()
		},
	})
}

func (h *ExtensionHost) isDelivered(entry *hostEntry, _ BackboneEvent) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return entry.Healthy
}

func (h *ExtensionHost) buildInboundPipeline() *interceptors.Pipeline {
	return interceptors.NewPipeline("extension-inbound", interceptors.ExtensionInboundSlots, map[string]interceptors.Handler{
		"core_pause": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			if paused, _ := h.store.IsPaused(ctx, entry.Extension.Name()); paused {
				return map[string]any{"bridged": false, "reason": "paused"}, nil
			}
			return next()
		},
		"core_gate": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			caps := entry.Extension.Capabilities()
			if entry.Extension.Mode() != ModeBridge || !caps.Ingest {
				return map[string]any{"bridged": false, "reason": "direction_mode_gate"}, nil
			}
			return next()
		},
		"core_validate": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			env, _ := st["envelope"].(*envelope.Envelope)
			if env == nil || envelope.Validate(env) != nil {
				return map[string]any{"bridged": false, "reason": "invalid_envelope"}, nil
			}
			return next()
		},
		"core_loop": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			env := st["envelope"].(*envelope.Envelope)
			bbName := ""
			if h.eventSource != nil {
				bbName = h.eventSource.Name()
			}
			if HasVia(env, entry.Extension.Name()) || (bbName != "" && HasVia(env, bbName)) {
				h.mu.Lock()
				entry.SkipInLoop++
				h.mu.Unlock()
				return map[string]any{"bridged": false, "reason": "loop"}, nil
			}
			return next()
		},
		"core_filter": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			env := st["envelope"].(*envelope.Envelope)
			rooms := entry.Extension.RoomFilters()
			if len(rooms) > 0 {
				rm := ""
				if env.Room != nil {
					rm = *env.Room
				}
				if !matchesGlobList(rooms, rm) {
					return map[string]any{"bridged": false, "reason": "room_filtered"}, nil
				}
			}
			ml := entry.Extension.MarkerFilters()
			if len(ml) > 0 && !slices.Contains(ml, strings.ToUpper(env.Marker)) {
				return map[string]any{"bridged": false, "reason": "marker_filtered"}, nil
			}
			if seen, _ := h.store.HasInboundSeen(ctx, entry.Extension.Name(), env.ID); seen {
				return map[string]any{"bridged": false, "reason": "duplicate"}, nil
			}
			return next()
		},
		"core_scrub": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			entry := st["entry"].(*hostEntry)
			env := st["envelope"].(*envelope.Envelope)
			bridged, err := StampVia(ScrubEnvelope(env), entry.Extension.Name())
			if err != nil {
				return nil, err
			}
			if h.protocol != nil {
				bridged, err = h.protocol.Prepare(ctx, bridged)
				if err != nil {
					return nil, err
				}
			}
			if h.identity != nil && (bridged.From == h.identity.Principal || bridged.From == h.identity.Mailbox) {
				bridged, err = h.identity.SignEnvelope(bridged)
				if err != nil {
					return nil, err
				}
			}
			item := st["item"].(InboundItem)
			sk := item.SenderKind
			if sk == "" {
				sk = item.Kind
			}
			if sk != "person" {
				sk = "agent"
			}
			st["bridged"] = bridged
			st["origin"] = map[string]any{"extension": entry.Extension.Name(), "sender_kind": sk}
			return next()
		},
		"core_publish": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			if h.eventSource == nil {
				return nil, buserr.New("bad_extension", "backbone event source missing for inbound publish")
			}
			entry := st["entry"].(*hostEntry)
			bridged := st["bridged"].(*envelope.Envelope)
			origin := st["origin"].(map[string]any)
			item := st["item"].(InboundItem)
			if err := h.eventSource.Publish(ctx, bridged, map[string]any{"extension": entry.Extension.Name(), "raw": item.Raw, "origin": origin}); err != nil {
				return nil, err
			}
			_ = h.store.MarkInboundSeen(ctx, entry.Extension.Name(), bridged.ID)
			h.mu.Lock()
			entry.Inbound++
			h.mu.Unlock()
			st["result"] = map[string]any{"bridged": true, "id": bridged.ID, "origin": origin}
			return next()
		},
	})
}

func (h *ExtensionHost) runOutboundChain(ctx context.Context, entry *hostEntry, rawEv BackboneEvent, deferDeliver bool) map[string]any {
	st := map[string]any{
		"entry":        entry,
		"extension":    entry.Extension.Name(),
		"rawEvent":     rawEv,
		"event":        rawEv,
		"deferDeliver": deferDeliver,
	}
	out, err := h.OutboundPipeline.Execute(ctx, st, func(_ context.Context, cur map[string]any) (map[string]any, error) {
		if r, ok := cur["result"].(map[string]any); ok {
			return r, nil
		}
		return cur, nil
	})
	if err != nil {
		return map[string]any{"delivered": false, "advance": false, "reason": buserr.Classify(err).Code}
	}
	if veto, _ := out["veto"].(bool); veto {
		h.mu.Lock()
		entry.SkipFilter++
		h.mu.Unlock()
		return map[string]any{"delivered": false, "reason": strVal(out["reason"]), "vetoed": true, "advance": true}
	}
	return out
}

func (h *ExtensionHost) runInboundChain(ctx context.Context, entry *hostEntry, item InboundItem) (map[string]any, error) {
	st := map[string]any{
		"entry":     entry,
		"extension": entry.Extension.Name(),
		"item":      item,
		"envelope":  item.Envelope,
	}
	out, err := h.InboundPipeline.Execute(ctx, st, func(_ context.Context, cur map[string]any) (map[string]any, error) {
		if r, ok := cur["result"].(map[string]any); ok {
			return r, nil
		}
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	if veto, _ := out["veto"].(bool); veto {
		return map[string]any{"bridged": false, "reason": strVal(out["reason"]), "vetoed": true}, nil
	}
	return out, nil
}

func (h *ExtensionHost) pumpInbound(ctx context.Context) int {
	bridged := 0
	now := h.now()
	h.mu.Lock()
	order := slices.Clone(h.entryOrder)
	h.mu.Unlock()

	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil || !entry.Extension.Enabled() {
			continue
		}
		h.mu.Lock()
		started := entry.Started
		circOpen := entry.Circuit.State == "open" && now.Before(entry.Circuit.NextProbeAt)
		h.mu.Unlock()
		caps := entry.Extension.Capabilities()
		if !started || entry.Extension.Mode() != ModeBridge || !caps.Ingest || circOpen {
			continue
		}
		if paused, _ := h.store.IsPaused(ctx, name); paused {
			continue
		}
		polled, err := entry.Extension.PollInbound(ctx, h.contextFor(entry))
		if err != nil {
			h.recordFault(entry, "inbound", err)
			continue
		}
		if polled == nil || len(polled.Items) == 0 {
			if polled != nil && len(polled.Cursors) > 0 {
				_, _ = h.store.SetCheckpoint(ctx, name, nil, polled.Cursors)
			}
			continue
		}
		var ackedItems []InboundItem
		allSucceeded := true
		for _, item := range polled.Items {
			res, rErr := h.runInboundChain(ctx, entry, item)
			if rErr != nil {
				allSucceeded = false
				h.recordFault(entry, "inbound", rErr)
				_ = entry.Extension.NackInbound(ctx, item, rErr, h.contextFor(entry))
				continue
			}
			if okBr, _ := res["bridged"].(bool); okBr {
				bridged++
				ackedItems = append(ackedItems, item)
				if item.CursorKey != "" && item.Cursor != "" {
					_, _ = h.store.SetCheckpoint(ctx, name, nil, map[string]string{item.CursorKey: item.Cursor})
				}
			} else if reason, _ := res["reason"].(string); reason == "invalid_envelope" || res["vetoed"] == true {
				_ = entry.Extension.NackInbound(ctx, item, buserr.New("invalid_envelope", reason), h.contextFor(entry))
			}
		}
		if len(ackedItems) > 0 {
			_ = entry.Extension.AckInbound(ctx, ackedItems, h.contextFor(entry))
		}
		if allSucceeded {
			if len(polled.Cursors) > 0 {
				_, _ = h.store.SetCheckpoint(ctx, name, nil, polled.Cursors)
			} else if polled.CursorKey != "" && polled.Cursor != "" {
				_, _ = h.store.SetCheckpoint(ctx, name, nil, map[string]string{polled.CursorKey: polled.Cursor})
			}
		}
	}
	return bridged
}

// Pause sets the pause kill switch for an extension (or ALL).
func (h *ExtensionHost) Pause(ctx context.Context, name string) (map[string]any, error) {
	if name != "ALL" && h.entryByName(name) == nil {
		return nil, buserr.New("not_found", fmt.Sprintf("unknown extension %q", name))
	}
	if err := h.store.SetPaused(ctx, name, true); err != nil {
		return nil, err
	}
	h.emitEvent("control.paused", map[string]any{"target": name, "scope": "extension"})
	return map[string]any{"name": name, "paused": true}, nil
}

// Resume clears the pause kill switch for an extension (or ALL).
func (h *ExtensionHost) Resume(ctx context.Context, name string) (map[string]any, error) {
	if name != "ALL" && h.entryByName(name) == nil {
		return nil, buserr.New("not_found", fmt.Sprintf("unknown extension %q", name))
	}
	if err := h.store.SetPaused(ctx, name, false); err != nil {
		return nil, err
	}
	h.mu.Lock()
	if e := h.entries[name]; e != nil {
		e.Retry.NextRetryAt = time.Time{}
	}
	h.mu.Unlock()
	h.emitEvent("control.resumed", map[string]any{"target": name, "scope": "extension"})
	return map[string]any{"name": name, "paused": false}, nil
}

// ReplayDeadLetters re-attempts delivery of failed events from extension DLQ.
func (h *ExtensionHost) ReplayDeadLetters(ctx context.Context, name, id string, limit int) (map[string]any, error) {
	entry := h.entryByName(name)
	if entry == nil {
		return nil, buserr.New("not_found", fmt.Sprintf("unknown extension %q", name))
	}
	all, err := h.store.ListDeadLetters(ctx, name, 0)
	if err != nil {
		return nil, err
	}
	var targets []DeadLetterRecord
	if id != "" {
		for _, r := range all {
			if MatchesDeadLetterKey(r, id) {
				targets = append(targets, r)
			}
		}
		if len(targets) == 0 {
			return nil, buserr.New("not_found", fmt.Sprintf("no dead-letter entry for %q matching %q", name, id))
		}
	} else {
		targets = all
	}
	if limit > 0 && len(targets) > limit {
		targets = targets[:limit]
	}
	replayed, failed := 0, 0
	var items []map[string]any
	for _, rec := range targets {
		if rec.Event == nil {
			continue
		}
		prep := ScrubEvent(*rec.Event)
		if _, err := entry.Extension.OnEvent(ctx, prep, h.contextFor(entry)); err != nil {
			h.recordFault(entry, "dlq_replay", err)
			updated, _ := NormalizeDeadLetter(name, rec.Event, err, rec.Attempts+1, rec.ID, h.now().UTC().Format("2006-01-02T15:04:05.000Z"))
			_, _ = h.store.AddDeadLetter(ctx, name, updated)
			failed++
			items = append(items, map[string]any{"id": rec.ID, "seq": rec.Seq, "ok": false, "code": buserr.Classify(err).Code})
			continue
		}
		_, _ = h.store.RemoveDeadLetter(ctx, name, rec.ID)
		h.resetRecovery(entry)
		h.mu.Lock()
		entry.Delivered++
		h.mu.Unlock()
		replayed++
		items = append(items, map[string]any{"id": rec.ID, "seq": rec.Seq, "ok": true})
	}
	return map[string]any{"extension": name, "replayed": replayed, "failed": failed, "items": items}, nil
}

// Status returns per-extension runtime stats, checkpoints, circuit state, and DLQ counts.
func (h *ExtensionHost) Status(ctx context.Context) (map[string]any, error) {
	h.mu.Lock()
	order := slices.Clone(h.entryOrder)
	running := h.running
	h.mu.Unlock()
	bbName := ""
	if h.eventSource != nil {
		bbName = h.eventSource.Name()
	}
	extStatus := make(map[string]any, len(order))
	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil {
			continue
		}
		cp, _ := h.store.GetCheckpoint(ctx, name)
		paused, _ := h.store.IsPaused(ctx, name)
		dlq, _ := h.store.ListDeadLetters(ctx, name, 0)
		h.mu.Lock()
		healthy := entry.Healthy
		circ := entry.Circuit
		lastErr := entry.LastError
		stats := map[string]int{
			"delivered":            entry.Delivered,
			"batches":              entry.Batches,
			"retried":              entry.Retried,
			"dead_lettered":        entry.DeadLetter,
			"errors":               entry.Errors,
			"bridged_inbound":      entry.Inbound,
			"inbound_errors":       entry.InboundErrs,
			"skipped_paused":       entry.SkipPaused,
			"skipped_loop":         entry.SkipLoop,
			"skipped_filter":       entry.SkipFilter,
			"skipped_circuit":      entry.SkipCircuit,
			"skipped_backoff":      entry.SkipBackoff,
			"inbound_skipped_loop": entry.SkipInLoop,
			"runtime_events":       entry.RuntimeEvs,
		}
		h.mu.Unlock()
		status := map[string]any{
			"type":         entry.Extension.Type(),
			"mode":         entry.Extension.Mode(),
			"enabled":      entry.Extension.Enabled(),
			"paused":       paused,
			"healthy":      healthy,
			"capabilities": entry.Extension.Capabilities(),
			"rooms":        entry.Extension.RoomFilters(),
			"markers":      entry.Extension.MarkerFilters(),
			"checkpoint":   cp,
			"circuit": map[string]any{
				"state":                circ.State,
				"consecutive_failures": circ.ConsecutiveFailures,
				"opened_at":            circ.OpenedAt,
			},
			"dlq_count":  len(dlq),
			"stats":      stats,
			"last_error": lastErr,
		}
		if sub, ok := entry.Extension.(*SubprocessExtension); ok && sub.projection != "" {
			status["projection"] = string(sub.projection)
		}
		extStatus[name] = secrets.RedactDeep(status)
	}
	return map[string]any{
		"running":    running,
		"backbone":   bbName,
		"extensions": extStatus,
	}, nil
}

// Health probes the backbone source and every enabled, non-paused extension.
func (h *ExtensionHost) Health(ctx context.Context) (map[string]any, error) {
	backbone := map[string]any{"ok": true}
	if h.eventSource != nil {
		if bh, err := h.eventSource.Health(ctx); err != nil {
			backbone = map[string]any{"ok": false, "code": buserr.Classify(err).Code, "detail": secrets.ScrubText(err.Error())}
		} else {
			backbone = bh
		}
	}
	allOK, _ := backbone["ok"].(bool)
	h.mu.Lock()
	order := slices.Clone(h.entryOrder)
	h.mu.Unlock()
	exts := make(map[string]any, len(order))
	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil {
			continue
		}
		paused, _ := h.store.IsPaused(ctx, name)
		dlq, _ := h.store.ListDeadLetters(ctx, name, 0)
		if !entry.Extension.Enabled() || paused {
			reason := "disabled"
			if paused {
				reason = "paused"
			}
			exts[name] = map[string]any{"ok": true, "skipped": true, "reason": reason, "dlq_count": len(dlq)}
			continue
		}
		h.mu.Lock()
		running := h.running
		started := entry.Started
		h.mu.Unlock()
		ephemeralProbe := !running && !started && entry.Extension.Type() == "subprocess"
		if ephemeralProbe {
			if err := entry.Extension.Start(ctx, h.contextFor(entry)); err != nil {
				allOK = false
				exts[name] = map[string]any{
					"ok":           false,
					"mode":         entry.Extension.Mode(),
					"capabilities": entry.Extension.Capabilities(),
					"code":         buserr.Classify(err).Code,
					"detail":       secrets.ScrubText(err.Error()),
					"circuit":      entry.Circuit.State,
					"dlq_count":    len(dlq),
				}
				continue
			}
		}
		res, err := entry.Extension.Health(ctx)
		if ephemeralProbe {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = entry.Extension.Stop(stopCtx)
			stopCancel()
		}
		if err != nil {
			allOK = false
			exts[name] = map[string]any{"ok": false, "code": buserr.Classify(err).Code, "detail": secrets.ScrubText(err.Error()), "dlq_count": len(dlq)}
			continue
		}
		h.mu.Lock()
		healthy := entry.Healthy
		circState := entry.Circuit.State
		h.mu.Unlock()
		okFlag := res["ok"] != false && healthy && circState != "open"
		if !okFlag {
			allOK = false
		}
		res["ok"] = okFlag
		res["circuit"] = circState
		res["dlq_count"] = len(dlq)
		exts[name] = secrets.RedactDeep(res)
	}
	return map[string]any{"ok": allOK, "backbone": secrets.RedactDeep(backbone), "extensions": exts}, nil
}

// Stop stops tailing and shuts down all registered extensions cleanly.
func (h *ExtensionHost) Stop(ctx context.Context) error {
	h.mu.Lock()
	h.running = false
	if h.cancelRun != nil {
		h.cancelRun()
		h.cancelRun = nil
	}
	if h.unsubSource != nil {
		h.unsubSource()
		h.unsubSource = nil
	}
	if h.unsubRuntime != nil {
		h.unsubRuntime()
		h.unsubRuntime = nil
	}
	order := slices.Clone(h.entryOrder)
	h.mu.Unlock()
	h.pumpMu.Lock()
	h.pumpMu.Unlock()

	for _, name := range order {
		entry := h.entryByName(name)
		if entry == nil {
			continue
		}
		h.mu.Lock()
		entry.Started = false
		h.mu.Unlock()
		_ = entry.Extension.Stop(ctx)
	}
	return nil
}

// Close stops the host and closes backing store and eventSource.
func (h *ExtensionHost) Close(ctx context.Context) error {
	_ = h.Stop(ctx)
	if h.eventSource != nil {
		_ = h.eventSource.Close()
	}
	if h.store != nil {
		_ = h.store.Close()
	}
	return nil
}

func (h *ExtensionHost) entryByName(name string) *hostEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.entries[name]
}

// Names returns a copy of all registered extension names in deterministic registration order.
func (h *ExtensionHost) Names() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.entryOrder)
}

// StartSummary returns the names of extensions that actually started cleanly alongside
// any extensions that failed during Start (secret-scrubbed error messages).
func (h *ExtensionHost) StartSummary() (started []string, failed map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, name := range h.entryOrder {
		entry := h.entries[name]
		if entry == nil || !entry.Extension.Enabled() {
			continue
		}
		if entry.Started {
			started = append(started, name)
			continue
		}
		if entry.LastError != nil {
			if failed == nil {
				failed = map[string]string{}
			}
			msg := strings.TrimSpace(strVal(entry.LastError["message"]))
			if msg == "" {
				msg = strings.TrimSpace(strVal(entry.LastError["code"]))
			}
			if msg == "" {
				msg = "failed to start"
			}
			failed[name] = secrets.ScrubText(msg)
		}
	}
	return started, failed
}

func (h *ExtensionHost) contextFor(entry *hostEntry) ExtensionContext {
	bb := ""
	if h.eventSource != nil {
		bb = h.eventSource.Name()
	}
	name := entry.Extension.Name()
	return ExtensionContext{
		Extension: name,
		Backbone:  bb,
		GetCursor: func(key string) (string, error) {
			cp, err := h.store.GetCheckpoint(context.Background(), name)
			if err != nil {
				return "", err
			}
			return cp.Cursors[key], nil
		},
		SetCursor: func(key, cursor string) error {
			_, err := h.store.SetCheckpoint(context.Background(), name, nil, map[string]string{key: cursor})
			return err
		},
		EmitInbound: func(item InboundItem) (map[string]any, error) {
			h.mu.Lock()
			okRun := h.running && entry.Started && entry.Extension.Enabled()
			h.mu.Unlock()
			if !okRun {
				return map[string]any{"bridged": false, "reason": "stopped"}, nil
			}
			extCtx := ExtensionContext{Extension: name, Backbone: bb}
			res, err := h.runInboundChain(context.Background(), entry, item)
			if err != nil {
				h.recordFault(entry, "inbound", err)
				_ = entry.Extension.NackInbound(context.Background(), item, err, extCtx)
				return nil, err
			}
			if okBr, _ := res["bridged"].(bool); okBr {
				if item.CursorKey != "" && item.Cursor != "" {
					_, _ = h.store.SetCheckpoint(context.Background(), name, nil, map[string]string{item.CursorKey: item.Cursor})
				}
				_ = entry.Extension.AckInbound(context.Background(), []InboundItem{item}, extCtx)
			}
			return res, nil
		},
	}
}

func (h *ExtensionHost) emitEvent(evType string, data map[string]any) {
	if h.events == nil {
		return
	}
	_, _ = h.events.Emit(events.CreateInput{
		Type:   evType,
		Source: "extension-host",
		TS:     h.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Data:   data,
	})
}
