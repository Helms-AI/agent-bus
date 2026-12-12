package extensions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/markers"
	"github.com/ryanhelms/agent-bus/internal/secrets"
)

const defaultMaxSlackAdapters = 64

// SlackOptions configures NewSlackExtension.
type SlackOptions struct {
	Name           string
	Mode           string
	Agent          string
	Admins         []string
	Rooms          []string
	Markers        []string
	Enabled        *bool
	Channel        string
	Users          map[string]string
	DisplayNames   map[string]string
	HumanTo        string
	MaxSize        int
	APIBase        string
	WatchAgents    []string
	MaxAdapters    int
	Env            map[string]string
	Adapter        adapters.Adapter
	AdapterFactory func(address string) (adapters.Adapter, error)
}

// SlackExtension bridges or replicates canonical NATS backbone events via SlackAdapter.
type SlackExtension struct {
	mu              sync.Mutex
	name            string
	mode            string
	enabled         bool
	rooms           []string
	markers         []string
	agent           string
	admins          []string
	watchAgents     []string
	maxAdapters     int
	injectedAdapter adapters.Adapter
	factory         func(address string) (adapters.Adapter, error)
	adaptersByAddr  map[string]adapters.Adapter
	cursors         map[string]string
	pendingCursors  map[string]string
	seenOutbound    map[string]struct{}
	seenOrder       []string
}

// NewSlackExtension creates a configured SlackExtension (`replicate` or `bridge`).
func NewSlackExtension(opts SlackOptions) (*SlackExtension, error) {
	name := opts.Name
	if name == "" {
		name = "slack"
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeReplicate
	}
	if mode != ModeReplicate && mode != ModeBridge {
		return nil, buserr.New("bad_config", fmt.Sprintf("slack extension %q only supports mode replicate or bridge", name))
	}
	maxAd := opts.MaxAdapters
	if maxAd == 0 {
		maxAd = defaultMaxSlackAdapters
	}
	if maxAd < 1 {
		return nil, buserr.New("bad_config", fmt.Sprintf("slack extension %q maxAdapters must be positive", name))
	}
	enabled := true
	if opts.Enabled != nil {
		enabled = *opts.Enabled
	}
	agent := opts.Agent
	if agent == "" && opts.Adapter != nil {
		agent = opts.Adapter.Agent()
	}
	if agent == "" {
		agent = opts.HumanTo
	}
	if agent == "" && len(opts.Admins) > 0 {
		agent = opts.Admins[0]
	}
	if agent == "" {
		agent = "slack-bridge"
	}
	var watch []string
	if len(opts.WatchAgents) > 0 {
		for _, a := range opts.WatchAgents {
			if a != "" && !slices.Contains(watch, a) {
				watch = append(watch, a)
			}
		}
	} else {
		if opts.Agent != "" {
			watch = append(watch, opts.Agent)
		} else if opts.Adapter != nil && opts.Adapter.Agent() != "" {
			watch = append(watch, opts.Adapter.Agent())
		}
		if opts.HumanTo != "" && !slices.Contains(watch, opts.HumanTo) {
			watch = append(watch, opts.HumanTo)
		}
	}
	upperMarkers := make([]string, len(opts.Markers))
	for i, m := range opts.Markers {
		upperMarkers[i] = strings.ToUpper(m)
	}
	factory := opts.AdapterFactory
	if factory == nil {
		slackBaseOpts := adapters.SlackOptions{
			Name:         name,
			Channel:      opts.Channel,
			APIBase:      opts.APIBase,
			Users:        opts.Users,
			DisplayNames: opts.DisplayNames,
			HumanTo:      opts.HumanTo,
			MaxSize:      opts.MaxSize,
			Env:          opts.Env,
		}
		factory = func(addr string) (adapters.Adapter, error) {
			co := slackBaseOpts
			co.Agent = addr
			return adapters.NewSlackAdapter(co), nil
		}
	}
	s := &SlackExtension{
		name:            name,
		mode:            mode,
		enabled:         enabled,
		rooms:           slices.Clone(opts.Rooms),
		markers:         upperMarkers,
		agent:           agent,
		admins:          slices.Clone(opts.Admins),
		watchAgents:     watch,
		maxAdapters:     maxAd,
		injectedAdapter: opts.Adapter,
		factory:         factory,
		adaptersByAddr:  make(map[string]adapters.Adapter),
		cursors:         make(map[string]string),
		pendingCursors:  make(map[string]string),
		seenOutbound:    make(map[string]struct{}),
	}
	if err := CheckExtension(s); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SlackExtension) Name() string          { return s.name }
