// Package wire implements Agent Bus wire codecs (JSON v1 and Protobuf v2),
// strongly-typed domain <-> Protobuf converters, and verify-before-parse
// Ed25519 SignedFrame / NKeys Curve SealedFrame primitives.
package wire

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

const isoTimeLayout = "2006-01-02T15:04:05.000Z"

// NeedsToProto converts a canonical envelope needs string into its Protobuf enum.
func NeedsToProto(s string) agentbusv2.Needs {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none":
		return agentbusv2.Needs_NEEDS_NONE
	case "ack":
		return agentbusv2.Needs_NEEDS_ACK
	case "answer":
		return agentbusv2.Needs_NEEDS_ANSWER
	default:
		return agentbusv2.Needs_NEEDS_UNSPECIFIED
	}
}

// NeedsFromProto converts a Protobuf Needs enum into its canonical string value.
func NeedsFromProto(n agentbusv2.Needs) string {
	switch n {
	case agentbusv2.Needs_NEEDS_NONE:
		return "none"
	case agentbusv2.Needs_NEEDS_ACK:
		return "ack"
	case agentbusv2.Needs_NEEDS_ANSWER:
		return "answer"
	default:
		return ""
	}
}

// RoomStateToProto converts a canonical room state string into its Protobuf enum.
func RoomStateToProto(s string) agentbusv2.RoomState {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "open":
		return agentbusv2.RoomState_ROOM_STATE_OPEN
	case "archived":
		return agentbusv2.RoomState_ROOM_STATE_ARCHIVED
	default:
		return agentbusv2.RoomState_ROOM_STATE_UNSPECIFIED
	}
}

// RoomStateFromProto converts a Protobuf RoomState enum into its canonical string value.
func RoomStateFromProto(s agentbusv2.RoomState) string {
	switch s {
	case agentbusv2.RoomState_ROOM_STATE_OPEN:
		return "open"
	case agentbusv2.RoomState_ROOM_STATE_ARCHIVED:
		return "archived"
	default:
		return ""
	}
}

// WireCodecToProto converts a wire codec name into its Protobuf WireCodecKind enum.
func WireCodecToProto(s string) agentbusv2.WireCodecKind {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case CodecJSONV1:
		return agentbusv2.WireCodecKind_WIRE_CODEC_KIND_JSON_V1
	case CodecProtobufV2:
		return agentbusv2.WireCodecKind_WIRE_CODEC_KIND_PROTOBUF_V2
	default:
		return agentbusv2.WireCodecKind_WIRE_CODEC_KIND_UNSPECIFIED
	}
}

// WireCodecFromProto converts a Protobuf WireCodecKind enum into its canonical codec name.
func WireCodecFromProto(k agentbusv2.WireCodecKind) string {
	switch k {
	case agentbusv2.WireCodecKind_WIRE_CODEC_KIND_JSON_V1:
		return CodecJSONV1
	case agentbusv2.WireCodecKind_WIRE_CODEC_KIND_PROTOBUF_V2:
		return CodecProtobufV2
	default:
		return ""
	}
}

// FieldValueToProto converts a typed protocol_fields value (string, safe integer, or bool)
// into a Protobuf FieldValue.
func FieldValueToProto(v any) (*agentbusv2.FieldValue, error) {
	switch tv := v.(type) {
	case string:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_StringValue{StringValue: tv},
		}, nil
	case bool:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_BoolValue{BoolValue: tv},
		}, nil
	case int:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case int8:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case int16:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case int32:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case int64:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: tv},
		}, nil
	case uint:
		if uint64(tv) > math.MaxInt64 {
			return nil, buserr.New("invalid_envelope", "protocol_fields integer exceeds int64 range")
		}
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case uint8:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case uint16:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case uint32:
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case uint64:
		if tv > math.MaxInt64 {
			return nil, buserr.New("invalid_envelope", "protocol_fields integer exceeds int64 range")
		}
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) || math.Trunc(tv) != tv || tv < -envelope.MaxSafeInteger || tv > envelope.MaxSafeInteger {
			return nil, buserr.New("invalid_envelope", "protocol_fields numeric value must be a safe integer")
		}
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)},
		}, nil
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			if n < -envelope.MaxSafeInteger || n > envelope.MaxSafeInteger {
				return nil, buserr.New("invalid_envelope", "protocol_fields numeric value must be a safe integer")
			}
			return &agentbusv2.FieldValue{
				Value: &agentbusv2.FieldValue_IntValue{IntValue: n},
			}, nil
		}
		f, err := tv.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < -envelope.MaxSafeInteger || f > envelope.MaxSafeInteger {
			return nil, buserr.New("invalid_envelope", "protocol_fields numeric value must be a safe integer")
		}
		return &agentbusv2.FieldValue{
			Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(f)},
		}, nil
	default:
		return nil, buserr.New("invalid_envelope", fmt.Sprintf("unsupported protocol_fields value type %T", v))
	}
}

