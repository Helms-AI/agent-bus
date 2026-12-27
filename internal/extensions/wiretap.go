package extensions

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

const (
	WiretapFormatJSON     = "json"
	WiretapFormatProtobuf = "protobuf"

	maxWiretapProtoFrameBytes = 16 * 1024 * 1024
	maxWiretapJSONLineBytes   = 16 * 1024 * 1024
)

var WiretapKinds = []string{"post", "create", "update", "members", "archive", "protocol", "binding", "runtime", "presence"}

// WiretapOptions configures NewWiretapExtension.
type WiretapOptions struct {
	VerifyEnvelope func(*envelope.Envelope) bool
	Name           string
	Mode           string
	Path           string
	Format         string // "" / "json" (NDJSON) or "protobuf" (length-prefixed AB2 frames)
	OnRecord       func(record map[string]any) error
	IncludeKinds   []string
	MaxEvents      int
	Rooms          []string
	Markers        []string
	Enabled        *bool
}

// WiretapExtension projects secret-scrubbed canonical backbone events to an NDJSON or Protobuf v2 sink file and/or callback.
type WiretapExtension struct {
	verifyEnvelope func(*envelope.Envelope) bool
	mu             sync.Mutex
	name           string
	mode           string
	format         string
	enabled        bool
	rooms          []string
	markers        []string
	sinkPath       string
	onRecord       func(record map[string]any) error
	includeKinds   []string
	maxEvents      int
	seen           map[string]struct{}
	seenOrder      []string
	records        []map[string]any
	writtenCount   int

	// Runtime traffic shares the general dedupe cache. Keep the last page
	// of stream keys independent so a busy runtime cannot evict a replay.
	replayKeys        [defaultBatchSize]string
	replayNext        int
	recoverAfterWrite bool
}

func normalizeWiretapFormat(name, raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	switch f {
	case "", WiretapFormatJSON:
		return WiretapFormatJSON, nil
	case WiretapFormatProtobuf:
		return WiretapFormatProtobuf, nil
	default:
		return "", buserr.New("bad_config", fmt.Sprintf("wiretap extension %q invalid format %q (expected json or protobuf)", name, raw))
	}
}

// NewWiretapExtension constructs a read-only WiretapExtension (mode must be tap).
func NewWiretapExtension(opts WiretapOptions) (*WiretapExtension, error) {
	name := opts.Name
	if name == "" {
		name = "wiretap"
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeTap
	}
	if mode != ModeTap {
		return nil, buserr.New("bad_config", fmt.Sprintf("wiretap extension %q only supports mode tap", name))
	}
	format, err := normalizeWiretapFormat(name, opts.Format)
	if err != nil {
		return nil, err
	}
	if opts.IncludeKinds != nil {
		for _, k := range opts.IncludeKinds {
			if !slices.Contains(WiretapKinds, k) {
				return nil, buserr.New("bad_config", fmt.Sprintf("wiretap invalid include_kind %q", k))
			}
		}
	}
	maxEv := opts.MaxEvents
	if maxEv == 0 {
		maxEv = 2000
	}
	enabled := true
	if opts.Enabled != nil {
		enabled = *opts.Enabled
	}
	upperMarkers := make([]string, len(opts.Markers))
	for i, m := range opts.Markers {
		upperMarkers[i] = strings.ToUpper(m)
	}
	w := &WiretapExtension{
		name:           name,
		verifyEnvelope: opts.VerifyEnvelope,
		mode:           mode,
		format:         format,
		enabled:        enabled,
		rooms:          slices.Clone(opts.Rooms),
		markers:        upperMarkers,
		sinkPath:       opts.Path,
		onRecord:       opts.OnRecord,
		includeKinds:   slices.Clone(opts.IncludeKinds),
		maxEvents:      maxEv,
		seen:           make(map[string]struct{}),
	}
	if err := CheckExtension(w); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *WiretapExtension) Name() string          { return w.name }
