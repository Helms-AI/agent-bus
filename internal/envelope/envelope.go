// Package envelope implements canonical agent-bus message envelopes, validation,
// text framing, machine-readable status lines, and conversational person text parsing.
package envelope

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/crypto"
	"github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/markers"
)

const (
	MaxSubjectLength        = 200
	MaxRefLength            = 2048
	MaxRefsCount            = 32
	MaxViaCount             = 32
	MaxThreadLength         = 128
	MaxProtocolFieldsCount  = 64
	MaxProtocolFieldStrLen  = 4096
	MaxSafeInteger          = 9007199254740991 // 2^53 - 1
)

var (
	Fields         = []string{"id", "room", "thread", "from", "to", "marker", "subject", "body", "refs", "reply_to", "needs", "ts", "ttl", "via"}
	OptionalFields = []string{"v", "protocol", "protocol_fields", "session_auth"}
	NeedsValues    = []string{"ack", "answer", "none"}

	IDRe          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	AgentRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	RoomRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)
	MarkerBodyRe  = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:[ -][A-Z0-9]+)*$`)
	RefRe         = regexp.MustCompile(`^[^\s\x00-\x1f\x7f]+$`)
	AdapterNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	CommitRe      = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	ProtocolIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
	Hex64Re       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ProtoFieldKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	Ed25519SigRe  = regexp.MustCompile(`^[A-Za-z0-9+/]{86}==$`)

	reFwdPrefixRe = regexp.MustCompile(`(?i)^(?:(?:re|fwd)\s*:\s*)+`)
	reLeadTicket  = regexp.MustCompile(`^([A-Z][A-Z0-9]+-[0-9]+)(?:\s|$)`)
	reSlugCollapse = regexp.MustCompile(`[^a-z0-9_-]+`)
	reFooterLine  = regexp.MustCompile(`(?m)^(?:bus-meta:|bus-id:)`)
	reCtrlChar    = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	reWhitespace  = regexp.MustCompile(`\s`)
)

// ProtocolRef pins the active signed protocol revision attached to an envelope.
type ProtocolRef struct {
	ID       string `json:"id"`
	Sequence int    `json:"sequence"`
	Revision string `json:"revision"`
	Digest   string `json:"digest"`
}

// SessionAuth holds the Ed25519 signature proving session origin.
type SessionAuth struct {
	ID  string `json:"id"`
	Sig string `json:"sig"`
}

// Envelope is the canonical immutable transport message.
type Envelope struct {
	ID             string         `json:"id"`
	Room           *string        `json:"room"`
	Thread         string         `json:"thread"`
	From           string         `json:"from"`
	To             string         `json:"to"`
	Marker         string         `json:"marker"`
	Subject        string         `json:"subject"`
	Body           string         `json:"body"`
	Refs           []string       `json:"refs"`
	ReplyTo        *string        `json:"reply_to"`
	Needs          string         `json:"needs"`
	TS             string         `json:"ts"`
	TTL            *float64       `json:"ttl"`
	Via            []string       `json:"via"`
	V              *string        `json:"v,omitempty"`
	Protocol       *ProtocolRef   `json:"protocol,omitempty"`
	ProtocolFields map[string]any `json:"protocol_fields,omitempty"`
	SessionAuth    *SessionAuth   `json:"session_auth,omitempty"`
}

// CreateInput holds parameters for constructing an Envelope.
type CreateInput struct {
	ID             string
	Room           *string
	Thread         string
	From           string
	To             string
	Marker         string
	Subject        string
	Body           string
	Refs           []string
	ReplyTo        *string
	Needs          string
	TS             string
	TTL            *float64
	Via            []string
	V              *string
	Protocol       *ProtocolRef
	ProtocolFields map[string]any
	SessionAuth    *SessionAuth
}

// ValidateOptions configures marker allowlist and maximum body size checks.
type ValidateOptions struct {
	Markers []string
	MaxBody int
}

// Option customizes Validate and CreateEnvelope.
type Option func(*ValidateOptions)

// WithAllowedMarkers restricts the marker to the configured allowlist.
func WithAllowedMarkers(allowed []string) Option {
	return func(o *ValidateOptions) {
		o.Markers = append([]string(nil), allowed...)
	}
}

// WithMaxBody rejects bodies exceeding maxBytes UTF-8 bytes when maxBytes > 0.
func WithMaxBody(maxBytes int) Option {
	return func(o *ValidateOptions) {
		o.MaxBody = maxBytes
	}
}

// TextMetaMode controls footer serialization in ToText.
type TextMetaMode int

const (
	MetaFull TextMetaMode = iota
	MetaID
	MetaNone
)

// TextOptions configures ToText output.
type TextOptions struct {
	Meta TextMetaMode
}

// ParseDefaults supplies fallback envelope metadata when ParseText reads bare text.
type ParseDefaults struct {
	ID      string
	TS      string
	To      string
	Room    *string
	Thread  string
	Needs   string
	Markers []string
}

func uuidV4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// BodyBytes returns the UTF-8 byte length of body.
func BodyBytes(body string) int {
	return len(body)
}

// Clone returns a deep copy of env.
func (e *Envelope) Clone() *Envelope {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Room != nil {
		r := *e.Room
		cp.Room = &r
	}
	if e.ReplyTo != nil {
		rt := *e.ReplyTo
		cp.ReplyTo = &rt
	}
	if e.TTL != nil {
		ttl := *e.TTL
		cp.TTL = &ttl
	}
	if e.V != nil {
		v := *e.V
		cp.V = &v
	}
	cp.Refs = append([]string{}, e.Refs...)
	cp.Via = append([]string{}, e.Via...)
	if e.Protocol != nil {
		pr := *e.Protocol
		cp.Protocol = &pr
	}
	if e.ProtocolFields != nil {
		pf := make(map[string]any, len(e.ProtocolFields))
		for k, v := range e.ProtocolFields {
			pf[k] = v
		}
		cp.ProtocolFields = pf
	}
	if e.SessionAuth != nil {
		sa := *e.SessionAuth
		cp.SessionAuth = &sa
	}
	return &cp
}

// WithChanges returns a copy of env with selected fields updated via fn, then validates it.
func (e *Envelope) WithChanges(fn func(*Envelope), opts ...Option) (*Envelope, error) {
	cp := e.Clone()
	if cp == nil {
		cp = &Envelope{Refs: []string{}, Via: []string{}, Needs: "none"}
	}
	if fn != nil {
		fn(cp)
	}
	if err := Validate(cp, opts...); err != nil {
		return nil, err
	}
	return cp, nil
}

// SigningTuple builds the 17-element tuple signed for `agent-bus-envelope-v1`.
func (e *Envelope) SigningTuple() []any {
	var room any
	if e.Room != nil {
		room = *e.Room
	}
	var replyTo any
	if e.ReplyTo != nil {
		replyTo = *e.ReplyTo
	}
	var ttl any
	if e.TTL != nil {
		ttl = *e.TTL
	}
	var v any
	if e.V != nil {
		v = *e.V
	}
	var proto any
	if e.Protocol != nil {
		proto = map[string]any{
			"id":       e.Protocol.ID,
			"sequence": e.Protocol.Sequence,
			"revision": e.Protocol.Revision,
			"digest":   e.Protocol.Digest,
		}
	}
	var pf any
	if e.ProtocolFields != nil {
		pf = e.ProtocolFields
	}
	refs := e.Refs
	if refs == nil {
		refs = []string{}
	}
	return []any{
		"agent-bus-envelope-v1",
		e.ID,
		room,
		e.Thread,
		e.From,
		e.To,
		e.Marker,
		e.Subject,
		e.Body,
		refs,
		replyTo,
		e.Needs,
		e.TS,
		ttl,
		v,
		proto,
		pf,
	}
}

// DefaultThread derives the default thread identifier from an envelope subject.
func DefaultThread(subject string) string {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return "general"
	}
	stripped := strings.TrimSpace(reFwdPrefixRe.ReplaceAllString(trimmed, ""))
	if m := reLeadTicket.FindStringSubmatch(stripped); len(m) == 2 {
		return m[1]
	}
	if stripped == "" {
		return "general"
	}
	nfd := norm.NFD.String(stripped)
	var b strings.Builder
	b.Grow(len(nfd))
	for _, r := range nfd {
		if r >= 0x0300 && r <= 0x036f {
			continue
		}
		b.WriteRune(r)
	}
	lower := strings.ToLower(b.String())
	slug := strings.Trim(reSlugCollapse.ReplaceAllString(lower, "-"), "-")
	candidate := slug
	if candidate == "" {
		// Fall back to whitespace-collapsed stripped header when no ASCII slug chars exist.
		candidate = strings.Join(strings.Fields(stripped), "-")
	}
	if candidate == "" || utf16Len(candidate) > MaxThreadLength {
		return "general"
	}
	return candidate
}

// CreateEnvelope creates and validates a new Envelope with standard defaults.
func CreateEnvelope(in CreateInput, opts ...Option) (*Envelope, error) {
	id := in.ID
	if id == "" {
		id = uuidV4()
	}
	thread := in.Thread
	if thread == "" {
		thread = DefaultThread(in.Subject)
	}
	needs := in.Needs
	if needs == "" {
		needs = "none"
	}
	ts := in.TS
	if ts == "" {
		ts = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	refs := []string{}
	if in.Refs != nil {
		refs = append([]string{}, in.Refs...)
	}
	via := []string{}
	if in.Via != nil {
		via = append([]string{}, in.Via...)
	}
	var roomCopy *string
	if in.Room != nil {
		r := *in.Room
		roomCopy = &r
	}
	var replyCopy *string
	if in.ReplyTo != nil {
		rt := *in.ReplyTo
		replyCopy = &rt
	}
	var ttlCopy *float64
	if in.TTL != nil {
		t := *in.TTL
		ttlCopy = &t
	}
	var vCopy *string
	if in.V != nil {
		v := *in.V
		vCopy = &v
	}
	var protoCopy *ProtocolRef
	if in.Protocol != nil {
		p := *in.Protocol
		protoCopy = &p
	}
	var pfCopy map[string]any
	if in.ProtocolFields != nil {
		pfCopy = make(map[string]any, len(in.ProtocolFields))
		for k, val := range in.ProtocolFields {
			pfCopy[k] = val
		}
	}
	var saCopy *SessionAuth
	if in.SessionAuth != nil {
		sa := *in.SessionAuth
		saCopy = &sa
	}

	env := &Envelope{
		ID:             id,
		Room:           roomCopy,
		Thread:         thread,
		From:           in.From,
		To:             in.To,
		Marker:         in.Marker,
		Subject:        in.Subject,
		Body:           in.Body,
		Refs:           refs,
		ReplyTo:        replyCopy,
		Needs:          needs,
		TS:             ts,
		TTL:            ttlCopy,
		Via:            via,
		V:              vCopy,
		Protocol:       protoCopy,
		ProtocolFields: pfCopy,
		SessionAuth:    saCopy,
	}
	if err := Validate(env, opts...); err != nil {
		return nil, err
	}
	return env, nil
}

// ValidateRefs checks a refs slice against length and link-format constraints.
func ValidateRefs(refs []string) ([]string, error) {
	for _, r := range refs {
		if utf16Len(r) == 0 || utf16Len(r) > MaxRefLength || !RefRe.MatchString(r) {
			return nil, errors.New("invalid_envelope", "refs must be a list of links with no whitespace", map[string]any{
				"problems": []string{"refs must be a list of links with no whitespace"},
			})
		}
	}
	if len(refs) > MaxRefsCount {
		return nil, errors.New("invalid_envelope", "refs must be a list of links with no whitespace", map[string]any{
			"problems": []string{"refs must be a list of links with no whitespace"},
		})
	}
	return append([]string{}, refs...), nil
}

// Validate enforces structural validity plus optional marker allowlist and body byte cap.
func Validate(v any, opts ...Option) error {
	var cfg ValidateOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	probs := Problems(v)
	if len(probs) > 0 {
		return errors.New("invalid_envelope", strings.Join(probs, "; "), map[string]any{"problems": probs})
	}
	var marker, body string
	switch tv := v.(type) {
	case *Envelope:
		marker, body = tv.Marker, tv.Body
	case Envelope:
		marker, body = tv.Marker, tv.Body
	case map[string]any:
		marker, _ = tv["marker"].(string)
		body, _ = tv["body"].(string)
	}
	if len(cfg.Markers) > 0 && !markers.Contains(cfg.Markers, marker) {
		msg := fmt.Sprintf("marker %s is not in the configured marker list", marker)
		return errors.New("invalid_envelope", msg, map[string]any{"problems": []string{msg}})
	}
	if cfg.MaxBody > 0 && BodyBytes(body) > cfg.MaxBody {
		msg := fmt.Sprintf("body is %d bytes (limit is %d)", BodyBytes(body), cfg.MaxBody)
		return errors.New("invalid_envelope", msg, map[string]any{"problems": []string{msg}})
	}
	return nil
}

// IsValid returns true when Validate succeeds.
func IsValid(v any, opts ...Option) bool {
	return Validate(v, opts...) == nil
}

// Problems returns the full list of field validation failures matching Node v1.4.0.
func Problems(v any) []string {
	switch tv := v.(type) {
	case *Envelope:
		if tv == nil {
			return problemsFromMap(nil)
		}
		return problemsFromEnvelope(tv)
	case Envelope:
		return problemsFromEnvelope(&tv)
	case map[string]any:
		return problemsFromMap(tv)
	default:
		return problemsFromMap(nil)
	}
}

func problemsFromEnvelope(e *Envelope) []string {
	m := map[string]any{
		"id":      e.ID,
		"thread":  e.Thread,
		"from":    e.From,
		"to":      e.To,
		"marker":  e.Marker,
		"subject": e.Subject,
		"body":    e.Body,
		"needs":   e.Needs,
		"ts":      e.TS,
	}
	if e.Room != nil {
		m["room"] = *e.Room
	} else {
		m["room"] = nil
	}
	if e.Refs != nil {
		refsAny := make([]any, len(e.Refs))
		for i, r := range e.Refs {
			refsAny[i] = r
		}
		m["refs"] = refsAny
	}
	if e.ReplyTo != nil {
		m["reply_to"] = *e.ReplyTo
	} else {
		m["reply_to"] = nil
	}
	if e.TTL != nil {
		m["ttl"] = *e.TTL
	} else {
		m["ttl"] = nil
	}
	if e.Via != nil {
		viaAny := make([]any, len(e.Via))
		for i, val := range e.Via {
			viaAny[i] = val
		}
		m["via"] = viaAny
	}
	if e.V != nil {
		m["v"] = *e.V
	}
	if e.Protocol != nil {
		m["protocol"] = map[string]any{
			"id":       e.Protocol.ID,
			"sequence": float64(e.Protocol.Sequence),
			"revision": e.Protocol.Revision,
			"digest":   e.Protocol.Digest,
		}
	}
	if e.ProtocolFields != nil {
		m["protocol_fields"] = e.ProtocolFields
	}
	if e.SessionAuth != nil {
		m["session_auth"] = map[string]any{
			"id":  e.SessionAuth.ID,
			"sig": e.SessionAuth.Sig,
		}
	}
	return problemsFromMap(m)
}

func problemsFromMap(m map[string]any) []string {
	if m == nil {
		m = map[string]any{}
	}
	var out []string

	id, _ := m["id"].(string)
	if !IDRe.MatchString(id) {
		out = append(out, "id must be 1-128 characters of letters, digits, _ . : -")
	}

	roomVal, hasRoom := m["room"]
	roomOK := !hasRoom || roomVal == nil
	if !roomOK {
		if rs, ok := roomVal.(string); ok && RoomRe.MatchString(rs) {
			roomOK = true
		}
	}
	if !roomOK {
		out = append(out, "room must be null or a lower-case room name")
	}

	thread, okThread := m["thread"].(string)
	if !okThread || thread == "" || utf16Len(thread) > MaxThreadLength || reWhitespace.MatchString(thread) {
		out = append(out, "thread must be 1-128 characters with no whitespace")
	}

	from, _ := m["from"].(string)
	if !AgentRe.MatchString(from) {
		out = append(out, "from must be an agent id")
	}

	to, _ := m["to"].(string)
	if !AgentRe.MatchString(to) && !RoomRe.MatchString(to) {
		out = append(out, "to must be an agent id, a role or a room name")
	}

	marker, _ := m["marker"].(string)
	if marker == "" || utf16Len(marker) > 64 || !MarkerBodyRe.MatchString(marker) {
		out = append(out, "marker must be upper-case words")
	}

	subject, okSubj := m["subject"].(string)
	if !okSubj || subject == "" || utf16Len(subject) > MaxSubjectLength || reCtrlChar.MatchString(subject) {
		out = append(out, "subject must be 1-200 characters on one line")
	}

	body, okBody := m["body"].(string)
	if !okBody {
		out = append(out, "body must be text")
	} else if reFooterLine.MatchString(body) {
		out = append(out, `body may not contain a line that starts with "bus-meta:" or "bus-id:"`)
	}

	if !validRefsValue(m["refs"]) {
		out = append(out, "refs must be a list of links with no whitespace")
	}

	rtVal, hasRT := m["reply_to"]
	rtOK := !hasRT || rtVal == nil
	if !rtOK {
		if rts, ok := rtVal.(string); ok && IDRe.MatchString(rts) {
			rtOK = true
		}
	}
	if !rtOK {
		out = append(out, "reply_to must be null or an id")
	}

	needs, _ := m["needs"].(string)
	if needs != "ack" && needs != "answer" && needs != "none" {
		out = append(out, "needs must be one of ack, answer, none")
	}

	ts, _ := m["ts"].(string)
	if _, ok := ParseTimestamp(ts); !ok {
		out = append(out, "ts must be an ISO 8601 time")
	}

	ttlVal, hasTTL := m["ttl"]
	ttlOK := !hasTTL || ttlVal == nil
	if !ttlOK {
		if f, ok := toFiniteNumber(ttlVal); ok && f > 0 {
			ttlOK = true
		}
	}
	if !ttlOK {
		out = append(out, "ttl must be null or a positive number of seconds")
	}

	if !validViaValue(m["via"]) {
		out = append(out, "via must be a list of adapter names")
	}

	if vVal, exists := m["v"]; exists && vVal != nil {
		vs, ok := vVal.(string)
		if !ok || !CommitRe.MatchString(vs) {
			out = append(out, "v must be absent, null or a commit (7-40 lower-case hex)")
		}
	}

	hasProto := false
	if pVal, exists := m["protocol"]; exists && pVal != nil {
		if validProtocolRef(pVal) {
			hasProto = true
		} else {
			out = append(out, "invalid protocol reference")
		}
	}

	if pfVal, exists := m["protocol_fields"]; exists && pfVal != nil {
		if !hasProto || !validProtocolFields(pfVal) {
			out = append(out, "invalid protocol_fields")
		}
	}

	if saVal, exists := m["session_auth"]; exists && saVal != nil {
		if !validSessionAuth(saVal) {
			out = append(out, "invalid session signature")
		}
	} else if exists && saVal == nil {
		out = append(out, "invalid session signature")
	}

	return out
}

func validRefsValue(v any) bool {
	if s, ok := v.([]string); ok {
		if len(s) > MaxRefsCount {
			return false
		}
		for _, item := range s {
			if utf16Len(item) == 0 || utf16Len(item) > MaxRefLength || !RefRe.MatchString(item) {
				return false
			}
		}
		return true
	}
	arr, ok := v.([]any)
	if !ok || len(arr) > MaxRefsCount {
		return false
	}
	for _, item := range arr {
		s, ok := item.(string)
		if !ok || utf16Len(s) == 0 || utf16Len(s) > MaxRefLength || !RefRe.MatchString(s) {
			return false
		}
	}
	return true
}

func validViaValue(v any) bool {
	if s, ok := v.([]string); ok {
		if len(s) > MaxViaCount {
			return false
		}
		for _, item := range s {
			if !AdapterNameRe.MatchString(item) {
				return false
			}
		}
		return true
	}
	arr, ok := v.([]any)
	if !ok || len(arr) > MaxViaCount {
		return false
	}
	for _, item := range arr {
		s, ok := item.(string)
		if !ok || !AdapterNameRe.MatchString(s) {
			return false
		}
	}
	return true
}

func toFiniteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func isSafeInteger(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), int64(n) >= -MaxSafeInteger && int64(n) <= MaxSafeInteger
	case int64:
		return n, n >= -MaxSafeInteger && n <= MaxSafeInteger
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		if n < -MaxSafeInteger || n > MaxSafeInteger {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		if f < -MaxSafeInteger || f > MaxSafeInteger {
			return 0, false
		}
		return int64(f), true
	default:
		return 0, false
	}
}

// ParseTimestamp uses the envelope wire formats. Zone-less times are read as UTC.
func ParseTimestamp(ts string) (time.Time, bool) {
	if ts == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if instant, err := time.Parse(layout, ts); err == nil {
			return instant, true
		}
	}
	return time.Time{}, false
}

func validProtocolRef(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 4 {
		return false
	}
	id, okID := m["id"].(string)
	rev, okRev := m["revision"].(string)
	dig, okDig := m["digest"].(string)
	seq, okSeq := isSafeInteger(m["sequence"])
	return okID && ProtocolIDRe.MatchString(id) &&
		okSeq && seq >= 0 &&
		okRev && Hex64Re.MatchString(rev) &&
		okDig && Hex64Re.MatchString(dig)
}

func validProtocolFields(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || len(m) > MaxProtocolFieldsCount {
		return false
	}
	for k, val := range m {
		if !ProtoFieldKey.MatchString(k) {
			return false
		}
		switch tv := val.(type) {
		case string:
			if utf16Len(tv) > MaxProtocolFieldStrLen {
				return false
			}
		case bool:
		case int, int64, float64, json.Number:
			if _, ok := isSafeInteger(tv); !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validSessionAuth(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 2 {
		return false
	}
	id, okID := m["id"].(string)
	sig, okSig := m["sig"].(string)
	return okID && Hex64Re.MatchString(id) && okSig && Ed25519SigRe.MatchString(sig)
}

// ToText formats env into wire text with optional footer mode.
func ToText(e *Envelope, opts ...TextOptions) string {
	mode := MetaFull
	if len(opts) > 0 {
		mode = opts[0].Meta
	}
	header := fmt.Sprintf("%s: %s %s", e.From, e.Marker, e.Subject)
	bodyPart := header
	if e.Body != "" {
		bodyPart = header + "\n" + e.Body
	}
	switch mode {
	case MetaNone:
		return bodyPart
	case MetaID:
		return bodyPart + "\n\nbus-id: " + e.ID
	default:
		return bodyPart + "\n\nbus-meta: " + formatBusMetaJSON(e)
	}
}

func formatBusMetaJSON(e *Envelope) string {
	type orderedKV struct {
		key string
		val any
	}
	refs := e.Refs
	if refs == nil {
		refs = []string{}
	}
	via := e.Via
	if via == nil {
		via = []string{}
	}
	var roomVal any
	if e.Room != nil {
		roomVal = *e.Room
	}
	var replyToVal any
	if e.ReplyTo != nil {
		replyToVal = *e.ReplyTo
	}
	var ttlVal any
	if e.TTL != nil {
		ttlVal = *e.TTL
	}
	pairs := []orderedKV{
		{"id", e.ID},
		{"room", roomVal},
		{"thread", e.Thread},
		{"to", e.To},
		{"refs", refs},
		{"reply_to", replyToVal},
		{"needs", e.Needs},
		{"ts", e.TS},
		{"ttl", ttlVal},
		{"via", via},
	}
	if e.Protocol != nil {
		pairs = append(pairs, orderedKV{"marker", e.Marker})
	}
	if e.V != nil {
		pairs = append(pairs, orderedKV{"v", *e.V})
	}
	if e.Protocol != nil {
		pairs = append(pairs, orderedKV{"protocol", e.Protocol})
	}
	if e.ProtocolFields != nil {
		pairs = append(pairs, orderedKV{"protocol_fields", e.ProtocolFields})
	}
	if e.SessionAuth != nil {
		pairs = append(pairs, orderedKV{"session_auth", e.SessionAuth})
	}

	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, kv := range pairs {
		if i > 0 {
			buf.WriteByte(',')
		}
		kBytes, _ := canonical.Bytes(kv.key, true)
		buf.Write(kBytes)
		buf.WriteByte(':')
		var vBytes []byte
		if kv.key == "protocol" {
			// ProtocolRef preserves struct field order cleanly without HTML escaping.
			vBytes, _ = marshalNoEscape(kv.val)
		} else if kv.key == "session_auth" {
			vBytes, _ = marshalNoEscape(kv.val)
		} else {
			vBytes, _ = canonical.Bytes(kv.val, true)
		}
		buf.Write(vBytes)
	}
	buf.WriteByte('}')
	return buf.String()
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ParseText parses formatted message text back into a validated Envelope.
func ParseText(text string, defaults ...ParseDefaults) (*Envelope, error) {
	var def ParseDefaults
	if len(defaults) > 0 {
		def = defaults[0]
	}
	normText := strings.ReplaceAll(text, "\r\n", "\n")
	if strings.TrimSpace(normText) == "" {
		return nil, errors.New("invalid_text", `first line must be "<sender>: <MARKER> <subject>"`)
	}

	lines := strings.Split(normText, "\n")
	var busMetaRaw map[string]any
	var busID string

	if len(lines) > 1 {
		last := lines[len(lines)-1]
		if strings.HasPrefix(last, "bus-meta:") {
			payload := strings.TrimSpace(strings.TrimPrefix(last, "bus-meta:"))
			decoded, err := canonical.DecodeRaw([]byte(payload))
			if err != nil {
				return nil, errors.New("invalid_envelope", "invalid bus-meta JSON")
			}
			m, ok := decoded.(map[string]any)
			if !ok || m == nil {
				return nil, errors.New("invalid_envelope", "bus-meta must be a JSON object")
			}
			busMetaRaw = canonical.DropUnsafeKeys(m).(map[string]any)
			lines = trimTrailingFooter(lines)
		} else if strings.HasPrefix(last, "bus-id:") {
			busID = strings.TrimSpace(strings.TrimPrefix(last, "bus-id:"))
			lines = trimTrailingFooter(lines)
		}
	}

	first := lines[0]
	colon := strings.Index(first, ": ")
	if colon <= 0 {
		return nil, errors.New("invalid_text", `first line must be "<sender>: <MARKER> <subject>"`)
	}
	from := first[:colon]
	rest := first[colon+2:]

	allowed := make([]string, 0, len(markers.DefaultMarkers)+len(def.Markers))
	seen := make(map[string]struct{})
	for _, m := range markers.DefaultMarkers {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			allowed = append(allowed, m)
		}
	}
	for _, m := range def.Markers {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			allowed = append(allowed, m)
		}
	}
	// Match longest marker first so "PROTOCOL CHANGE" takes precedence over shorter tokens.
	sort.Slice(allowed, func(i, j int) bool {
		if len(allowed[i]) != len(allowed[j]) {
			return len(allowed[i]) > len(allowed[j])
		}
		return allowed[i] < allowed[j]
	})

	var marker, subject string
	matched := false
	for _, candidate := range allowed {
		prefix := candidate + " "
		if strings.HasPrefix(rest, prefix) {
			marker = candidate
			subject = rest[len(prefix):]
			matched = true
			break
		}
	}
	if !matched {
		return nil, errors.New("invalid_text", "first line does not start with a known marker")
	}

	body := ""
	if len(lines) > 1 {
		body = strings.Join(lines[1:], "\n")
	}

	to := def.To
	if busMetaRaw != nil {
		if _, hasTo := busMetaRaw["to"]; hasTo {
			if ts, ok := busMetaRaw["to"].(string); ok {
				to = ts
			} else {
				// Preserve invalid non-string `to` so Validate returns `invalid_envelope`.
				return validateRawParsedMap(busMetaRaw, from, marker, subject, body, normText)
			}
		}
	}
	if to == "" {
		return nil, errors.New("invalid_text", "no recipient: the text has no bus-meta and no default `to` was given")
	}

	id := busID
	if busMetaRaw != nil {
		if mid, ok := busMetaRaw["id"].(string); ok && mid != "" {
			id = mid
		}
	}
	if id == "" {
		id = def.ID
	}
	if id == "" {
		id = "h-" + crypto.SHA256Hex([]byte(normText))[:32]
	}

	room := def.Room
	if busMetaRaw != nil {
		if rv, has := busMetaRaw["room"]; has {
			if rv == nil {
				room = nil
			} else if rs, ok := rv.(string); ok {
				room = &rs
			}
		}
		if mm, ok := busMetaRaw["marker"].(string); ok && mm != "" {
			marker = mm
		}
	}

	thread := def.Thread
	if busMetaRaw != nil {
		if tv, ok := busMetaRaw["thread"].(string); ok && tv != "" {
			thread = tv
		}
	}
	if thread == "" {
		thread = DefaultThread(subject)
	}

	needs := def.Needs
	if needs == "" {
		needs = "none"
	}
	if busMetaRaw != nil {
		if nv, ok := busMetaRaw["needs"].(string); ok {
			needs = nv
		}
	}

	var refs []string
	if busMetaRaw != nil {
		if rv, exists := busMetaRaw["refs"]; exists {
			refs = coerceStringSlice(rv)
		}
	}
	var via []string
	if busMetaRaw != nil {
		if vv, exists := busMetaRaw["via"]; exists {
			via = coerceStringSlice(vv)
		}
	}

	var replyTo *string
	if busMetaRaw != nil {
		if rtv, exists := busMetaRaw["reply_to"]; exists && rtv != nil {
			if rts, ok := rtv.(string); ok {
				replyTo = &rts
			}
		}
	}

	ts := def.TS
	if busMetaRaw != nil {
		if tsv, ok := busMetaRaw["ts"].(string); ok && tsv != "" {
			ts = tsv
		}
	}

	var ttl *float64
	if busMetaRaw != nil {
		if ttlv, exists := busMetaRaw["ttl"]; exists && ttlv != nil {
			if f, ok := toFiniteNumber(ttlv); ok {
				ttl = &f
			}
		}
	}

	var v *string
	if busMetaRaw != nil {
		if vv, exists := busMetaRaw["v"]; exists && vv != nil {
			if vs, ok := vv.(string); ok {
				v = &vs
			} else {
				return validateRawParsedMap(busMetaRaw, from, marker, subject, body, normText)
			}
		}
	}

	var proto *ProtocolRef
	if busMetaRaw != nil {
		if pv, exists := busMetaRaw["protocol"]; exists && pv != nil {
			if !validProtocolRef(pv) {
				return validateRawParsedMap(busMetaRaw, from, marker, subject, body, normText)
			}
			pm := pv.(map[string]any)
			seq, _ := isSafeInteger(pm["sequence"])
			proto = &ProtocolRef{
				ID:       pm["id"].(string),
				Sequence: int(seq),
				Revision: pm["revision"].(string),
				Digest:   pm["digest"].(string),
			}
		}
	}

	var pf map[string]any
	if busMetaRaw != nil {
		if pfv, exists := busMetaRaw["protocol_fields"]; exists && pfv != nil {
			if !validProtocolFields(pfv) {
				return validateRawParsedMap(busMetaRaw, from, marker, subject, body, normText)
			}
			rawPF := pfv.(map[string]any)
			pf = make(map[string]any, len(rawPF))
			for k, val := range rawPF {
				if jn, ok := val.(json.Number); ok {
					if f, err := jn.Float64(); err == nil {
						pf[k] = f
						continue
					}
				}
				pf[k] = val
			}
		}
	}

	var sa *SessionAuth
	if busMetaRaw != nil {
		if sav, exists := busMetaRaw["session_auth"]; exists {
			if !validSessionAuth(sav) {
				return validateRawParsedMap(busMetaRaw, from, marker, subject, body, normText)
			}
			sm := sav.(map[string]any)
			sa = &SessionAuth{
				ID:  sm["id"].(string),
				Sig: sm["sig"].(string),
			}
		}
	}

	return CreateEnvelope(CreateInput{
		ID:             id,
		Room:           room,
		Thread:         thread,
		From:           from,
		To:             to,
		Marker:         marker,
		Subject:        subject,
		Body:           body,
		Refs:           refs,
		ReplyTo:        replyTo,
		Needs:          needs,
		TS:             ts,
		TTL:            ttl,
		Via:            via,
		V:              v,
		Protocol:       proto,
		ProtocolFields: pf,
		SessionAuth:    sa,
	})
}

func validateRawParsedMap(meta map[string]any, from, marker, subject, body, normText string) (*Envelope, error) {
	m := map[string]any{
		"id":      "h-" + crypto.SHA256Hex([]byte(normText))[:32],
		"room":    nil,
		"thread":  DefaultThread(subject),
		"from":    from,
		"to":      nil,
		"marker":  marker,
		"subject": subject,
		"body":    body,
		"refs":    []any{},
		"reply_to": nil,
		"needs":   "none",
		"ts":      time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"ttl":     nil,
		"via":     []any{},
	}
	for k, val := range meta {
		m[k] = val
	}
	return nil, Validate(m)
}

func trimTrailingFooter(lines []string) []string {
	lines = lines[:len(lines)-1]
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func coerceStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Unused helper retained for ASCII control checks in person parsing.
func isStripControlRune(r rune) bool {
	return (r >= 0x00 && r <= 0x08) || r == 0x0b || r == 0x0c || (r >= 0x0e && r <= 0x1f) || r == 0x7f
}

// ParseSafeInt parses base-10 non-negative integer strings cleanly.
func parseUintString(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return 0, false
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}