func (s *SlackExtension) Type() string          { return "slack" }
func (s *SlackExtension) Mode() string          { return s.mode }
func (s *SlackExtension) Enabled() bool         { return s.enabled }
func (s *SlackExtension) RoomFilters() []string { return s.rooms }
func (s *SlackExtension) MarkerFilters() []string {
	return s.markers
}
func (s *SlackExtension) Capabilities() Capabilities {
	return Capabilities{
		Replicate: true,
		Ingest:    s.mode == ModeBridge,
		Rooms:     true,
		Tap:       false,
		UIEnhance: false,
	}
}

func (s *SlackExtension) adapterFor(addr string) (adapters.Adapter, error) {
	if s.injectedAdapter != nil && (addr == "" || addr == s.injectedAdapter.Agent()) {
		return s.injectedAdapter, nil
	}
	target := addr
	if target == "" {
		target = s.agent
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ad, ok := s.adaptersByAddr[target]; ok {
		return ad, nil
	}
	if len(s.adaptersByAddr) >= s.maxAdapters {
		for k, old := range s.adaptersByAddr {
			delete(s.adaptersByAddr, k)
			_ = old.Close()
			break
		}
	}
	ad, err := s.factory(target)
	if err != nil {
		return nil, err
	}
	s.adaptersByAddr[target] = ad
	return ad, nil
}

func (s *SlackExtension) rememberOutbound(key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seenOutbound[key]; ok {
		return
	}
	s.seenOutbound[key] = struct{}{}
	s.seenOrder = append(s.seenOrder, key)
	for len(s.seenOrder) > 4096 {
		old := s.seenOrder[0]
		s.seenOrder = s.seenOrder[1:]
		delete(s.seenOutbound, old)
	}
}

func (s *SlackExtension) isSeenOutbound(key string) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seenOutbound[key]
	return ok
}

func (s *SlackExtension) Start(context.Context, ExtensionContext) error { return nil }