// FieldValueFromProto converts a Protobuf FieldValue back to string, int64, bool, or nil.
func FieldValueFromProto(fv *agentbusv2.FieldValue) any {
	if fv == nil {
		return nil
	}
	switch v := fv.Value.(type) {
	case *agentbusv2.FieldValue_StringValue:
		return v.StringValue
	case *agentbusv2.FieldValue_IntValue:
		return v.IntValue
	case *agentbusv2.FieldValue_BoolValue:
		return v.BoolValue
	default:
		return nil
	}
}

// ProtocolRefToProto converts a domain ProtocolRef to its Protobuf representation.
func ProtocolRefToProto(r *envelope.ProtocolRef) *agentbusv2.ProtocolRef {
	if r == nil {
		return nil
	}
	var seq uint64
	if r.Sequence > 0 {
		seq = uint64(r.Sequence)
	}
	return &agentbusv2.ProtocolRef{
		Id:       r.ID,
		Sequence: seq,
		Revision: r.Revision,
		Digest:   r.Digest,
	}
}

// ProtocolRefFromProto converts a Protobuf ProtocolRef to its domain representation.
func ProtocolRefFromProto(p *agentbusv2.ProtocolRef) *envelope.ProtocolRef {
	if p == nil {
		return nil
	}
	return &envelope.ProtocolRef{
		ID:       p.Id,
		Sequence: int(p.Sequence),
		Revision: p.Revision,
		Digest:   p.Digest,
	}
}

// EnvelopeToProto converts a domain Envelope to its Protobuf v2 representation.
// SessionAuth populates both raw 64-byte Signature (when valid base64) and SignatureB64.
func EnvelopeToProto(e *envelope.Envelope) *agentbusv2.Envelope {
	pb, _ := envelopeToProto(e, false)
	return pb
}

func envelopeToProto(e *envelope.Envelope, strictFields bool) (*agentbusv2.Envelope, error) {
	if e == nil {
		return nil, nil
	}
	out := &agentbusv2.Envelope{
		Id:       e.ID,
		Room:     cloneStringPtr(e.Room),
		Thread:   e.Thread,
		From:     e.From,
		To:       e.To,
		Marker:   e.Marker,
		Subject:  e.Subject,
		Body:     e.Body,
		ReplyTo:  cloneStringPtr(e.ReplyTo),
		Needs:    NeedsToProto(e.Needs),
		Ts:       e.TS,
		TsUnixNs: parseTimestampUnixNs(e.TS),
		Ttl:      cloneFloat64Ptr(e.TTL),
		V:        cloneStringPtr(e.V),
		Protocol: ProtocolRefToProto(e.Protocol),
	}
	if len(e.Refs) > 0 {
		out.Refs = slices.Clone(e.Refs)
	}
	if len(e.Via) > 0 {
		out.Via = slices.Clone(e.Via)
	}
	if len(e.ProtocolFields) > 0 {
		pf := make(map[string]*agentbusv2.FieldValue, len(e.ProtocolFields))
		for k, v := range e.ProtocolFields {
			fv, err := FieldValueToProto(v)
			if err != nil {
				if strictFields {
					return nil, buserr.Wrap("invalid_envelope", fmt.Sprintf("protocol_fields[%q]: %v", k, err), err)
				}
				continue
			}
			pf[k] = fv
		}
		if len(pf) > 0 {
			out.ProtocolFields = pf
		}
	}
	if e.SessionAuth != nil {
		sa := &agentbusv2.SessionAuth{
			Id:           e.SessionAuth.ID,
			SignatureB64: e.SessionAuth.Sig,
		}
		if e.SessionAuth.Sig != "" {
			if raw, err := base64.StdEncoding.DecodeString(e.SessionAuth.Sig); err == nil && len(raw) == ed25519.SignatureSize {
				sa.Signature = raw
			}
		}
		out.SessionAuth = sa
	}
	return out, nil
}