func (w *WiretapExtension) Type() string          { return "wiretap" }
func (w *WiretapExtension) Mode() string          { return w.mode }
func (w *WiretapExtension) Enabled() bool         { return w.enabled }
func (w *WiretapExtension) RoomFilters() []string { return w.rooms }
func (w *WiretapExtension) MarkerFilters() []string {
	return w.markers
}
func (w *WiretapExtension) Capabilities() Capabilities {
	return Capabilities{Rooms: true, Tap: true, UIEnhance: true}
}

// Format returns the configured wiretap sink format ("json" or "protobuf").
func (w *WiretapExtension) Format() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.format
}

// SetFormat updates and validates the wiretap sink format ("", "json", or "protobuf").
func (w *WiretapExtension) SetFormat(format string) error {
	norm, err := normalizeWiretapFormat(w.name, format)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.format = norm
	w.mu.Unlock()
	return nil
}

func (w *WiretapExtension) remember(key string) {
	if key == "" {
		return
	}
	if _, ok := w.seen[key]; ok {
		return
	}
	w.seen[key] = struct{}{}
	w.seenOrder = append(w.seenOrder, key)
	if strings.HasPrefix(key, "seq:") && w.replayableFileLocked() {
		w.replayKeys[w.replayNext] = key
		w.replayNext = (w.replayNext + 1) % len(w.replayKeys)
	}
	capLimit := w.maxEvents * 2
	if capLimit < 4096 {
		capLimit = 4096
	}
	for len(w.seenOrder) > capLimit {
		old := w.seenOrder[0]
		w.seenOrder = w.seenOrder[1:]
		delete(w.seen, old)
	}
}

// A replay must not repeat a callback or rely on an in-memory sink.
func (w *WiretapExtension) replayableFile() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.replayableFileLocked()
}

func (w *WiretapExtension) replayableFileLocked() bool {
	return w.sinkPath != "" && w.onRecord == nil && w.format == WiretapFormatJSON
}

func (w *WiretapExtension) Start(ctx context.Context, _ ExtensionContext) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.recoverSinkLocked(ctx)
}

func (w *WiretapExtension) recoverSinkLocked(ctx context.Context) error {
	if w.sinkPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(w.sinkPath), 0o700); err != nil {
		return err
	}
	file, err := os.Open(w.sinkPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	header, _ := reader.Peek(8)
	if w.format == WiretapFormatProtobuf || isProtobufSinkData(header) {
		data, err := io.ReadAll(reader)
		if err != nil {
			return err
		}
		w.recoverProtobufSeenLocked(data)
		return nil
	}
	if err := w.recoverJSONSeenLocked(ctx, reader); err != nil {
		return err
	}
	// Preserve the byte offset of readers already following the file. A
	// complete last record needs a delimiter even if replay skips its key.
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	var last [1]byte
	if _, err := file.ReadAt(last[:], info.Size()-1); err != nil || last[0] == '\n' {
		return err
	}
	out, err := os.OpenFile(w.sinkPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = out.WriteString("\n")
	return errors.Join(err, out.Close())
}

// Decode just the idempotency key. A float64 loses adjacent stream sequence
// numbers above 2^53, and reading the whole log makes restarts grow with age.
type wiretapRecordKey struct {
	Seq      *uint64 `json:"seq"`
	Kind     string  `json:"kind"`
	ID       string  `json:"id"`
	Envelope struct {
		ID string `json:"id"`
	} `json:"envelope"`
}

func (w *WiretapExtension) recoverJSONSeenLocked(ctx context.Context, reader io.Reader) error {
	lines := bufio.NewScanner(reader)
	lines.Buffer(nil, maxWiretapJSONLineBytes)
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var key wiretapRecordKey
		if json.Unmarshal(lines.Bytes(), &key) != nil {
			continue
		}
		switch {
		case key.Seq != nil:
			w.remember(fmt.Sprintf("seq:%d", *key.Seq))
		case key.Kind == "post" && key.Envelope.ID != "":
			w.remember("post:" + key.Envelope.ID)
		case key.Kind == "runtime" && key.ID != "":
			w.remember("evt:" + key.ID)
		}
	}
	return lines.Err()
}

