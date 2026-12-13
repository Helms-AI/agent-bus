// Package events implements BusEventBus, canonical v1 BusEvent creation,
// glob and virtual security.* pattern matching, and automatic secret scrubbing.
package events

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	EventSchema  = 1
	TierRuntime  = "runtime"
	TierBackbone = "backbone"
)

// SecurityEventTypes aliases all high-signal audit events under `security.*`.
var SecurityEventTypes = map[string]struct{}{
	"protocol.rewind_detected": {},
	"identity.takeover":        {},
	"enroll.refused":           {},
	"enroll.revoked":           {},
	"message.secret_blocked":   {},
	"message.rejected":         {},
}

var (
	eventTypeRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)+$`)
	uuidSeqRe   = regexp.MustCompile(`^[\s\S]*$`)
)

// Event is an immutable canonical bus event.
type Event struct {
	Schema int            `json:"schema"`
	ID     string         `json:"id"`
	Type   string         `json:"type"`
	Tier   string         `json:"tier"`
	Source string         `json:"source"`
	Actor  *string        `json:"actor"`
	Seq    *int64         `json:"seq"`
	TS     string         `json:"ts"`
	Data   map[string]any `json:"data"`
}

// CreateInput parameterizes CreateEvent.
type CreateInput struct {
	ID     string
	Type   string
	Tier   string
	Source string
	Actor  *string
	Seq    *int64
	TS     string
	Data   any
	Scrub  *bool
}

// ErrorInfo reports a synchronous or async listener failure.
type ErrorInfo struct {
	Pattern string
	Event   *Event
	Error   error
}

// Handler processes a delivered BusEvent.
type Handler func(evt *Event) error

// Subscription cancels a registered event listener idempotently.
type Subscription struct {
	bus     *BusEventBus
	pattern string
	id      uint64
	closed  bool
	mu      sync.Mutex
}

// Close unsubscribes this listener cleanly. It is safe to call repeatedly.
func (s *Subscription) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.bus.removeByID(s.pattern, s.id)
}

// BusOption configures a BusEventBus instance.
type BusOption func(*BusEventBus)

// WithMaxHistory caps the in-memory ring buffer size. Zero disables history.
func WithMaxHistory(n int) BusOption {
	return func(b *BusEventBus) {
		if n > 0 {
			b.maxHistory = n
		}
	}
}

// WithOnError sets the fault handler invoked when listeners return errors or panic.
func WithOnError(fn func(ErrorInfo)) BusOption {
	return func(b *BusEventBus) {
		b.onError = fn
	}
}

// HistoryFilter restricts BusEventBus.History results.
type HistoryFilter struct {
	Pattern   string
	SinceTime *time.Time
	SinceID   string
	Limit     *int
}

type listenerEntry struct {
	id   uint64
	once bool
	fn   Handler
}

// BusEventBus dispatches canonical BusEvents with glob subscriptions and fault isolation.
type BusEventBus struct {
	mu         sync.RWMutex
	nextID     uint64
	listeners  map[string][]*listenerEntry
	maxHistory int
	history    []*Event
	onError    func(ErrorInfo)
}

// NewBus creates a BusEventBus.
func NewBus(opts ...BusOption) *BusEventBus {
	b := &BusEventBus{
		listeners: make(map[string][]*listenerEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

func newEventUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("evt-%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func parseEventTime(ts string) (time.Time, bool) {
	if ts == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// CreateEvent validates, clones, strips unsafe keys, and optionally scrubs secrets from input.
func CreateEvent(in CreateInput) (*Event, error) {
	if !eventTypeRe.MatchString(in.Type) {
		return nil, errors.New("bad_event", fmt.Sprintf("invalid event type %q: must be lowercase dotted identifier", in.Type))
	}
	tier := in.Tier
	if tier == "" {
		tier = TierRuntime
	}
	if tier != TierRuntime && tier != TierBackbone {
		return nil, errors.New("bad_event", fmt.Sprintf("invalid event tier %q: expected runtime or backbone", tier))
	}
	if strings.TrimSpace(in.Source) == "" {
		return nil, errors.New("bad_event", "event source must be a non-empty string")
	}
	if in.Seq != nil && *in.Seq < 0 {
		return nil, errors.New("bad_event", "event seq must be a non-negative integer")
	}
	ts := in.TS
	if ts == "" {
		ts = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	} else if _, ok := parseEventTime(ts); !ok {
		return nil, errors.New("bad_event", fmt.Sprintf("invalid event timestamp %q", ts))
	}
	id := in.ID
	if id == "" {
		id = newEventUUID()
	}

	var data map[string]any
	if in.Data == nil {
		data = map[string]any{}
	} else {
		rawMap, ok := in.Data.(map[string]any)
		if !ok {
			return nil, errors.New("bad_event", "event data must be a plain object")
		}
		scrub := true
		if in.Scrub != nil {
			scrub = *in.Scrub
		}
		cleaned := canonical.DropUnsafeKeys(cloneMapSafe(rawMap)).(map[string]any)
		if scrub {
			cleaned = secrets.RedactDeep(cleaned).(map[string]any)
		}
		data = cleaned
	}

	var actorCopy *string
	if in.Actor != nil {
		a := *in.Actor
		actorCopy = &a
	}
	var seqCopy *int64
	if in.Seq != nil {
		s := *in.Seq
		seqCopy = &s
	}

	return &Event{
		Schema: EventSchema,
		ID:     id,
		Type:   in.Type,
		Tier:   tier,
		Source: in.Source,
		Actor:  actorCopy,
		Seq:    seqCopy,
		TS:     ts,
		Data:   data,
	}, nil
}

func cloneMapSafe(v map[string]any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(v))
	for k, val := range v {
		out[k] = cloneValue(val)
	}
	return out
}

func cloneValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneMapSafe(tv)
	case []any:
		cp := make([]any, len(tv))
		for i, item := range tv {
			cp[i] = cloneValue(item)
		}
		return cp
	case []string:
		return slices.Clone(tv)
	case json.Number:
		return tv
	default:
		return v
	}
}

func (e *Event) clone() *Event {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Actor != nil {
		a := *e.Actor
		cp.Actor = &a
	}
	if e.Seq != nil {
		s := *e.Seq
		cp.Seq = &s
	}
	cp.Data = cloneMapSafe(e.Data)
	return &cp
}

// MatchesPattern evaluates exact matches, glob wildcards (`*`, `room.*`, `*.failed`), and virtual `security.*`.
func MatchesPattern(pattern, eventType string) bool {
	if pattern == "*" {
		return true
	}
	if pattern == "security.*" {
		if _, ok := SecurityEventTypes[eventType]; ok {
			return true
		}
		return strings.HasPrefix(eventType, "security.")
	}
	if pattern == eventType {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false
	}
	pSegs := strings.Split(pattern, ".")
	eSegs := strings.Split(eventType, ".")
	return matchSegments(pSegs, eSegs)
}

func matchSegments(p, e []string) bool {
	for len(p) > 0 {
		if p[0] == "*" {
			if len(p) == 1 {
				return len(e) >= 1
			}
			for i := 1; i <= len(e); i++ {
				if matchSegments(p[1:], e[i:]) {
					return true
				}
			}
			return false
		}
		if len(e) == 0 {
			return false
		}
		if !matchSegmentGlob(p[0], e[0]) {
			return false
		}
		p = p[1:]
		e = e[1:]
	}
	return len(e) == 0
}

func matchSegmentGlob(pat, seg string) bool {
	if pat == "*" || pat == seg {
		return true
	}
	if !strings.Contains(pat, "*") {
		return false
	}
	parts := strings.Split(pat, "*")
	if !strings.HasPrefix(seg, parts[0]) || !strings.HasSuffix(seg, parts[len(parts)-1]) {
		return false
	}
	rest := seg[len(parts[0]):]
	for i := 1; i < len(parts)-1; i++ {
		idx := strings.Index(rest, parts[i])
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(parts[i]):]
	}
	return strings.HasSuffix(rest, parts[len(parts)-1])
}

// On subscribes fn to events matching pattern.
func (b *BusEventBus) On(pattern string, fn Handler) *Subscription {
	return b.subscribe(pattern, fn, false)
}

// Once subscribes fn to trigger at most once for pattern.
func (b *BusEventBus) Once(pattern string, fn Handler) *Subscription {
	return b.subscribe(pattern, fn, true)
}

func (b *BusEventBus) subscribe(pattern string, fn Handler, once bool) *Subscription {
	if fn == nil {
		return &Subscription{bus: b, pattern: pattern, closed: true}
	}
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.listeners[pattern] = append(b.listeners[pattern], &listenerEntry{
		id:   id,
		once: once,
		fn:   fn,
	})
	b.mu.Unlock()
	return &Subscription{
		bus:     b,
		pattern: pattern,
		id:      id,
	}
}

func (b *BusEventBus) removeByID(pattern string, id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.listeners[pattern]
	if len(list) == 0 {
		return
	}
	filtered := list[:0]
	for _, entry := range list {
		if entry.id != id {
			filtered = append(filtered, entry)
		}
	}
	if len(filtered) == 0 {
		delete(b.listeners, pattern)
	} else {
		b.listeners[pattern] = filtered
	}
}

// ListenerCount reports registered listeners optionally filtered by pattern.
func (b *BusEventBus) ListenerCount(pattern ...string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(pattern) > 0 && pattern[0] != "" {
		return len(b.listeners[pattern[0]])
	}
	total := 0
	for _, list := range b.listeners {
		total += len(list)
	}
	return total
}

func (b *BusEventBus) prepareAndRecord(input any) (*Event, error) {
	var evt *Event
	var err error
	switch tv := input.(type) {
	case *Event:
		evt = tv
	case Event:
		cp := tv
		evt = &cp
	case CreateInput:
		evt, err = CreateEvent(tv)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("bad_event", "unsupported event input")
	}

	b.mu.Lock()
	if b.maxHistory > 0 {
		b.history = append(b.history, evt)
		if len(b.history) > b.maxHistory {
			trim := len(b.history) - b.maxHistory
			b.history = slices.Clone(b.history[trim:])
		}
	}
	b.mu.Unlock()
	return evt, nil
}

type matchedDispatch struct {
	pattern string
	entry   *listenerEntry
}

func (b *BusEventBus) collectMatched(eventType string) ([]matchedDispatch, func(ErrorInfo)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var matches []matchedDispatch
	patterns := slices.Sorted(maps.Keys(b.listeners))
	for _, pat := range patterns {
		if !MatchesPattern(pat, eventType) {
			continue
		}
		list := b.listeners[pat]
		kept := list[:0]
		for _, entry := range list {
			matches = append(matches, matchedDispatch{pattern: pat, entry: entry})
			if !entry.once {
				kept = append(kept, entry)
			}
		}
		if len(kept) == 0 {
			delete(b.listeners, pat)
		} else {
			b.listeners[pat] = kept
		}
	}
	return matches, b.onError
}

func (b *BusEventBus) reportFault(onErr func(ErrorInfo), pat string, evt *Event, err error) {
	if onErr == nil || err == nil {
		return
	}
	defer func() { _ = recover() }()
	onErr(ErrorInfo{Pattern: pat, Event: evt, Error: err})
}

// Emit publishes an event synchronously, isolating listener errors/panics.
func (b *BusEventBus) Emit(input any) (*Event, error) {
	evt, err := b.prepareAndRecord(input)
	if err != nil {
		return nil, err
	}
	matched, onErr := b.collectMatched(evt.Type)
	for _, m := range matched {
		b.invokeSafe(m.pattern, m.entry.fn, evt, onErr)
	}
	return evt, nil
}

// EmitAsync publishes an event concurrently across matching listeners and waits for all to settle.
func (b *BusEventBus) EmitAsync(ctx context.Context, input any) (*Event, error) {
	evt, err := b.prepareAndRecord(input)
	if err != nil {
		return nil, err
	}
	matched, onErr := b.collectMatched(evt.Type)
	var wg sync.WaitGroup
	for _, m := range matched {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(md matchedDispatch) {
			defer wg.Done()
			b.invokeSafe(md.pattern, md.entry.fn, evt, onErr)
		}(m)
	}
	wg.Wait()
	return evt, nil
}

func (b *BusEventBus) invokeSafe(pattern string, fn Handler, evt *Event, onErr func(ErrorInfo)) {
	defer func() {
		if r := recover(); r != nil {
			b.reportFault(onErr, pattern, evt, fmt.Errorf("panic in event listener: %v", r))
		}
	}()
	if err := fn(evt.clone()); err != nil {
		b.reportFault(onErr, pattern, evt, err)
	}
}

// History returns matching buffered events in chronological emission order.
func (b *BusEventBus) History(filter ...HistoryFilter) []*Event {
	var f HistoryFilter
	if len(filter) > 0 {
		f = filter[0]
	}
	if f.Limit != nil && *f.Limit <= 0 {
		return []*Event{}
	}

	b.mu.RLock()
	buf := slices.Clone(b.history)
	b.mu.RUnlock()

	startIdx := 0
	if f.SinceID != "" {
		for i, evt := range buf {
			if evt.ID == f.SinceID {
				startIdx = i + 1
				break
			}
		}
	}

	var out []*Event
	for i := startIdx; i < len(buf); i++ {
		evt := buf[i]
		if f.SinceTime != nil {
			if et, ok := parseEventTime(evt.TS); !ok || et.Before(*f.SinceTime) {
				continue
			}
		}
		if f.Pattern != "" && !MatchesPattern(f.Pattern, evt.Type) {
			continue
		}
		out = append(out, evt.clone())
	}

	if f.Limit != nil && *f.Limit < len(out) {
		out = out[len(out)-*f.Limit:]
	}
	if out == nil {
		return []*Event{}
	}
	return out
}

// Clear empties history and removes all active listeners.
func (b *BusEventBus) Clear() {
	b.mu.Lock()
	b.history = nil
	b.listeners = make(map[string][]*listenerEntry)
	b.mu.Unlock()
}

var _ = uuidSeqRe
