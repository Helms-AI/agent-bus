package extensions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// FakeOptions configures NewFakeExtension.
type FakeOptions struct {
	Name        string
	Mode        string
	Rooms       []string
	Markers     []string
	Enabled     *bool
	MaxEvents   int
	OnReceive   func(BackboneEvent) error
	FailOn      func(BackboneEvent) error
	FailStart   func() error
	FailHealth  func() error
	FailInbound func() error
}

// FakeExtension is a deterministic in-memory BackboneExtension for unit and conformance tests.
type FakeExtension struct {
	mu               sync.Mutex
	name             string
	mode             string
	enabled          bool
	rooms            []string
	markers          []string
	maxEvents        int
	onReceive        func(BackboneEvent) error
	failOn           func(BackboneEvent) error
	failStart        func() error
	failHealth       func() error
	failInbound      func() error
	seen             map[string]struct{}
	Events           []BackboneEvent
	inbound          []InboundItem
	InboundPollCount int
	AckedInbound     []string
	NackedInbound    []string
	PauseCount       int
	ResumeCount      int
}

// NewFakeExtension builds a deterministic FakeExtension.
func NewFakeExtension(opts FakeOptions) (*FakeExtension, error) {
	name := opts.Name
	if name == "" {
		name = "fake"
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeReplicate
	}
	enabled := true
	if opts.Enabled != nil {
		enabled = *opts.Enabled
	}
	maxEv := opts.MaxEvents
	if maxEv == 0 {
		maxEv = 2000
	}
	upperMarkers := make([]string, len(opts.Markers))
	for i, m := range opts.Markers {
		upperMarkers[i] = strings.ToUpper(m)
	}
	f := &FakeExtension{
		name:        name,
		mode:        mode,
		enabled:     enabled,
		rooms:       slices.Clone(opts.Rooms),
		markers:     upperMarkers,
		maxEvents:   maxEv,
		onReceive:   opts.OnReceive,
		failOn:      opts.FailOn,
		failStart:   opts.FailStart,
		failHealth:  opts.FailHealth,
		failInbound: opts.FailInbound,
		seen:        make(map[string]struct{}),
	}
	if err := CheckExtension(f); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *FakeExtension) Name() string          { return f.name }
func (f *FakeExtension) Type() string          { return "fake" }
func (f *FakeExtension) Mode() string          { return f.mode }
func (f *FakeExtension) Enabled() bool         { return f.enabled }
func (f *FakeExtension) RoomFilters() []string { return f.rooms }
func (f *FakeExtension) MarkerFilters() []string {
	return f.markers
}
func (f *FakeExtension) Capabilities() Capabilities {
	return Capabilities{
		Replicate: f.mode != ModeTap,
		Ingest:    f.mode == ModeBridge,
		Rooms:     true,
		Tap:       f.mode == ModeTap,
	}
}

func (f *FakeExtension) Start(_ context.Context, _ ExtensionContext) error {
	if f.failStart != nil {
		return f.failStart()
	}
	return nil
}

func (f *FakeExtension) OnEvent(_ context.Context, ev BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	if f.failOn != nil {
		if err := f.failOn(ev); err != nil {
			return nil, err
		}
	}
	if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, f.name) {
		return map[string]any{"skipped": true, "reason": "loop"}, nil
	}
	key := eventDedupeKey(ev)
	f.mu.Lock()
	if key != "" {
		if _, dup := f.seen[key]; dup {
			f.mu.Unlock()
			return map[string]any{"skipped": true, "duplicate": true}, nil
		}
	}
	clean := ScrubEvent(ev)
	if clean.Kind == "post" && clean.Envelope != nil && f.mode != ModeTap {
		stamped, err := StampVia(clean.Envelope, f.name)
		if err != nil {
			f.mu.Unlock()
			return nil, err
		}
		clean.Envelope = stamped
	}
	f.Events = append(f.Events, clean)
	if f.maxEvents > 0 && len(f.Events) > f.maxEvents {
		f.Events = f.Events[len(f.Events)-f.maxEvents:]
	}
	if key != "" {
		f.seen[key] = struct{}{}
	}
	cb := f.onReceive
	f.mu.Unlock()

	if cb != nil {
		if err := cb(clean); err != nil {
			return nil, err
		}
	}
	return map[string]any{"delivered": true, "kind": clean.Kind, "seq": clean.Seq}, nil
}

// PushInbound queues an item to be polled by ExtensionHost.
func (f *FakeExtension) PushInbound(item InboundItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inbound = append(f.inbound, item)
}

func (f *FakeExtension) PollInbound(_ context.Context, _ ExtensionContext) (*InboundPollResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.InboundPollCount++
	if f.failInbound != nil {
		if err := f.failInbound(); err != nil {
			return nil, err
		}
	}
	items := slices.Clone(f.inbound)
	f.inbound = nil
	return &InboundPollResult{Items: items}, nil
}

func (f *FakeExtension) AckInbound(_ context.Context, items []InboundItem, _ ExtensionContext) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range items {
		if it.Envelope != nil && it.Envelope.ID != "" {
			f.AckedInbound = append(f.AckedInbound, it.Envelope.ID)
		}
	}
	return nil
}

func (f *FakeExtension) NackInbound(_ context.Context, item InboundItem, err error, _ ExtensionContext) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := item.ID
	if item.Envelope != nil && item.Envelope.ID != "" {
		id = item.Envelope.ID
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	f.NackedInbound = append(f.NackedInbound, fmt.Sprintf("%s:%s", id, msg))
	return nil
}

func (f *FakeExtension) OnPause(context.Context, ExtensionContext) error {
	f.mu.Lock()
	f.PauseCount++
	f.mu.Unlock()
	return nil
}

func (f *FakeExtension) OnResume(context.Context, ExtensionContext) error {
	f.mu.Lock()
	f.ResumeCount++
	f.mu.Unlock()
	return nil
}

func (f *FakeExtension) Stop(context.Context) error { return nil }

func (f *FakeExtension) Health(context.Context) (map[string]any, error) {
	if f.failHealth != nil {
		if err := f.failHealth(); err != nil {
			return map[string]any{
				"ok":   false,
				"code": buserr.Classify(err).Code,
				"detail": err.Error(),
			}, nil
		}
	}
	return map[string]any{
		"ok":           true,
		"mode":         f.mode,
		"capabilities": f.Capabilities(),
	}, nil
}