// EnvelopeFromProto converts a Protobuf v2 Envelope back to its domain representation,
// guaranteeing non-nil Refs and Via slices and reconstructing SessionAuth from raw
// 64-byte Signature and/or SignatureB64.
func EnvelopeFromProto(p *agentbusv2.Envelope) *envelope.Envelope {
	if p == nil {
		return nil
	}
	refs := []string{}
	if len(p.Refs) > 0 {
		refs = slices.Clone(p.Refs)
	}
	via := []string{}
	if len(p.Via) > 0 {
		via = slices.Clone(p.Via)
	}
	ts := p.Ts
	if ts == "" && p.TsUnixNs != 0 {
		ts = formatUnixNsISO(p.TsUnixNs)
	}
	out := &envelope.Envelope{
		ID:       p.Id,
		Room:     cloneStringPtr(p.Room),
		Thread:   p.Thread,
		From:     p.From,
		To:       p.To,
		Marker:   p.Marker,
		Subject:  p.Subject,
		Body:     p.Body,
		Refs:     refs,
		ReplyTo:  cloneStringPtr(p.ReplyTo),
		Needs:    NeedsFromProto(p.Needs),
		TS:       ts,
		TTL:      cloneFloat64Ptr(p.Ttl),
		Via:      via,
		V:        cloneStringPtr(p.V),
		Protocol: ProtocolRefFromProto(p.Protocol),
	}
	if len(p.ProtocolFields) > 0 {
		pf := make(map[string]any, len(p.ProtocolFields))
		for k, v := range p.ProtocolFields {
			pf[k] = FieldValueFromProto(v)
		}
		out.ProtocolFields = pf
	}
	if p.SessionAuth != nil {
		sig := p.SessionAuth.SignatureB64
		if sig == "" && len(p.SessionAuth.Signature) > 0 {
			sig = base64.StdEncoding.EncodeToString(p.SessionAuth.Signature)
		}
		out.SessionAuth = &envelope.SessionAuth{
			ID:  p.SessionAuth.Id,
			Sig: sig,
		}
	}
	return out
}

// RoomToProto converts an adapters.Room domain record to its Protobuf representation.
func RoomToProto(r adapters.Room) *agentbusv2.Room {
	out := &agentbusv2.Room{
		Name:          r.Name,
		Owner:         r.Owner,
		Purpose:       r.Purpose,
		Subject:       cloneStringPtr(r.Subject),
		Private:       r.Private,
		State:         RoomStateToProto(r.State),
		CreatedAt:     r.CreatedAt,
		ArchivedAt:    cloneStringPtr(r.ArchivedAt),
		CreatedUnixNs: parseTimestampUnixNs(r.CreatedAt),
	}
	if len(r.Refs) > 0 {
		out.Refs = slices.Clone(r.Refs)
	}
	if r.ArchivedAt != nil {
		out.ArchivedUnixNs = parseTimestampUnixNs(*r.ArchivedAt)
	}
	if r.ReplayOnJoin > 0 {
		out.ReplayOnJoin = uint32(r.ReplayOnJoin)
	}
	return out
}

// RoomFromProto converts a Protobuf Room to an adapters.Room domain record.
func RoomFromProto(p *agentbusv2.Room) adapters.Room {
	if p == nil {
		return adapters.Room{Refs: []string{}}
	}
	refs := []string{}
	if len(p.Refs) > 0 {
		refs = slices.Clone(p.Refs)
	}
	createdAt := p.CreatedAt
	if createdAt == "" && p.CreatedUnixNs != 0 {
		createdAt = formatUnixNsISO(p.CreatedUnixNs)
	}
	archivedAt := cloneStringPtr(p.ArchivedAt)
	if archivedAt == nil && p.ArchivedUnixNs != 0 {
		s := formatUnixNsISO(p.ArchivedUnixNs)
		archivedAt = &s
	}
	return adapters.Room{
		Name:         p.Name,
		Purpose:      p.Purpose,
		Subject:      cloneStringPtr(p.Subject),
		Private:      p.Private,
		Owner:        p.Owner,
		State:        RoomStateFromProto(p.State),
		CreatedAt:    createdAt,
		ArchivedAt:   archivedAt,
		Refs:         refs,
		ReplayOnJoin: int(p.ReplayOnJoin),
	}
}

