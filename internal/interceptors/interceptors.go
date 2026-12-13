// Package interceptors implements the Chain-of-Responsibility pipeline with
// immutable security slots, priority+FIFO mutable extensions, bypass guards,
// and veto/rejection tampering protection.
package interceptors

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// Slot defines a single named stage in an InterceptorPipeline.
type Slot struct {
	Name    string
	Mutable bool
}

// Presets matching Node v1.4.0 immutable core stage topologies.
var (
	RouterOutboundSlots = []Slot{
		{Name: "before_validate", Mutable: true},
		{Name: "core_validate", Mutable: false},
		{Name: "core_secret_scan", Mutable: false},
		{Name: "core_protocol", Mutable: false},
		{Name: "after_validate", Mutable: true},
		{Name: "before_deliver", Mutable: true},
		{Name: "core_deliver", Mutable: false},
		{Name: "after_deliver", Mutable: true},
	}
	RouterInboundSlots = []Slot{
		{Name: "before_accept", Mutable: true},
		{Name: "core_validate", Mutable: false},
		{Name: "core_auth", Mutable: false},
		{Name: "core_protocol", Mutable: false},
		{Name: "after_accept", Mutable: true},
	}
	ExtensionOutboundSlots = []Slot{
		{Name: "core_pause", Mutable: false},
		{Name: "core_gate", Mutable: false},
		{Name: "core_loop", Mutable: false},
		{Name: "before_filter", Mutable: true},
		{Name: "core_filter", Mutable: false},
		{Name: "core_scrub", Mutable: false},
		{Name: "before_deliver", Mutable: true},
		{Name: "core_deliver", Mutable: false},
		{Name: "after_deliver", Mutable: true},
	}
	ExtensionInboundSlots = []Slot{
		{Name: "core_pause", Mutable: false},
		{Name: "core_gate", Mutable: false},
		{Name: "core_validate", Mutable: false},
		{Name: "core_loop", Mutable: false},
		{Name: "core_filter", Mutable: false},
		{Name: "core_scrub", Mutable: false},
		{Name: "before_publish", Mutable: true},
		{Name: "core_publish", Mutable: false},
		{Name: "after_publish", Mutable: true},
	}
)

// Next invokes the next interceptor or terminal handler in the pipeline.
type Next func() (map[string]any, error)

// Handler intercepts execution for a given slot.
type Handler func(ctx context.Context, state map[string]any, next Next) (map[string]any, error)

// TerminalFunc executes at the end of the pipeline when no stage vetoes or rejects.
type TerminalFunc func(ctx context.Context, state map[string]any) (map[string]any, error)

// UseOption configures a mutable interceptor registration.
type UseOption struct {
	Name     string
	Priority int
}

type entry struct {
	id       uint64
	name     string
	priority int
	seq      uint64
	mutable  bool
	slot     string
	fn       Handler
}

// Registration cancels a mutable interceptor registration idempotently.
type Registration struct {
	pipeline *Pipeline
	slot     string
	id       uint64
	closed   bool
	mu       sync.Mutex
}

// Close removes this interceptor from the pipeline cleanly.
func (r *Registration) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()
	r.pipeline.remove(r.slot, r.id)
}

// SlotInspectView exposes a defensive snapshot of one slot's active interceptors.
type SlotInspectView struct {
	Name         string   `json:"name"`
	Mutable      bool     `json:"mutable"`
	Interceptors []string `json:"interceptors"`
}

// InspectView snapshots a Pipeline's slot structure and registered handlers.
type InspectView struct {
	Name  string            `json:"name"`
	Slots []SlotInspectView `json:"slots"`
}

// Pipeline executes ordered core and custom interceptors with anti-bypass enforcement.
type Pipeline struct {
	mu       sync.RWMutex
	name     string
	slots    []Slot
	slotIdx  map[string]Slot
	handlers map[string][]*entry
	nextID   uint64
	nextSeq  uint64
}

// NewPipeline constructs a pipeline from slots and core (immutable) slot handlers.
func NewPipeline(name string, slots []Slot, coreHandlers map[string]Handler) *Pipeline {
	slotCopy := append([]Slot(nil), slots...)
	idx := make(map[string]Slot, len(slotCopy))
	handlers := make(map[string][]*entry, len(slotCopy))
	seq := uint64(0)
	for _, s := range slotCopy {
		idx[s.Name] = s
		if !s.Mutable {
			if fn, ok := coreHandlers[s.Name]; ok && fn != nil {
				seq++
				handlers[s.Name] = []*entry{{
					id:      seq,
					name:    s.Name,
					seq:     seq,
					mutable: false,
					slot:    s.Name,
					fn:      fn,
				}}
			}
		}
	}
	return &Pipeline{
		name:     name,
		slots:    slotCopy,
		slotIdx:  idx,
		handlers: handlers,
		nextID:   seq,
		nextSeq:  seq,
	}
}