func (w *WiretapExtension) recoverProtobufSeenLocked(data []byte) {
	codec := wire.NewProtobufV2Codec()
	off := 0
	for off+4 <= len(data) {
		frameLen := binary.BigEndian.Uint32(data[off : off+4])
		off += 4
		if frameLen == 0 || int(frameLen) > maxWiretapProtoFrameBytes || len(data)-off < int(frameLen) {
			break
		}
		frame := data[off : off+int(frameLen)]
		off += int(frameLen)
		pbEv, err := codec.UnmarshalBackboneEvent(frame)
		if err != nil || pbEv == nil {
			continue
		}
		if pbEv.Seq > 0 {
			w.remember(fmt.Sprintf("seq:%d", pbEv.Seq))
		} else if post := pbEv.GetPost(); post != nil && post.Envelope != nil && post.Envelope.Id != "" {
			w.remember("post:" + post.Envelope.Id)
		} else if rt := pbEv.GetRuntime(); rt != nil && rt.Id != "" {
			w.remember("evt:" + rt.Id)
		}
	}
}

func projectTapRecord(ev BackboneEvent) map[string]any {
	clean := ScrubEvent(ev)
	ts := clean.TS
	if ts == "" {
		ts = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	src := clean.Source
	if src == "" {
		src = "nats"
	}
	rec := map[string]any{
		"v":      1,
		"seq":    clean.Seq,
		"cursor": nullIfEmpty(clean.Cursor),
		"kind":   clean.Kind,
		"ts":     ts,
		"source": src,
	}
	switch clean.Kind {
	case "post":
		if clean.Envelope != nil {
			b, _ := json.Marshal(clean.Envelope)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			rec["envelope"] = secrets.RedactDeep(m)
		}
		if clean.Targets != nil {
			rec["targets"] = slices.Clone(clean.Targets)
		}
	case "create":
		if clean.Room != nil {
			rec["room"] = secrets.RedactDeep(clean.Room)
		}
	case "update":
		rec["name"] = clean.Name
		ch := clean.Changes
		if ch == nil {
			ch = map[string]any{}
		}
		rec["changes"] = secrets.RedactDeep(ch)
	case "members":
		rec["name"] = clean.Name
		ch := clean.Changes
		if ch == nil {
			ch = []any{}
		}
		rec["changes"] = secrets.RedactDeep(ch)
	case "archive":
		rec["name"] = clean.Name
		at := clean.At
		if at == "" {
			at = ts
		}
		rec["at"] = at
	case "protocol":
		rec["previous"] = clean.Previous
		rec["ref"] = secrets.RedactDeep(clean.Ref)
	case "binding":
		rec["endpoint"] = clean.Endpoint
		rec["principal"] = clean.Principal
	case "runtime":
		rec["id"] = nullIfEmpty(clean.ID)
		rec["event_type"] = nullIfEmpty(clean.EventType)
		tier := clean.Tier
		if tier == "" {
			tier = "runtime"
		}
		rec["tier"] = tier
		rec["actor"] = clean.Actor
		d := clean.Data
		if d == nil {
			d = map[string]any{}
		}
		rec["data"] = secrets.RedactDeep(d)
	case "presence":
		d := clean.Data
		if d == nil {
			d = map[string]any{}
		}
		redacted, _ := secrets.RedactDeep(d).(map[string]any)
		for _, k := range []string{"address", "actor_kind", "room", "state", "expires_at"} {
			if v, ok := redacted[k]; ok {
				rec[k] = v
			}
		}
	default:
		rec["data"] = secrets.RedactDeep(cloneEventJSON(clean))
	}
	return rec
}

func (w *WiretapExtension) appendFrameLocked(dst io.Writer, data []byte) error {
	n, err := dst.Write(data)
	if n < len(data) && err == nil {
		err = io.ErrShortWrite
	}
	// A short write may have committed all but the newline. Recover the
	// exact key before retrying, just as after a process restart.
	w.recoverAfterWrite = err != nil && n > 0 && w.format == WiretapFormatJSON
	return err
}

func (w *WiretapExtension) OnEvent(ctx context.Context, ev BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	if ev.Kind == "" {
		return nil, buserr.New("bad_extension", "wiretap event must have a kind")
	}
	if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, w.name) {
		return map[string]any{"skipped": true, "reason": "loop"}, nil
	}
	if w.includeKinds != nil && !slices.Contains(w.includeKinds, ev.Kind) {
		return map[string]any{"skipped": true, "reason": "kind_filtered"}, nil
	}
	key := eventDedupeKey(ev)
	w.mu.Lock()
	if w.recoverAfterWrite {
		if err := w.recoverSinkLocked(ctx); err != nil {
			w.mu.Unlock()
			return nil, buserr.Wrap("sink_unavailable", "cannot recover wiretap sink", err)
		}
		w.recoverAfterWrite = false
	}
	if key != "" {
		if _, dup := w.seen[key]; dup || (ev.Seq != nil && slices.Contains(w.replayKeys[:], key)) {
			w.mu.Unlock()
			return map[string]any{"skipped": true, "duplicate": true}, nil
		}
	}
	record := projectTapRecord(ev)
	if ev.Kind == "post" && ev.Envelope != nil && w.verifyEnvelope != nil && w.verifyEnvelope(ev.Envelope) {
		record["signature_verified"] = true
	}
	if w.sinkPath != "" {
		_ = os.MkdirAll(filepath.Dir(w.sinkPath), 0o700)
		var b []byte
		if w.format == WiretapFormatProtobuf {
			pbEv, pErr := backboneEventToProtoScrubbed(ev)
			if pErr != nil {
				w.mu.Unlock()
				return nil, pErr
			}
			payload, mErr := wire.NewProtobufV2Codec().MarshalBackboneEvent(pbEv)
			if mErr != nil {
				w.mu.Unlock()
				return nil, mErr
			}
			b = make([]byte, 4+len(payload))
			binary.BigEndian.PutUint32(b[:4], uint32(len(payload)))
			copy(b[4:], payload)
		} else {
			b, _ = json.Marshal(record)
			b = append(b, '\n')
		}
		fd, err := os.OpenFile(w.sinkPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			w.mu.Unlock()
			return nil, buserr.Wrap("sink_unavailable", "cannot append wiretap sink", err)
		}
		wErr := w.appendFrameLocked(fd, b)
		_ = fd.Close()
		if wErr != nil {
			w.mu.Unlock()
			return nil, buserr.Wrap("sink_unavailable", "cannot write wiretap sink", wErr)
		}
	}
	if w.maxEvents > 0 {
		w.records = append(w.records, record)
		if len(w.records) > w.maxEvents {
			w.records = w.records[len(w.records)-w.maxEvents:]
		}
	}
	w.writtenCount++
	w.remember(key)
	cb := w.onRecord
	w.mu.Unlock()

	if cb != nil {
		if err := cb(record); err != nil {
			return nil, err
		}
	}
	return map[string]any{"tapped": true, "seq": record["seq"], "kind": ev.Kind}, nil
}