// BackboneEventFromJSON decodes a legacy v1.4.0 JSON ABUS_<ns> event record into a typed
// Protobuf BackboneEvent oneof. If seq > 0 it overrides any seq field in the JSON payload.
func BackboneEventFromJSON(seq uint64, raw []byte) (*agentbusv2.BackboneEvent, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, buserr.New("bad_event", "empty backbone event JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, buserr.Wrap("invalid_json", "malformed backbone event JSON", err)
	}

	kind, _ := m["kind"].(string)
	if kind == "" {
		return nil, buserr.New("bad_event", "backbone event JSON missing kind")
	}

	ver := uint32(1)
	if vn, ok := toUint64(m["v"]); ok && vn > 0 && vn <= math.MaxUint32 {
		ver = uint32(vn)
	}
	evSeq := seq
	if evSeq == 0 {
		if sn, ok := toUint64(m["seq"]); ok {
			evSeq = sn
		}
	}
	cursor, _ := m["cursor"].(string)
	if cursor == "" && evSeq > 0 {
		cursor = natsutil.CursorFor(evSeq)
	}
	ts, _ := m["ts"].(string)
	source, _ := m["source"].(string)

	ev := &agentbusv2.BackboneEvent{
		V:        ver,
		Seq:      evSeq,
		Cursor:   cursor,
		Ts:       ts,
		TsUnixNs: parseTimestampUnixNs(ts),
		Source:   source,
	}

	switch kind {
	case "post":
		var envProto *agentbusv2.Envelope
		if rawEnv, ok := m["envelope"]; ok && rawEnv != nil {
			envBytes, err := json.Marshal(rawEnv)
			if err != nil {
				return nil, buserr.Wrap("invalid_envelope", "re-encode post event envelope", err)
			}
			envObj, err := decodeJSONEnvelope(envBytes)
			if err != nil {
				return nil, err
			}
			envProto = EnvelopeToProto(envObj)
			if ev.Ts == "" && envObj.TS != "" {
				ev.Ts = envObj.TS
				ev.TsUnixNs = parseTimestampUnixNs(envObj.TS)
			}
		}
		ev.Body = &agentbusv2.BackboneEvent_Post{
			Post: &agentbusv2.PostEvent{
				Envelope: envProto,
				Targets:  toStringSlice(m["targets"]),
			},
		}

	case "create":
		var rmProto *agentbusv2.Room
		if rawRoom, ok := m["room"]; ok && rawRoom != nil {
			rm, err := roomFromAny(rawRoom)
			if err != nil {
				return nil, buserr.Wrap("bad_event", "decode create room event", err)
			}
			rmProto = RoomToProto(rm)
			if ev.Ts == "" && rm.CreatedAt != "" {
				ev.Ts = rm.CreatedAt
				ev.TsUnixNs = parseTimestampUnixNs(rm.CreatedAt)
			}
		}
		ev.Body = &agentbusv2.BackboneEvent_CreateRoom{
			CreateRoom: &agentbusv2.CreateRoomEvent{Room: rmProto},
		}

	case "update":
		name, _ := m["name"].(string)
		changes := &agentbusv2.RoomUpdateChanges{}
		if chMap, ok := m["changes"].(map[string]any); ok {
			if p, ok := chMap["purpose"].(string); ok {
				changes.Purpose = &p
			}
			if sub, hasSub := chMap["subject"]; hasSub {
				if sub == nil {
					changes.ClearSubject = true
				} else if ss, ok := sub.(string); ok {
					changes.Subject = &ss
				}
			}
			if rawRefs, hasRefs := chMap["refs"]; hasRefs {
				changes.ReplaceRefs = true
				changes.Refs = toStringSlice(rawRefs)
			}
			if rawRJ, hasRJ := chMap["replay_on_join"]; hasRJ {
				if v, ok := toUint64(rawRJ); ok && v <= math.MaxUint32 {
					u := uint32(v)
					changes.ReplayOnJoin = &u
				}
			}
		}
		ev.Body = &agentbusv2.BackboneEvent_UpdateRoom{
			UpdateRoom: &agentbusv2.UpdateRoomEvent{
				Name:    name,
				Changes: changes,
			},
		}

	case "members":
		name, _ := m["name"].(string)
		var changes []*agentbusv2.MemberChange
		if rawList, ok := m["changes"].([]any); ok {
			changes = make([]*agentbusv2.MemberChange, 0, len(rawList))
			for _, item := range rawList {
				switch tv := item.(type) {
				case []any:
					if len(tv) >= 2 {
						addr, _ := tv[0].(string)
						st, _ := tv[1].(string)
						if addr != "" && st != "" {
							changes = append(changes, &agentbusv2.MemberChange{
								Address: addr,
								Status:  st,
							})
						}
					}
				case map[string]any:
					addr, _ := tv["address"].(string)
					st, _ := tv["status"].(string)
					if addr != "" && st != "" {
						changes = append(changes, &agentbusv2.MemberChange{
							Address: addr,
							Status:  st,
						})
					}
				}
			}
		}
		ev.Body = &agentbusv2.BackboneEvent_Members{
			Members: &agentbusv2.MembersEvent{
				Name:    name,
				Changes: changes,
			},
		}

	case "archive":
		name, _ := m["name"].(string)
		at, _ := m["at"].(string)
		if ev.Ts == "" && at != "" {
			ev.Ts = at
			ev.TsUnixNs = parseTimestampUnixNs(at)
		}
		ev.Body = &agentbusv2.BackboneEvent_ArchiveRoom{
			ArchiveRoom: &agentbusv2.ArchiveRoomEvent{
				Name: name,
				At:   at,
			},
		}

	case "protocol":
		prev, _ := m["previous"].(string)
		var ref *agentbusv2.ProtocolRef
		if refMap, ok := m["ref"].(map[string]any); ok {
			ref = protocolRefFromMap(refMap)
		}
		ev.Body = &agentbusv2.BackboneEvent_ProtocolBarrier{
			ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{
				Previous: prev,
				Ref:      ref,
			},
		}

	case "binding":
		ep, _ := m["endpoint"].(string)
		pr, _ := m["principal"].(string)
		ev.Body = &agentbusv2.BackboneEvent_Binding{
			Binding: &agentbusv2.BindingEvent{
				Endpoint:  ep,
				Principal: pr,
			},
		}

	case "runtime":
		id, _ := m["id"].(string)
		eventType, _ := m["event_type"].(string)
		tier, _ := m["tier"].(string)
		actor, _ := m["actor"].(string)
		var dataJSON string
		if dVal, hasData := m["data"]; hasData && dVal != nil {
			b, err := json.Marshal(dVal)
			if err != nil {
				return nil, buserr.Wrap("bad_event", "encode runtime event data", err)
			}
			dataJSON = string(b)
		} else if dj, ok := m["data_json"].(string); ok {
			dataJSON = dj
		}
		ev.Body = &agentbusv2.BackboneEvent_Runtime{
			Runtime: &agentbusv2.RuntimeEvent{
				Id:        id,
				EventType: eventType,
				Tier:      tier,
				Actor:     actor,
				DataJson:  dataJSON,
			},
		}

	default:
		return nil, buserr.New("bad_event", fmt.Sprintf("unsupported backbone event kind %q", kind))
	}

	return ev, nil
}