func (s *SlackExtension) OnEvent(ctx context.Context, ev BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	if ev.Kind == "" {
		return nil, buserr.New("bad_extension", "slack extension event must have a kind")
	}
	key := eventDedupeKey(ev)
	if s.isSeenOutbound(key) {
		return map[string]any{"skipped": true, "duplicate": true}, nil
	}
	switch ev.Kind {
	case "post":
		if ev.Envelope == nil {
			return nil, buserr.New("invalid_envelope", "post event missing envelope")
		}
		if ev.Envelope.Room != nil && !ev.Envelope.IsBroadcast() && (ev.Envelope.ReplyTo != nil || !markers.Contains(markers.ControlMarkers, ev.Envelope.Marker)) {
			s.rememberOutbound(key)
			return map[string]any{"skipped": true, "reason": "private"}, nil
		}
		if HasVia(ev.Envelope, s.name) {
			s.rememberOutbound(key)
			return map[string]any{"skipped": true, "reason": "loop"}, nil
		}
		outbound, err := StampVia(ScrubEnvelope(ev.Envelope), s.name)
		if err != nil {
			return nil, err
		}
		ad, err := s.adapterFor(outbound.From)
		if err != nil {
			return nil, err
		}
		rcp, err := ad.Send(ctx, outbound, adapters.SendOptions{
			Recipients: ev.Targets,
			System:     markers.Contains(markers.ControlMarkers, outbound.Marker),
		})
		if err != nil {
			return nil, err
		}
		s.rememberOutbound(key)
		return map[string]any{"replicated": true, "kind": "post", "receipt": rcp}, nil
	case "create":
		if ev.Room == nil {
			break
		}
		owner, _ := ev.Room["owner"].(string)
		if owner == "" {
			owner = s.agent
		}
		ad, err := s.adapterFor(owner)
		if err != nil {
			return nil, err
		}
		rc, ok := ad.(adapters.RoomCapable)
		if !ok {
			return map[string]any{"skipped": true, "reason": "rooms_unsupported"}, nil
		}
		name, _ := ev.Room["name"].(string)
		purpose, _ := ev.Room["purpose"].(string)
		priv, _ := ev.Room["private"].(bool)
		var subPtr *string
		if subStr, ok := ev.Room["subject"].(string); ok && subStr != "" {
			sc := secrets.ScrubText(subStr)
			subPtr = &sc
		}
		var refs []string
		if rawRefs, ok := ev.Room["refs"].([]any); ok {
			for _, rr := range rawRefs {
				if rs, ok := rr.(string); ok {
					refs = append(refs, secrets.ScrubText(rs))
				}
			}
		}
		res, err := rc.CreateRoom(ctx, adapters.CreateRoomInput{
			Name:    name,
			Purpose: secrets.ScrubText(purpose),
			Subject: subPtr,
			Private: priv,
			Refs:    refs,
		})
		if err != nil {
			return nil, err
		}
		s.rememberOutbound(key)
		return map[string]any{"replicated": true, "kind": "create", "room": res.Room, "created": res.Created}, nil
	case "update":
		actor := s.agent
		if len(s.admins) > 0 {
			actor = s.admins[0]
		}
		ad, err := s.adapterFor(actor)
		if err != nil {
			return nil, err
		}
		rc, ok := ad.(adapters.RoomCapable)
		if !ok {
			return map[string]any{"skipped": true, "reason": "rooms_unsupported"}, nil
		}
		ch, _ := ev.Changes.(map[string]any)
		in := adapters.UpdateRoomInput{Name: ev.Name}
		if p, ok := ch["purpose"].(string); ok {
			sc := secrets.ScrubText(p)
			in.Purpose = &sc
		}
		if sb, ok := ch["subject"].(string); ok {
			sc := secrets.ScrubText(sb)
			in.Subject = &sc
		}
		if rr, ok := ch["refs"].([]any); ok {
			for _, item := range rr {
				if rs, ok := item.(string); ok {
					in.Refs = append(in.Refs, secrets.ScrubText(rs))
				}
			}
		}
		room, err := rc.UpdateRoom(ctx, in)
		if err != nil {
			return nil, err
		}
		s.rememberOutbound(key)
		return map[string]any{"replicated": true, "kind": "update", "room": room}, nil
	case "members":
		rows, _ := ev.Changes.([]any)
		for _, rawRow := range rows {
			pair, ok := rawRow.([]any)
			if !ok || len(pair) < 2 {
				continue
			}
			addr, _ := pair[0].(string)
			status, _ := pair[1].(string)
			ad, err := s.adapterFor(addr)
			if err != nil {
				continue
			}
			rc, ok := ad.(adapters.RoomCapable)
			if !ok {
				continue
			}
			switch status {
			case "invited":
				defAd, _ := s.adapterFor(s.agent)
				if defRC, ok := defAd.(adapters.RoomCapable); ok {
					_, _ = defRC.Invite(ctx, ev.Name, []string{addr})
				}
			case "member":
				_, _ = rc.Join(ctx, ev.Name)
			case "left":
				_, _ = rc.Leave(ctx, ev.Name)
			}
		}
		s.rememberOutbound(key)
		return map[string]any{"replicated": true, "kind": "members", "room": ev.Name}, nil
	case "archive":
		actor := s.agent
		if len(s.admins) > 0 {
			actor = s.admins[0]
		}
		ad, err := s.adapterFor(actor)
		if err != nil {
			return nil, err
		}
		if rc, ok := ad.(adapters.RoomCapable); ok {
			if _, err := rc.ArchiveRoom(ctx, ev.Name); err != nil {
				return nil, err
			}
		}
		s.rememberOutbound(key)
		return map[string]any{"replicated": true, "kind": "archive", "room": ev.Name}, nil
	}
	s.rememberOutbound(key)
	return map[string]any{"skipped": true, "reason": "tap_only_event"}, nil
}