// Use appends a custom interceptor to a mutable slot ordered by (priority asc, registration order).
func (p *Pipeline) Use(slotName string, fn Handler, opts ...UseOption) (*Registration, error) {
	if fn == nil {
		return nil, errors.New("bad_config", "interceptor handler must be a function")
	}
	slot, exists := p.slotIdx[slotName]
	if !exists {
		return nil, errors.New("bad_config", fmt.Sprintf("unknown interceptor slot %q", slotName))
	}
	if !slot.Mutable {
		return nil, errors.New("bad_config", fmt.Sprintf("cannot register interceptor on immutable core slot %q", slotName))
	}
	var cfg UseOption
	if len(opts) > 0 {
		cfg = opts[0]
	}

	p.mu.Lock()
	p.nextID++
	p.nextSeq++
	id := p.nextID
	seq := p.nextSeq
	name := cfg.Name
	if name == "" {
		name = fmt.Sprintf("%s#%d", slotName, seq)
	}
	list := append(p.handlers[slotName], &entry{
		id:       id,
		name:     name,
		priority: cfg.Priority,
		seq:      seq,
		mutable:  true,
		slot:     slotName,
		fn:       fn,
	})
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].priority != list[j].priority {
			return list[i].priority < list[j].priority
		}
		return list[i].seq < list[j].seq
	})
	p.handlers[slotName] = list
	p.mu.Unlock()

	return &Registration{pipeline: p, slot: slotName, id: id}, nil
}

func (p *Pipeline) remove(slotName string, id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := p.handlers[slotName]
	filtered := list[:0]
	for _, e := range list {
		if e.id != id {
			filtered = append(filtered, e)
		}
	}
	if len(filtered) == 0 {
		delete(p.handlers, slotName)
	} else {
		p.handlers[slotName] = filtered
	}
}

// Execute runs all slots in fixed slot order followed by terminal.
func (p *Pipeline) Execute(ctx context.Context, state map[string]any, terminal TerminalFunc) (map[string]any, error) {
	if state == nil {
		state = map[string]any{}
	}
	p.mu.RLock()
	var chain []*entry
	for _, s := range p.slots {
		chain = append(chain, p.handlers[s.Name]...)
	}
	p.mu.RUnlock()

	// Track downstream core security outcomes so mutable outer interceptors cannot swallow errors or forge success.
	var coreErr error
	var coreStop map[string]any

	var dispatch func(idx int) (map[string]any, error)
	dispatch = func(idx int) (map[string]any, error) {
		if idx >= len(chain) {
			if terminal == nil {
				return map[string]any{}, nil
			}
			return terminal(ctx, state)
		}
		cur := chain[idx]
		nextCalled := false
		next := func() (map[string]any, error) {
			if nextCalled {
				return nil, errors.New("interceptor_error", fmt.Sprintf("interceptor %q called next() multiple times", cur.name))
			}
			nextCalled = true
			return dispatch(idx + 1)
		}

		res, err := cur.fn(ctx, state, next)
		if coreErr != nil {
			return nil, coreErr
		}
		if coreStop != nil {
			return coreStop, nil
		}

		if err != nil {
			if !cur.mutable {
				coreErr = err
			}
			return nil, err
		}

		if cur.mutable {
			if !nextCalled {
				if isVeto(res) {
					annotated := cloneRes(res)
					annotated["slot"] = cur.slot
					annotated["interceptor"] = cur.name
					return annotated, nil
				}
				return nil, errors.New("interceptor_bypass", fmt.Sprintf("mutable interceptor %q returned without calling next() or setting veto", cur.name))
			}
			if isVeto(res) {
				annotated := cloneRes(res)
				annotated["slot"] = cur.slot
				annotated["interceptor"] = cur.name
				return annotated, nil
			}
			return res, nil
		}

		// Immutable core slot returning without invoking next() short-circuits authoritatively.
		if !nextCalled {
			coreStop = cloneRes(res)
			return coreStop, nil
		}
		return res, nil
	}

	return dispatch(0)
}

func isVeto(m map[string]any) bool {
	if m == nil {
		return false
	}
	v, ok := m["veto"].(bool)
	return ok && v
}

func cloneRes(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Inspect returns a defensive snapshot of slot topology and handler names.
func (p *Pipeline) Inspect() InspectView {
	p.mu.RLock()
	defer p.mu.RUnlock()
	view := InspectView{
		Name:  p.name,
		Slots: make([]SlotInspectView, len(p.slots)),
	}
	for i, s := range p.slots {
		list := p.handlers[s.Name]
		names := make([]string, len(list))
		for j, e := range list {
			names[j] = e.name
		}
		view.Slots[i] = SlotInspectView{
			Name:         s.Name,
			Mutable:      s.Mutable,
			Interceptors: names,
		}
	}
	return view
}