// BackboneEventToMap converts a typed Protobuf BackboneEvent into its canonical v1.4.0 map form.
func BackboneEventToMap(ev *agentbusv2.BackboneEvent) map[string]any {
	if ev == nil {
		return nil
	}
	m := map[string]any{
		"v": 1,
	}
	if ev.Seq > 0 {
		m["seq"] = ev.Seq
	}
	if ev.Cursor != "" {
		m["cursor"] = ev.Cursor
	}
	ts := ev.Ts
	if ts == "" && ev.TsUnixNs != 0 {
		ts = formatUnixNsISO(ev.TsUnixNs)
	}
	if ts != "" {
		m["ts"] = ts
	}
	if ev.Source != "" {
		m["source"] = ev.Source
	}

	switch b := ev.Body.(type) {
	case *agentbusv2.BackboneEvent_Post:
		m["kind"] = "post"
		if b.Post != nil {
			if b.Post.Envelope != nil {
				m["envelope"] = EnvelopeFromProto(b.Post.Envelope)
			}
			targets := []string{}
			if len(b.Post.Targets) > 0 {
				targets = slices.Clone(b.Post.Targets)
			}
			m["targets"] = targets
		}

	case *agentbusv2.BackboneEvent_CreateRoom:
		m["kind"] = "create"
		if b.CreateRoom != nil && b.CreateRoom.Room != nil {
			m["room"] = roomToMap(RoomFromProto(b.CreateRoom.Room))
		}

	case *agentbusv2.BackboneEvent_UpdateRoom:
		m["kind"] = "update"
		changes := map[string]any{}
		if b.UpdateRoom != nil {
			m["name"] = b.UpdateRoom.Name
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
					refs := []string{}
					if len(c.Refs) > 0 {
						refs = slices.Clone(c.Refs)
					}
					changes["refs"] = refs
				}
				if c.ReplayOnJoin != nil {
					changes["replay_on_join"] = *c.ReplayOnJoin
				}
			}
		}
		m["changes"] = changes

	case *agentbusv2.BackboneEvent_Members:
		m["kind"] = "members"
		pairs := make([][]string, 0)
		if b.Members != nil {
			m["name"] = b.Members.Name
			for _, ch := range b.Members.Changes {
				if ch != nil {
					pairs = append(pairs, []string{ch.Address, ch.Status})
				}
			}
		}
		m["changes"] = pairs

	case *agentbusv2.BackboneEvent_ArchiveRoom:
		m["kind"] = "archive"
		if b.ArchiveRoom != nil {
			m["name"] = b.ArchiveRoom.Name
			m["at"] = b.ArchiveRoom.At
		}

	case *agentbusv2.BackboneEvent_ProtocolBarrier:
		m["kind"] = "protocol"
		if b.ProtocolBarrier != nil {
			m["previous"] = b.ProtocolBarrier.Previous
			if b.ProtocolBarrier.Ref != nil {
				m["ref"] = protocolRefToMap(b.ProtocolBarrier.Ref)
			}
		}

	case *agentbusv2.BackboneEvent_Binding:
		m["kind"] = "binding"
		if b.Binding != nil {
			m["endpoint"] = b.Binding.Endpoint
			m["principal"] = b.Binding.Principal
		}

	case *agentbusv2.BackboneEvent_Runtime:
		m["kind"] = "runtime"
		if b.Runtime != nil {
			m["id"] = b.Runtime.Id
			m["event_type"] = b.Runtime.EventType
			m["tier"] = b.Runtime.Tier
			if b.Runtime.Actor != "" {
				m["actor"] = b.Runtime.Actor
			}
			var dataVal any = map[string]any{}
			if b.Runtime.DataJson != "" {
				var parsed any
				dec := json.NewDecoder(strings.NewReader(b.Runtime.DataJson))
				dec.UseNumber()
				if err := dec.Decode(&parsed); err == nil && parsed != nil {
					dataVal = normalizeJSONNumbers(parsed)
				}
			}
			m["data"] = dataVal
		}
	}

	return m
}