func (s *SlackExtension) PollInbound(ctx context.Context, extCtx ExtensionContext) (*InboundPollResult, error) {
	if s.mode != ModeBridge {
		return &InboundPollResult{}, nil
	}
	addrs := s.watchAgents
	if len(addrs) == 0 {
		addrs = []string{s.agent}
	}
	var items []InboundItem
	seenIDs := map[string]struct{}{}
	nextCursors := map[string]string{}

	for _, addr := range addrs {
		ad, err := s.adapterFor(addr)
		if err != nil {
			return nil, err
		}
		cursorKey := "slack:" + addr
		cursor := ""
		if extCtx.GetCursor != nil {
			cursor, _ = extCtx.GetCursor(cursorKey)
		} else {
			s.mu.Lock()
			cursor = s.cursors[cursorKey]
			s.mu.Unlock()
		}
		hist, err := ad.History(ctx, adapters.HistoryFilter{
			Address: addr,
			Box:     "inbox",
			Since:   cursor,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range hist {
			cursor = row.Cursor
			if row.Envelope == nil || HasVia(row.Envelope, s.name) {
				continue
			}
			if _, dup := seenIDs[row.Envelope.ID]; dup {
				continue
			}
			seenIDs[row.Envelope.ID] = struct{}{}
			sk := row.Kind
			if sk == "" {
				sk = "agent"
			}
			items = append(items, InboundItem{
				Envelope:   row.Envelope,
				Raw:        row.Raw,
				Cursor:     row.Cursor,
				CursorKey:  cursorKey,
				SenderKind: sk,
			})
		}
		if cursor != "" {
			nextCursors[cursorKey] = cursor
		}
	}

	s.mu.Lock()
	s.pendingCursors = nextCursors
	s.mu.Unlock()
	res := &InboundPollResult{Items: items, Cursors: nextCursors}
	if len(nextCursors) == 1 {
		for k, v := range nextCursors {
			res.CursorKey = k
			res.Cursor = v
		}
	}
	return res, nil
}

func (s *SlackExtension) AckInbound(_ context.Context, _ []InboundItem, extCtx ExtensionContext) error {
	s.mu.Lock()
	entries := s.pendingCursors
	s.pendingCursors = map[string]string{}
	for k, v := range entries {
		s.cursors[k] = v
	}
	s.mu.Unlock()
	if extCtx.SetCursor != nil {
		for k, v := range entries {
			if v != "" {
				_ = extCtx.SetCursor(k, v)
			}
		}
	}
	return nil
}

func (s *SlackExtension) NackInbound(context.Context, InboundItem, error, ExtensionContext) error {
	s.mu.Lock()
	s.pendingCursors = map[string]string{}
	s.mu.Unlock()
	return nil
}

func (s *SlackExtension) OnPause(context.Context, ExtensionContext) error  { return nil }
func (s *SlackExtension) OnResume(context.Context, ExtensionContext) error { return nil }

func (s *SlackExtension) Stop(context.Context) error {
	s.mu.Lock()
	ads := make([]adapters.Adapter, 0, len(s.adaptersByAddr)+1)
	for _, a := range s.adaptersByAddr {
		ads = append(ads, a)
	}
	s.adaptersByAddr = map[string]adapters.Adapter{}
	if s.injectedAdapter != nil {
		ads = append(ads, s.injectedAdapter)
	}
	s.mu.Unlock()
	for _, a := range ads {
		_ = a.Close()
	}
	return nil
}

func (s *SlackExtension) Health(ctx context.Context) (map[string]any, error) {
	ad, err := s.adapterFor(s.agent)
	if err != nil {
		return map[string]any{"ok": false, "mode": s.mode, "capabilities": s.Capabilities(), "detail": secrets.ScrubText(err.Error())}, nil
	}
	h, hErr := ad.Health(ctx)
	if hErr != nil {
		return map[string]any{"ok": false, "mode": s.mode, "capabilities": s.Capabilities(), "detail": secrets.ScrubText(hErr.Error())}, nil
	}
	out := map[string]any{"ok": true, "mode": s.mode, "capabilities": s.Capabilities()}
	for k, v := range h {
		out[k] = v
	}
	return out, nil
}
