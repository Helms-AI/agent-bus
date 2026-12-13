// Package extensions implements NATS Backbone Extensions (WireTap, Webhook, Slack, Subprocess, Fake),
// durable checkpoint/DLQ stores, and the fault-isolated ExtensionHost facade.
package extensions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	ModeReplicate = "replicate"
	ModeBridge    = "bridge"
	ModeTap       = "tap"
)

var ValidModes = []string{ModeReplicate, ModeBridge, ModeTap}

// Capabilities declares the features supported by a BackboneExtension.
type Capabilities struct {
	Replicate bool `json:"replicate"`
	Ingest    bool `json:"ingest"`
	Rooms     bool `json:"rooms"`
	Tap       bool `json:"tap"`
	UIEnhance bool `json:"ui_enhance"`
}

// BackboneEvent is the canonical event envelope tailed from `ABUS_<namespace>` or runtime event bus.
type BackboneEvent struct {
	Seq        *uint64            `json:"seq,omitempty"`
	Cursor     string             `json:"cursor,omitempty"`
	Kind       string             `json:"kind"`
	TS         string             `json:"ts,omitempty"`
	Source     string             `json:"source,omitempty"`
	Envelope   *envelope.Envelope `json:"envelope,omitempty"`
	Targets    []string           `json:"targets,omitempty"`
	Room       map[string]any     `json:"room,omitempty"`
	Name       string             `json:"name,omitempty"`
	Changes    any                `json:"changes,omitempty"`
	At         string             `json:"at,omitempty"`
	Previous   any                `json:"previous,omitempty"`
	Ref        any                `json:"ref,omitempty"`
	Endpoint   any                `json:"endpoint,omitempty"`
	Principal  any                `json:"principal,omitempty"`
	ID         string             `json:"id,omitempty"`
	EventType  string             `json:"event_type,omitempty"`
	Tier       string             `json:"tier,omitempty"`
	Actor      *string            `json:"actor,omitempty"`
	Data       map[string]any     `json:"data,omitempty"`
	SenderKind string             `json:"sender_kind,omitempty"`
	Origin     map[string]any     `json:"origin,omitempty"`
}