// BackboneEventToJSON encodes a typed Protobuf BackboneEvent into its exact v1.4.0 JSON shape.
func BackboneEventToJSON(ev *agentbusv2.BackboneEvent) ([]byte, error) {
	if ev == nil || ev.Body == nil {
		return nil, buserr.New("bad_event", "backbone event and body are required")
	}
	m := BackboneEventToMap(ev)
	b, err := json.Marshal(m)
	if err != nil {
		return nil, buserr.Wrap("invalid_json", "marshal backbone event JSON", err)
	}
	return b, nil
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func parseTimestampUnixNs(ts string) int64 {
	if ts == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.UTC().UnixNano()
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.UTC().UnixNano()
	}
	return 0
}

func formatUnixNsISO(ns int64) string {
	return time.Unix(0, ns).UTC().Format(isoTimeLayout)
}

func normalizeEnvelopeForJSON(e *envelope.Envelope) *envelope.Envelope {
	if e.Refs != nil && e.Via != nil {
		return e
	}
	cp := *e
	if cp.Refs == nil {
		cp.Refs = []string{}
	}
	if cp.Via == nil {
		cp.Via = []string{}
	}
	return &cp
}

func decodeJSONEnvelope(raw []byte) (*envelope.Envelope, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var env envelope.Envelope
	if err := dec.Decode(&env); err != nil {
		return nil, buserr.Wrap("invalid_json", "malformed envelope JSON", err)
	}
	if env.Refs == nil {
		env.Refs = []string{}
	}
	if env.Via == nil {
		env.Via = []string{}
	}
	if env.ProtocolFields != nil {
		for k, v := range env.ProtocolFields {
			env.ProtocolFields[k] = normalizeFieldNumber(v)
		}
	}
	return &env, nil
}