// ReadSink reads the NDJSON or Protobuf v2 sink file, or the in-memory ring buffer.
func (w *WiretapExtension) ReadSink() ([]map[string]any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sinkPath == "" {
		out := make([]map[string]any, len(w.records))
		copy(out, w.records)
		return out, nil
	}
	b, err := os.ReadFile(w.sinkPath)
	if os.IsNotExist(err) {
		out := make([]map[string]any, len(w.records))
		copy(out, w.records)
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	if w.format == WiretapFormatProtobuf || isProtobufSinkData(b) {
		return readProtobufSink(b)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (w *WiretapExtension) PollInbound(context.Context, ExtensionContext) (*InboundPollResult, error) {
	return &InboundPollResult{}, nil
}
func (w *WiretapExtension) AckInbound(context.Context, []InboundItem, ExtensionContext) error {
	return nil
}
func (w *WiretapExtension) NackInbound(context.Context, InboundItem, error, ExtensionContext) error {
	return nil
}
func (w *WiretapExtension) OnPause(context.Context, ExtensionContext) error  { return nil }
func (w *WiretapExtension) OnResume(context.Context, ExtensionContext) error { return nil }
func (w *WiretapExtension) Stop(context.Context) error                       { return nil }

func (w *WiretapExtension) Health(context.Context) (map[string]any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	res := map[string]any{
		"ok":           true,
		"mode":         w.mode,
		"format":       w.format,
		"capabilities": w.Capabilities(),
		"written":      w.writtenCount,
	}
	if w.sinkPath != "" {
		res["path"] = w.sinkPath
	}
	return res, nil
}

func isProtobufSinkData(data []byte) bool {
	return len(data) >= 8 && wire.IsProtobufV2(data[4:8])
}

func readProtobufSink(data []byte) ([]map[string]any, error) {
	codec := wire.NewProtobufV2Codec()
	var out []map[string]any
	off := 0
	for off < len(data) {
		if len(data)-off < 4 {
			return nil, buserr.New("bad_event", "truncated wiretap protobuf frame length header")
		}
		frameLen := binary.BigEndian.Uint32(data[off : off+4])
		off += 4
		if frameLen == 0 || int(frameLen) > maxWiretapProtoFrameBytes {
			return nil, buserr.New("bad_event", fmt.Sprintf("invalid wiretap protobuf frame length %d", frameLen))
		}
		if len(data)-off < int(frameLen) {
			return nil, buserr.New("bad_event", "truncated wiretap protobuf frame body")
		}
		frame := data[off : off+int(frameLen)]
		off += int(frameLen)
		pbEv, err := codec.UnmarshalBackboneEvent(frame)
		if err != nil {
			return nil, err
		}
		out = append(out, tapRecordFromProto(pbEv))
	}
	return out, nil
}

func tapRecordFromProto(pbEv *agentbusv2.BackboneEvent) map[string]any {
	rec := wire.BackboneEventToMap(pbEv)
	if rec == nil {
		return map[string]any{}
	}
	if envObj, ok := rec["envelope"].(*envelope.Envelope); ok && envObj != nil {
		rec["envelope"] = envelopeToMap(envObj)
	}
	return rec
}

func envelopeToMap(e *envelope.Envelope) map[string]any {
	if e == nil {
		return nil
	}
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
	refs := e.Refs
	if refs == nil {
		refs = []string{}
	}
	via := e.Via
	if via == nil {
		via = []string{}
	}
	m := map[string]any{
		"id":       e.ID,
		"room":     room,
		"thread":   e.Thread,
		"from":     e.From,
		"to":       e.To,
		"marker":   e.Marker,
		"subject":  e.Subject,
		"body":     e.Body,
		"refs":     refs,
		"reply_to": replyTo,
		"needs":    e.Needs,
		"ts":       e.TS,
		"ttl":      ttl,
		"via":      via,
	}
	if e.V != nil {
		m["v"] = *e.V
	}
	if e.Protocol != nil {
		m["protocol"] = map[string]any{
			"id":       e.Protocol.ID,
			"sequence": e.Protocol.Sequence,
			"revision": e.Protocol.Revision,
			"digest":   e.Protocol.Digest,
		}
	}
	if len(e.ProtocolFields) > 0 {
		m["protocol_fields"] = e.ProtocolFields
	}
	if e.SessionAuth != nil {
		m["session_auth"] = map[string]any{
			"id":  e.SessionAuth.ID,
			"sig": e.SessionAuth.Sig,
		}
	}
	return m
}

func backboneEventToProtoScrubbed(ev BackboneEvent) (*agentbusv2.BackboneEvent, error) {
	clean := ScrubEvent(ev)
	ts := clean.TS
	if ts == "" {
		ts = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	src := clean.Source
	if src == "" {
		src = "nats"
	}
	var seq uint64
	if clean.Seq != nil {
		seq = *clean.Seq
	}
	pb := &agentbusv2.BackboneEvent{
		V:      1,
		Seq:    seq,
		Cursor: clean.Cursor,
		Ts:     ts,
		Source: src,
	}
	if parsedT, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		pb.TsUnixNs = parsedT.UTC().UnixNano()
	}

	switch clean.Kind {
	case "post":
		var envProto *agentbusv2.Envelope
		if clean.Envelope != nil {
			scrubbed := clean.Envelope.Clone()
			scrubbed.Subject = secrets.ScrubText(scrubbed.Subject)
			scrubbed.Body = secrets.ScrubText(scrubbed.Body)
			scrubbed.Thread = secrets.ScrubText(scrubbed.Thread)
			for i, r := range scrubbed.Refs {
				scrubbed.Refs[i] = secrets.ScrubText(r)
			}
			if scrubbed.ProtocolFields != nil {
				if rm, ok := secrets.RedactDeep(scrubbed.ProtocolFields).(map[string]any); ok {
					scrubbed.ProtocolFields = rm
				}
			}
			envProto = wire.EnvelopeToProto(scrubbed)
		}
		pb.Body = &agentbusv2.BackboneEvent_Post{
			Post: &agentbusv2.PostEvent{
				Envelope: envProto,
				Targets:  slices.Clone(clean.Targets),
			},
		}
	case "create":
		pb.Body = &agentbusv2.BackboneEvent_CreateRoom{
			CreateRoom: &agentbusv2.CreateRoomEvent{
				Room: roomMapToProto(clean.Room),
			},
		}
	case "update":
		chProto := &agentbusv2.RoomUpdateChanges{}
		if chMap, ok := clean.Changes.(map[string]any); ok {
			if p, ok := chMap["purpose"].(string); ok {
				sc := secrets.ScrubText(p)
				chProto.Purpose = &sc
			}
			if sub, hasSub := chMap["subject"]; hasSub {
				if sub == nil {
					chProto.ClearSubject = true
				} else if s, ok := sub.(string); ok {
					sc := secrets.ScrubText(s)
					chProto.Subject = &sc
				}
			}
			if rawRefs, hasRefs := chMap["refs"]; hasRefs {
				chProto.ReplaceRefs = true
				refs := strSliceVal(rawRefs)
				for i, r := range refs {
					refs[i] = secrets.ScrubText(r)
				}
				chProto.Refs = refs
			}
		}
		pb.Body = &agentbusv2.BackboneEvent_UpdateRoom{
			UpdateRoom: &agentbusv2.UpdateRoomEvent{
				Name:    secrets.ScrubText(clean.Name),
				Changes: chProto,
			},
		}
	case "members":
		pb.Body = &agentbusv2.BackboneEvent_Members{
			Members: &agentbusv2.MembersEvent{
				Name:    secrets.ScrubText(clean.Name),
				Changes: memberChangesToProto(clean.Changes),
			},
		}
	case "archive":
		at := clean.At
		if at == "" {
			at = ts
		}
		pb.Body = &agentbusv2.BackboneEvent_ArchiveRoom{
			ArchiveRoom: &agentbusv2.ArchiveRoomEvent{
				Name: secrets.ScrubText(clean.Name),
				At:   at,
			},
		}
	case "protocol":
		pb.Body = &agentbusv2.BackboneEvent_ProtocolBarrier{
			ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{
				Previous: secrets.ScrubText(strVal(clean.Previous)),
				Ref:      protocolRefAnyToProto(clean.Ref),
			},
		}
	case "binding":
		pb.Body = &agentbusv2.BackboneEvent_Binding{
			Binding: &agentbusv2.BindingEvent{
				Endpoint:  secrets.ScrubText(strVal(clean.Endpoint)),
				Principal: secrets.ScrubText(strVal(clean.Principal)),
			},
		}
	case "runtime":
		tier := clean.Tier
		if tier == "" {
			tier = "runtime"
		}
		actor := ""
		if clean.Actor != nil {
			actor = secrets.ScrubText(*clean.Actor)
		}
		dataObj := clean.Data
		if dataObj == nil {
			dataObj = map[string]any{}
		}
		dataBytes, _ := json.Marshal(secrets.RedactDeep(dataObj))
		pb.Body = &agentbusv2.BackboneEvent_Runtime{
			Runtime: &agentbusv2.RuntimeEvent{
				Id:        clean.ID,
				EventType: clean.EventType,
				Tier:      tier,
				Actor:     actor,
				DataJson:  string(dataBytes),
			},
		}
	default:
		dataBytes, _ := json.Marshal(secrets.RedactDeep(cloneEventJSON(clean)))
		pb.Body = &agentbusv2.BackboneEvent_Runtime{
			Runtime: &agentbusv2.RuntimeEvent{
				Id:        clean.ID,
				EventType: clean.Kind,
				Tier:      "custom",
				DataJson:  string(dataBytes),
			},
		}
	}
	return pb, nil
}

func roomMapToProto(rm map[string]any) *agentbusv2.Room {
	if rm == nil {
		return nil
	}
	out := &agentbusv2.Room{
		Name:      secrets.ScrubText(strVal(rm["name"])),
		Owner:     secrets.ScrubText(strVal(rm["owner"])),
		Purpose:   secrets.ScrubText(strVal(rm["purpose"])),
		Private:   boolVal(rm["private"]),
		State:     wire.RoomStateToProto(strVal(rm["state"])),
		CreatedAt: strVal(rm["created_at"]),
	}
	if s, ok := rm["subject"].(string); ok {
		sc := secrets.ScrubText(s)
		out.Subject = &sc
	}
	if s, ok := rm["archived_at"].(string); ok && s != "" {
		out.ArchivedAt = &s
		if parsedT, err := time.Parse(time.RFC3339Nano, s); err == nil {
			out.ArchivedUnixNs = parsedT.UTC().UnixNano()
		}
	}
	if out.CreatedAt != "" {
		if parsedT, err := time.Parse(time.RFC3339Nano, out.CreatedAt); err == nil {
			out.CreatedUnixNs = parsedT.UTC().UnixNano()
		}
	}
	if refs := strSliceVal(rm["refs"]); len(refs) > 0 {
		scrubbed := make([]string, len(refs))
		for i, r := range refs {
			scrubbed[i] = secrets.ScrubText(r)
		}
		out.Refs = scrubbed
	}
	return out
}

func memberChangesToProto(raw any) []*agentbusv2.MemberChange {
	var out []*agentbusv2.MemberChange
	add := func(addr, status string) {
		if addr != "" && status != "" {
			out = append(out, &agentbusv2.MemberChange{
				Address: secrets.ScrubText(addr),
				Status:  secrets.ScrubText(status),
			})
		}
	}
	switch v := raw.(type) {
	case [][]string:
		for _, pair := range v {
			if len(pair) >= 2 {
				add(pair[0], pair[1])
			}
		}
	case []any:
		for _, item := range v {
			switch it := item.(type) {
			case []any:
				if len(it) >= 2 {
					add(strVal(it[0]), strVal(it[1]))
				}
			case []string:
				if len(it) >= 2 {
					add(it[0], it[1])
				}
			case map[string]any:
				add(strVal(it["address"]), strVal(it["status"]))
			}
		}
	}
	return out
}

func protocolRefAnyToProto(raw any) *agentbusv2.ProtocolRef {
	switch v := raw.(type) {
	case *envelope.ProtocolRef:
		return wire.ProtocolRefToProto(v)
	case map[string]any:
		var seq uint64
		switch sv := v["sequence"].(type) {
		case uint64:
			seq = sv
		case int:
			if sv > 0 {
				seq = uint64(sv)
			}
		case int64:
			if sv > 0 {
				seq = uint64(sv)
			}
		case float64:
			if sv > 0 {
				seq = uint64(sv)
			}
		case json.Number:
			if n, err := sv.Int64(); err == nil && n > 0 {
				seq = uint64(n)
			}
		}
		return &agentbusv2.ProtocolRef{
			Id:       strVal(v["id"]),
			Sequence: seq,
			Revision: strVal(v["revision"]),
			Digest:   strVal(v["digest"]),
		}
	default:
		return nil
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