// InboundItem represents a message entering the NATS backbone from a bridge extension.
type InboundItem struct {
	Envelope   *envelope.Envelope `json:"envelope"`
	Raw        map[string]any     `json:"raw,omitempty"`
	Cursor     string             `json:"cursor,omitempty"`
	CursorKey  string             `json:"cursor_key,omitempty"`
	SenderKind string             `json:"sender_kind,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	ID         string             `json:"id,omitempty"`
}

// InboundPollResult bundles polled inbound items with transactional cursor checkpoints.
type InboundPollResult struct {
	Items     []InboundItem     `json:"items"`
	Cursor    string            `json:"cursor,omitempty"`
	CursorKey string            `json:"cursor_key,omitempty"`
	Cursors   map[string]string `json:"cursors,omitempty"`
}

// ExtensionContext is passed to BackboneExtension lifecycle hooks by ExtensionHost.
type ExtensionContext struct {
	Extension   string
	Backbone    string
	GetCursor   func(key string) (string, error)
	SetCursor   func(key, cursor string) error
	EmitInbound func(item InboundItem) (map[string]any, error)
}

// Extension defines the unified BackboneExtension strategy contract.
type Extension interface {
	Name() string
	Type() string
	Mode() string
	Enabled() bool
	RoomFilters() []string
	MarkerFilters() []string
	Capabilities() Capabilities
	Start(ctx context.Context, extCtx ExtensionContext) error
	OnEvent(ctx context.Context, ev BackboneEvent, extCtx ExtensionContext) (map[string]any, error)
	PollInbound(ctx context.Context, extCtx ExtensionContext) (*InboundPollResult, error)
	AckInbound(ctx context.Context, items []InboundItem, extCtx ExtensionContext) error
	NackInbound(ctx context.Context, item InboundItem, err error, extCtx ExtensionContext) error
	OnPause(ctx context.Context, extCtx ExtensionContext) error
	OnResume(ctx context.Context, extCtx ExtensionContext) error
	Stop(ctx context.Context) error
	Health(ctx context.Context) (map[string]any, error)
}

// BatchExtension is optionally implemented by extensions supporting optimized batch delivery.
type BatchExtension interface {
	OnBatch(ctx context.Context, events []BackboneEvent, extCtx ExtensionContext) (map[string]any, error)
}

// CheckExtension validates an extension's metadata, mode, and declared capability contract.
func CheckExtension(ext Extension) error {
	if ext == nil {
		return buserr.New("bad_extension", "extension cannot be nil")
	}
	name := ext.Name()
	if !envelope.AdapterNameRe.MatchString(name) {
		return buserr.New("bad_extension", fmt.Sprintf("extension name %q invalid", name))
	}
	mode := ext.Mode()
	if !slices.Contains(ValidModes, mode) {
		return buserr.New("bad_extension", fmt.Sprintf("extension %q has invalid mode %q", name, mode))
	}
	caps := ext.Capabilities()
	switch mode {
	case ModeTap:
		if !caps.Tap {
			return buserr.New("bad_extension", fmt.Sprintf("%s is in tap mode but capabilities.tap is false", name))
		}
	case ModeReplicate:
		if !caps.Replicate {
			return buserr.New("bad_extension", fmt.Sprintf("%s is in replicate mode but capabilities.replicate is false", name))
		}
	case ModeBridge:
		if !caps.Replicate || !caps.Ingest {
			return buserr.New("bad_extension", fmt.Sprintf("%s is in bridge mode and must support replicate and ingest", name))
		}
	}
	return nil
}

// HasVia reports whether envelope.via already contains hop.
func HasVia(env *envelope.Envelope, hop string) bool {
	if env == nil || hop == "" {
		return false
	}
	return slices.Contains(env.Via, hop)
}

// StampVia returns a cloned envelope with each valid non-duplicate hop appended to via.
func StampVia(env *envelope.Envelope, hops ...string) (*envelope.Envelope, error) {
	if env == nil {
		return nil, buserr.New("invalid_envelope", "envelope cannot be nil")
	}
	cur := slices.Clone(env.Via)
	for _, h := range hops {
		if h == "" {
			continue
		}
		if !envelope.AgentRe.MatchString(h) {
			return nil, buserr.New("bad_extension", fmt.Sprintf("invalid via hop %q", h))
		}
		if !slices.Contains(cur, h) {
			cur = append(cur, h)
		}
	}
	if len(cur) > envelope.MaxViaCount {
		return nil, buserr.New("loop_limit", fmt.Sprintf("envelope via exceeds limit of %d hops", envelope.MaxViaCount))
	}
	return env.WithChanges(func(c *envelope.Envelope) {
		c.Via = cur
	})
}

// ScrubEnvelope returns a non-mutating copy of env with secret patterns redacted from user fields.
func ScrubEnvelope(env *envelope.Envelope, customScrub ...func(string) string) *envelope.Envelope {
	if env == nil {
		return nil
	}
	scrub := func(s string) string { return secrets.ScrubText(s) }
	if len(customScrub) > 0 && customScrub[0] != nil {
		scrub = customScrub[0]
	}
	sub := cleanCtrlSpaces(scrub(env.Subject), envelope.MaxSubjectLength)
	if sub == "" {
		sub = "[redacted]"
	}
	body := strings.ReplaceAll(scrub(env.Body), "\x00", "")
	thr := strings.TrimSpace(scrub(env.Thread))
	if thr == "" {
		thr = "general"
	} else {
		thr = strings.Join(strings.Fields(thr), "-")
		if len(thr) > envelope.MaxThreadLength {
			thr = thr[:envelope.MaxThreadLength]
		}
	}
	refs := make([]string, 0, len(env.Refs))
	for _, r := range env.Refs {
		cleaned := strings.Join(strings.Fields(scrub(r)), "")
		if len(cleaned) > envelope.MaxRefLength {
			cleaned = cleaned[:envelope.MaxRefLength]
		}
		if cleaned != "" {
			refs = append(refs, cleaned)
		}
	}
	var pf map[string]any
	if env.ProtocolFields != nil {
		if rm, ok := secrets.RedactDeep(env.ProtocolFields).(map[string]any); ok {
			pf = rm
		}
	}
	if sub == env.Subject && body == env.Body && thr == env.Thread && slices.Equal(refs, env.Refs) && pf == nil {
		return env
	}
	cloned, err := env.WithChanges(func(c *envelope.Envelope) {
		c.Subject = sub
		c.Body = body
		c.Thread = thr
		c.Refs = refs
		if pf != nil {
			c.ProtocolFields = pf
		}
	})
	if err != nil {
		return env
	}
	return cloned
}

// ScrubEvent returns a secret-scrubbed copy of a canonical BackboneEvent.
func ScrubEvent(ev BackboneEvent) BackboneEvent {
	out := ev
	if ev.Envelope != nil {
		out.Envelope = ScrubEnvelope(ev.Envelope)
	}
	if ev.Targets != nil {
		out.Targets = slices.Clone(ev.Targets)
	}
	if ev.Room != nil {
		if rm, ok := secrets.RedactDeep(ev.Room).(map[string]any); ok {
			out.Room = rm
		}
	}
	if ev.Changes != nil {
		out.Changes = secrets.RedactDeep(ev.Changes)
	}
	if ev.Data != nil {
		if dm, ok := secrets.RedactDeep(ev.Data).(map[string]any); ok {
			out.Data = dm
		}
	}
	if ev.Previous != nil {
		out.Previous = secrets.RedactDeep(ev.Previous)
	}
	if ev.Ref != nil {
		out.Ref = secrets.RedactDeep(ev.Ref)
	}
	return out
}

func cleanCtrlSpaces(s string, maxLen int) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	res := b.String()
	if maxLen > 0 && len(res) > maxLen {
		res = res[:maxLen]
	}
	return res
}

// Checkpoint tracks durable replication sequence + bridge cursors per extension.
type Checkpoint struct {
	Seq       uint64            `json:"seq"`
	Cursors   map[string]string `json:"cursors"`
	UpdatedAt *string           `json:"updated_at"`
}

// DeadLetterRecord persists a scrubbed failed event and error classification for manual replay.
type DeadLetterRecord struct {
	ID        string         `json:"id"`
	Extension string         `json:"extension"`
	Seq       *uint64        `json:"seq"`
	Event     *BackboneEvent `json:"event"`
	Error     map[string]any `json:"error"`
	At        string         `json:"at"`
	Attempts  int            `json:"attempts"`
}

// Store abstracts durable per-extension checkpoints, pause flags, inbound dedupe, and DLQ storage.
type Store interface {
	GetCheckpoint(ctx context.Context, name string) (Checkpoint, error)
	SetCheckpoint(ctx context.Context, name string, seq *uint64, cursors map[string]string) (Checkpoint, error)
	IsPaused(ctx context.Context, name string) (bool, error)
	SetPaused(ctx context.Context, name string, paused bool) error
	HasInboundSeen(ctx context.Context, name, id string) (bool, error)
	MarkInboundSeen(ctx context.Context, name, id string) error
	AddDeadLetter(ctx context.Context, name string, rec DeadLetterRecord) (DeadLetterRecord, error)
	ListDeadLetters(ctx context.Context, name string, limit int) ([]DeadLetterRecord, error)
	RemoveDeadLetter(ctx context.Context, name, idOrSeq string) (bool, error)
	ClearDeadLetters(ctx context.Context, name string) (int, error)
	Health(ctx context.Context) (map[string]any, error)
	Close() error
}

// NormalizeDeadLetter constructs a secret-scrubbed DeadLetterRecord.
func NormalizeDeadLetter(name string, ev *BackboneEvent, err error, attempts int, idOverride, atOverride string) (DeadLetterRecord, error) {
	if !envelope.AdapterNameRe.MatchString(name) {
		return DeadLetterRecord{}, buserr.New("bad_extension", fmt.Sprintf("bad extension name %q", name))
	}
	var cleanEv *BackboneEvent
	var seq *uint64
	if ev != nil {
		sc := ScrubEvent(*ev)
		cleanEv = &sc
		if ev.Seq != nil {
			s := *ev.Seq
			seq = &s
		}
	}
	id := strings.TrimSpace(idOverride)
	if id == "" {
		if seq != nil {
			id = fmt.Sprintf("seq-%d", *seq)
		} else {
			var rb [8]byte
			_, _ = rand.Read(rb[:])
			id = "dlq-" + hex.EncodeToString(rb[:])
		}
	}
	info := buserr.Classify(err)
	errCode := info.Code
	errMsg := "extension error"
	if err != nil {
		if be, ok := buserr.AsBusError(err); ok && be.Code != "" {
			errCode = be.Code
		}
		errMsg = secrets.ScrubText(err.Error())
	}
	if attempts <= 0 {
		attempts = 1
	}
	at := atOverride
	if at == "" {
		at = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	cleanErr := map[string]any{
		"code":      errCode,
		"category":  info.Category,
		"retryable": info.Retryable,
		"message":   errMsg,
	}
	if ce, ok := secrets.RedactDeep(cleanErr).(map[string]any); ok {
		cleanErr = ce
	}
	return DeadLetterRecord{
		ID:        id,
		Extension: name,
		Seq:       seq,
		Event:     cleanEv,
		Error:     cleanErr,
		At:        at,
		Attempts:  attempts,
	}, nil
}

// MatchesDeadLetterKey matches a DLQ entry by string id or numeric sequence.
func MatchesDeadLetterKey(rec DeadLetterRecord, idOrSeq string) bool {
	if rec.ID == idOrSeq {
		return true
	}
	if rec.Seq != nil && strconv.FormatUint(*rec.Seq, 10) == idOrSeq {
		return true
	}
	return false
}

func eventDedupeKey(ev BackboneEvent) string {
	if ev.Seq != nil {
		return fmt.Sprintf("seq:%d", *ev.Seq)
	}
	if ev.Kind == "post" && ev.Envelope != nil && ev.Envelope.ID != "" {
		return "post:" + ev.Envelope.ID
	}
	if ev.Kind == "runtime" && ev.ID != "" {
		return "evt:" + ev.ID
	}
	return ""
}

func roomNameOf(ev BackboneEvent) (string, bool) {
	if ev.Kind == "post" && ev.Envelope != nil && ev.Envelope.Room != nil {
		return *ev.Envelope.Room, true
	}
	if ev.Kind == "create" && ev.Room != nil {
		if n, ok := ev.Room["name"].(string); ok {
			return n, true
		}
	}
	if (ev.Kind == "update" || ev.Kind == "members" || ev.Kind == "archive") && ev.Name != "" {
		return ev.Name, true
	}
	return "", false
}

func matchesGlobList(patterns []string, val string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pat := range patterns {
		if pat == "*" || pat == val {
			return true
		}
		if strings.HasSuffix(pat, "*") && strings.HasPrefix(val, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}

func cloneEventJSON(ev BackboneEvent) map[string]any {
	b, _ := json.Marshal(ev)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}