func normalizeFieldNumber(v any) any {
	switch tv := v.(type) {
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return n
		}
		if f, err := tv.Float64(); err == nil {
			if !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && f >= -envelope.MaxSafeInteger && f <= envelope.MaxSafeInteger {
				return int64(f)
			}
			return f
		}
		return tv.String()
	case float64:
		if !math.IsNaN(tv) && !math.IsInf(tv, 0) && math.Trunc(tv) == tv && tv >= -envelope.MaxSafeInteger && tv <= envelope.MaxSafeInteger {
			return int64(tv)
		}
		return tv
	default:
		return v
	}
}

func normalizeJSONNumbers(v any) any {
	switch tv := v.(type) {
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return n
		}
		if f, err := tv.Float64(); err == nil {
			return f
		}
		return tv.String()
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = normalizeJSONNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = normalizeJSONNumbers(val)
		}
		return out
	default:
		return v
	}
}

func roomToMap(r adapters.Room) map[string]any {
	refs := r.Refs
	if refs == nil {
		refs = []string{}
	}
	var subject any
	if r.Subject != nil {
		subject = *r.Subject
	}
	var archivedAt any
	if r.ArchivedAt != nil {
		archivedAt = *r.ArchivedAt
	}
	m := map[string]any{
		"name":        r.Name,
		"purpose":     r.Purpose,
		"subject":     subject,
		"private":     r.Private,
		"owner":       r.Owner,
		"state":       r.State,
		"created_at":  r.CreatedAt,
		"archived_at": archivedAt,
		"refs":        refs,
	}
	if r.ID != "" {
		m["id"] = r.ID
	}
	if r.Address != "" {
		m["address"] = r.Address
	}
	if r.ReplayOnJoin > 0 {
		m["replay_on_join"] = r.ReplayOnJoin
	}
	return m
}

func roomFromAny(v any) (adapters.Room, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return adapters.Room{}, err
	}
	var rm adapters.Room
	if err := json.Unmarshal(b, &rm); err != nil {
		return adapters.Room{}, err
	}
	if rm.Refs == nil {
		rm.Refs = []string{}
	}
	return rm, nil
}

func protocolRefToMap(p *agentbusv2.ProtocolRef) map[string]any {
	if p == nil {
		return nil
	}
	return map[string]any{
		"id":       p.Id,
		"sequence": p.Sequence,
		"revision": p.Revision,
		"digest":   p.Digest,
	}
}

func protocolRefFromMap(m map[string]any) *agentbusv2.ProtocolRef {
	if m == nil {
		return nil
	}
	id, _ := m["id"].(string)
	rev, _ := m["revision"].(string)
	dig, _ := m["digest"].(string)
	seq, _ := toUint64(m["sequence"])
	return &agentbusv2.ProtocolRef{
		Id:       id,
		Sequence: seq,
		Revision: rev,
		Digest:   dig,
	}
}

func toInt64(v any) (int64, bool) {
	switch tv := v.(type) {
	case int:
		return int64(tv), true
	case int64:
		return tv, true
	case uint64:
		if tv <= math.MaxInt64 {
			return int64(tv), true
		}
		return 0, false
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) || math.Trunc(tv) != tv {
			return 0, false
		}
		return int64(tv), true
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return n, true
		}
		if f, err := tv.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			return int64(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func toUint64(v any) (uint64, bool) {
	n, ok := toInt64(v)
	if !ok || n < 0 {
		return 0, false
	}
	return uint64(n), true
}

func toStringSlice(v any) []string {
	switch tv := v.(type) {
	case []string:
		return slices.Clone(tv)
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
