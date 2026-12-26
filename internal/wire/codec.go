package wire

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// MagicV2 is the 4-byte wire framing prefix identifying Protobuf v2 payloads (`AB2\x00`).
var MagicV2 = [4]byte{'A', 'B', '2', 0x00}

const (
	ContentTypeJSONV1     = "application/json"
	ContentTypeProtobufV2 = "application/x-agent-bus-v2+protobuf"
	HeaderContentType     = "Content-Type"
	HeaderAccept          = "Accept"
	CodecJSONV1           = "json-v1"
	CodecProtobufV2       = "protobuf-v2"
	CodecAuto             = "auto"
)

// Codec defines the GoF Strategy contract for Agent Bus wire serialization.
type Codec interface {
	Name() string
	ContentType() string
	WireVersion() uint32
	MarshalEnvelope(e *envelope.Envelope) ([]byte, error)
	UnmarshalEnvelope(data []byte) (*envelope.Envelope, error)
	MarshalBackboneEvent(ev *agentbusv2.BackboneEvent) ([]byte, error)
	UnmarshalBackboneEvent(data []byte) (*agentbusv2.BackboneEvent, error)
	MarshalRPCRequest(req *agentbusv2.AuthorityRPCRequest) ([]byte, error)
	UnmarshalRPCRequest(data []byte) (*agentbusv2.AuthorityRPCRequest, error)
	MarshalRPCResponse(resp *agentbusv2.AuthorityRPCResponse) ([]byte, error)
	UnmarshalRPCResponse(data []byte) (*agentbusv2.AuthorityRPCResponse, error)
}

// CodecTypes is the fixed registry table mapping codec names to strategy implementations.
var CodecTypes = map[string]Codec{
	CodecJSONV1:     NewJSONv1Codec(),
	CodecProtobufV2: NewProtobufV2Codec(),
}

// ByName resolves a concrete wire codec from the fixed registry table.
func ByName(name string) (Codec, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if c, ok := CodecTypes[key]; ok {
		return c, nil
	}
	return nil, buserr.New("bad_config", fmt.Sprintf("unknown wire codec %q", name))
}

// IsProtobufV2 reports whether data begins with the 4-byte Protobuf v2 magic prefix.
func IsProtobufV2(data []byte) bool {
	return len(data) >= len(MagicV2) &&
		data[0] == MagicV2[0] &&
		data[1] == MagicV2[1] &&
		data[2] == MagicV2[2] &&
		data[3] == MagicV2[3]
}

// Detect chooses ProtobufV2Codec when contentType matches ContentTypeProtobufV2 or data
// starts with MagicV2; otherwise it falls back to JSONv1Codec.
func Detect(contentType string, data []byte) Codec {
	if IsProtobufV2(data) {
		return CodecTypes[CodecProtobufV2]
	}
	if mediaTypeMatches(contentType, ContentTypeProtobufV2) {
		return CodecTypes[CodecProtobufV2]
	}
	return CodecTypes[CodecJSONV1]
}

// Negotiate selects a response Codec based on an Accept header and preferred codec policy
// ("json-v1", "protobuf-v2", "auto", or "").
func Negotiate(acceptHeader, preferred string) Codec {
	pref := strings.ToLower(strings.TrimSpace(preferred))
	accept := strings.TrimSpace(acceptHeader)

	if accept == "" {
		if pref == CodecProtobufV2 {
			return CodecTypes[CodecProtobufV2]
		}
		return CodecTypes[CodecJSONV1]
	}

	protoQ, hasProto := parseAcceptQuality(accept, ContentTypeProtobufV2)
	jsonQ, hasJSON := parseAcceptQuality(accept, ContentTypeJSONV1)
	anyQ, hasAny := parseAcceptQuality(accept, "*/*")

	protoAllowed := (hasProto && protoQ > 0) || (!hasProto && hasAny && anyQ > 0)
	jsonAllowed := (hasJSON && jsonQ > 0) || (!hasJSON && hasAny && anyQ > 0)

	if !hasProto && hasAny {
		protoQ = anyQ
	}
	if !hasJSON && hasAny {
		jsonQ = anyQ
	}

	if protoAllowed && !jsonAllowed {
		return CodecTypes[CodecProtobufV2]
	}
	if jsonAllowed && !protoAllowed {
		return CodecTypes[CodecJSONV1]
	}
	if protoAllowed && jsonAllowed {
		if protoQ > jsonQ {
			return CodecTypes[CodecProtobufV2]
		}
		if jsonQ > protoQ {
			return CodecTypes[CodecJSONV1]
		}
		if pref == CodecJSONV1 {
			return CodecTypes[CodecJSONV1]
		}
		return CodecTypes[CodecProtobufV2]
	}

	if pref == CodecProtobufV2 {
		return CodecTypes[CodecProtobufV2]
	}
	return CodecTypes[CodecJSONV1]
}

// MarshalProtoJSON serializes any Protobuf message to JSON using canonical proto snake_case field names.
func MarshalProtoJSON(m proto.Message) ([]byte, error) {
	if m == nil {
		return nil, buserr.New("invalid_envelope", "protobuf message cannot be nil")
	}
	opts := protojson.MarshalOptions{
		UseProtoNames: true,
	}
	b, err := opts.Marshal(m)
	if err != nil {
		return nil, buserr.Wrap("invalid_json", "marshal protobuf JSON", err)
	}
	return b, nil
}

func mediaTypeMatches(headerVal, target string) bool {
	if headerVal == "" {
		return false
	}
	mt := headerVal
	if semi := strings.IndexByte(mt, ';'); semi >= 0 {
		mt = mt[:semi]
	}
	return strings.EqualFold(strings.TrimSpace(mt), target)
}

func parseAcceptQuality(acceptHeader, target string) (float64, bool) {
	found := false
	bestQ := 0.0
	for _, rawPart := range strings.Split(acceptHeader, ",") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			continue
		}
		segs := strings.Split(part, ";")
		mt := strings.TrimSpace(segs[0])
		if !strings.EqualFold(mt, target) {
			continue
		}
		q := 1.0
		for _, param := range segs[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil && !math.IsNaN(parsed) && parsed >= 0 && parsed <= 1 {
					q = parsed
				}
			}
		}
		if !found || q > bestQ {
			bestQ = q
			found = true
		}
	}
	return bestQ, found
}

// --- ProtobufV2Codec ---

type vtMarshaler interface {
	SizeVT() int
	MarshalToSizedBufferVT([]byte) (int, error)
}

// ProtobufV2Codec implements zero-reflection vtprotobuf wire v2 encoding prefixed with MagicV2 (`AB2\x00`).
type ProtobufV2Codec struct{}

// NewProtobufV2Codec constructs a ProtobufV2Codec instance.
func NewProtobufV2Codec() *ProtobufV2Codec { return &ProtobufV2Codec{} }

func (c *ProtobufV2Codec) Name() string        { return CodecProtobufV2 }
func (c *ProtobufV2Codec) ContentType() string { return ContentTypeProtobufV2 }
func (c *ProtobufV2Codec) WireVersion() uint32 { return 2 }

func (c *ProtobufV2Codec) MarshalEnvelope(e *envelope.Envelope) ([]byte, error) {
	if e == nil {
		return nil, buserr.New("invalid_envelope", "envelope cannot be nil")
	}
	pb, err := envelopeToProto(e, true)
	if err != nil {
		return nil, err
	}
	return marshalVTWithMagic(pb)
}

func (c *ProtobufV2Codec) UnmarshalEnvelope(data []byte) (*envelope.Envelope, error) {
	body, err := stripMagicV2(data)
	if err != nil {
		return nil, err
	}
	var pb agentbusv2.Envelope
	if err := pb.UnmarshalVT(body); err != nil {
		return nil, buserr.Wrap("invalid_envelope", "unmarshal protobuf-v2 envelope", err)
	}
	return EnvelopeFromProto(&pb), nil
}

func (c *ProtobufV2Codec) MarshalBackboneEvent(ev *agentbusv2.BackboneEvent) ([]byte, error) {
	if ev == nil {
		return nil, buserr.New("bad_event", "backbone event cannot be nil")
	}
	return marshalVTWithMagic(ev)
}

func (c *ProtobufV2Codec) UnmarshalBackboneEvent(data []byte) (*agentbusv2.BackboneEvent, error) {
	body, err := stripMagicV2(data)
	if err != nil {
		return nil, err
	}
	var ev agentbusv2.BackboneEvent
	if err := ev.UnmarshalVT(body); err != nil {
		return nil, buserr.Wrap("bad_event", "unmarshal protobuf-v2 backbone event", err)
	}
	return &ev, nil
}

func (c *ProtobufV2Codec) MarshalRPCRequest(req *agentbusv2.AuthorityRPCRequest) ([]byte, error) {
	if req == nil {
		return nil, buserr.New("bad_request", "RPC request cannot be nil")
	}
	return marshalVTWithMagic(req)
}

func (c *ProtobufV2Codec) UnmarshalRPCRequest(data []byte) (*agentbusv2.AuthorityRPCRequest, error) {
	body, err := stripMagicV2(data)
	if err != nil {
		return nil, err
	}
	var req agentbusv2.AuthorityRPCRequest
	if err := req.UnmarshalVT(body); err != nil {
		return nil, buserr.Wrap("bad_request", "unmarshal protobuf-v2 RPC request", err)
	}
	return &req, nil
}

func (c *ProtobufV2Codec) MarshalRPCResponse(resp *agentbusv2.AuthorityRPCResponse) ([]byte, error) {
	if resp == nil {
		return nil, buserr.New("bad_response", "RPC response cannot be nil")
	}
	return marshalVTWithMagic(resp)
}

func (c *ProtobufV2Codec) UnmarshalRPCResponse(data []byte) (*agentbusv2.AuthorityRPCResponse, error) {
	body, err := stripMagicV2(data)
	if err != nil {
		return nil, err
	}
	var resp agentbusv2.AuthorityRPCResponse
	if err := resp.UnmarshalVT(body); err != nil {
		return nil, buserr.Wrap("bad_response", "unmarshal protobuf-v2 RPC response", err)
	}
	return &resp, nil
}

func marshalVTWithMagic(m vtMarshaler) ([]byte, error) {
	size := m.SizeVT()
	buf := make([]byte, len(MagicV2)+size)
	copy(buf, MagicV2[:])
	if size == 0 {
		return buf, nil
	}
	n, err := m.MarshalToSizedBufferVT(buf[len(MagicV2):])
	if err != nil {
		return nil, buserr.Wrap("invalid_envelope", "marshal protobuf-v2 payload", err)
	}
	return buf[:len(MagicV2)+n], nil
}

func stripMagicV2(data []byte) ([]byte, error) {
	if !IsProtobufV2(data) {
		return nil, buserr.New("invalid_envelope", "missing protobuf-v2 magic header")
	}
	return data[len(MagicV2):], nil
}

// --- JSONv1Codec ---

// JSONv1Codec implements wire-compatible v1.4.0 JSON encoding for Envelopes,
// BackboneEvents, and Authority RPC requests/responses.
type JSONv1Codec struct{}

// NewJSONv1Codec constructs a JSONv1Codec instance.
func NewJSONv1Codec() *JSONv1Codec { return &JSONv1Codec{} }

func (c *JSONv1Codec) Name() string        { return CodecJSONV1 }
func (c *JSONv1Codec) ContentType() string { return ContentTypeJSONV1 }
func (c *JSONv1Codec) WireVersion() uint32 { return 1 }

func (c *JSONv1Codec) MarshalEnvelope(e *envelope.Envelope) ([]byte, error) {
	if e == nil {
		return nil, buserr.New("invalid_envelope", "envelope cannot be nil")
	}
	b, err := json.Marshal(normalizeEnvelopeForJSON(e))
	if err != nil {
		return nil, buserr.Wrap("invalid_json", "marshal envelope JSON", err)
	}
	return b, nil
}

func (c *JSONv1Codec) UnmarshalEnvelope(data []byte) (*envelope.Envelope, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, buserr.New("invalid_json", "expected JSON object for envelope")
	}
	return decodeJSONEnvelope(trimmed)
}

func (c *JSONv1Codec) MarshalBackboneEvent(ev *agentbusv2.BackboneEvent) ([]byte, error) {
	return BackboneEventToJSON(ev)
}

func (c *JSONv1Codec) UnmarshalBackboneEvent(data []byte) (*agentbusv2.BackboneEvent, error) {
	return BackboneEventFromJSON(0, data)
}

func (c *JSONv1Codec) MarshalRPCRequest(req *agentbusv2.AuthorityRPCRequest) ([]byte, error) {
	if req == nil {
		return nil, buserr.New("bad_request", "RPC request cannot be nil")
	}
	op := req.Op
	input := map[string]any{}

	switch p := req.Payload.(type) {
	case *agentbusv2.AuthorityRPCRequest_Health:
		if op == "" {
			op = "health"
		}
	case *agentbusv2.AuthorityRPCRequest_Tail:
		if op == "" {
			op = "tail"
		}
	case *agentbusv2.AuthorityRPCRequest_History:
		if op == "" {
			op = "history"
		}
		if p.History != nil {
			if p.History.Since != "" {
				input["since"] = p.History.Since
			}
			if p.History.Limit > 0 {
				input["limit"] = p.History.Limit
			}
			if p.History.Address != "" {
				input["address"] = p.History.Address
			}
			if p.History.Box != "" {
				input["box"] = p.History.Box
			}
			if p.History.Thread != "" {
				input["thread"] = p.History.Thread
			}
			if p.History.Room != nil {
				input["room"] = *p.History.Room
			}
			if p.History.BeforeSeq > 0 {
				input["before_seq"] = p.History.BeforeSeq
			}
			if p.History.AfterSeq > 0 {
				input["after_seq"] = p.History.AfterSeq
			}
		}
	case *agentbusv2.AuthorityRPCRequest_Send:
		if op == "" {
			op = "send"
		}
		if p.Send != nil {
			if p.Send.Envelope != nil {
				input["envelope"] = normalizeEnvelopeForJSON(EnvelopeFromProto(p.Send.Envelope))
			}
			if p.Send.HasRecipients || len(p.Send.Recipients) > 0 {
				recips := []string{}
				if len(p.Send.Recipients) > 0 {
					recips = slices.Clone(p.Send.Recipients)
				}
				input["recipients"] = recips
			}
			if p.Send.System {
				input["system"] = true
			}
		}
	case *agentbusv2.AuthorityRPCRequest_CreateRoom:
		if op == "" {
			op = "create"
		}
		if p.CreateRoom != nil {
			input["name"] = p.CreateRoom.Name
			input["purpose"] = p.CreateRoom.Purpose
			if p.CreateRoom.Subject != nil {
				input["subject"] = *p.CreateRoom.Subject
			} else {
				input["subject"] = nil
			}
			input["private"] = p.CreateRoom.Private
			refs := []string{}
			if len(p.CreateRoom.Refs) > 0 {
				refs = slices.Clone(p.CreateRoom.Refs)
			}
			input["refs"] = refs
			if p.CreateRoom.Protocol != nil {
				input["protocol"] = protocolRefToMap(p.CreateRoom.Protocol)
			}
			if p.CreateRoom.ReplayOnJoin != nil {
				input["replay_on_join"] = *p.CreateRoom.ReplayOnJoin
			}
		}
	case *agentbusv2.AuthorityRPCRequest_UpdateRoom:
		if op == "" {
			op = "update"
		}
		if p.UpdateRoom != nil {
			input["name"] = p.UpdateRoom.Name
			if p.UpdateRoom.Purpose != nil {
				input["purpose"] = *p.UpdateRoom.Purpose
			}
			if p.UpdateRoom.ClearSubject {
				input["subject"] = nil
			} else if p.UpdateRoom.Subject != nil {
				input["subject"] = *p.UpdateRoom.Subject
			}
			if p.UpdateRoom.ReplaceRefs || len(p.UpdateRoom.Refs) > 0 {
				refs := []string{}
				if len(p.UpdateRoom.Refs) > 0 {
					refs = slices.Clone(p.UpdateRoom.Refs)
				}
				input["refs"] = refs
			}
			if p.UpdateRoom.Protocol != nil {
				input["protocol"] = protocolRefToMap(p.UpdateRoom.Protocol)
			}
			if p.UpdateRoom.ReplayOnJoin != nil {
				input["replay_on_join"] = *p.UpdateRoom.ReplayOnJoin
			}
		}
	case *agentbusv2.AuthorityRPCRequest_Invite:
		if op == "" {
			op = "invite"
		}
		if p.Invite != nil {
			input["name"] = p.Invite.Room
			addrs := []string{}
			if len(p.Invite.Targets) > 0 {
				addrs = slices.Clone(p.Invite.Targets)
			}
			input["addresses"] = addrs
			if p.Invite.Protocol != nil {
				input["protocol"] = protocolRefToMap(p.Invite.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_JoinRoom:
		if op == "" {
			op = "join"
		}
		if p.JoinRoom != nil {
			input["name"] = p.JoinRoom.Room
			if p.JoinRoom.Protocol != nil {
				input["protocol"] = protocolRefToMap(p.JoinRoom.Protocol)
			}
			if p.JoinRoom.ReplayLast > 0 {
				input["replay_last"] = p.JoinRoom.ReplayLast
			}
		}
	case *agentbusv2.AuthorityRPCRequest_LeaveRoom:
		if op == "" {
			op = "leave"
		}
		if p.LeaveRoom != nil {
			input["name"] = p.LeaveRoom.Room
			if p.LeaveRoom.Protocol != nil {
				input["protocol"] = protocolRefToMap(p.LeaveRoom.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_ArchiveRoom:
		if op == "" {
			op = "archive"
		}
		if p.ArchiveRoom != nil {
			input["name"] = p.ArchiveRoom.Room
			if p.ArchiveRoom.Protocol != nil {
				input["protocol"] = protocolRefToMap(p.ArchiveRoom.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_Members:
		if op == "" {
			op = "members"
		}
		if p.Members != nil {
			input["name"] = p.Members.Room
		}
	case *agentbusv2.AuthorityRPCRequest_Lookup:
		if op == "" {
			op = "lookup"
		}
		if p.Lookup != nil {
			input["name"] = p.Lookup.Name
		}
	case *agentbusv2.AuthorityRPCRequest_ListRooms:
		if op == "" {
			op = "list"
		}
		if p.ListRooms != nil && p.ListRooms.State != "" {
			input["state"] = p.ListRooms.State
		}
	case *agentbusv2.AuthorityRPCRequest_ProtocolBarrier:
		if op == "" {
			op = "protocol_barrier"
		}
	case *agentbusv2.AuthorityRPCRequest_ArchivedHistory:
		if op == "" {
			op = "archived_history"
		}
		if p.ArchivedHistory != nil {
			if p.ArchivedHistory.Room != "" {
				input["room"] = p.ArchivedHistory.Room
			}
			if p.ArchivedHistory.Log != "" {
				input["log"] = p.ArchivedHistory.Log
			}
			if p.ArchivedHistory.BeforeSeq > 0 {
				input["before_seq"] = p.ArchivedHistory.BeforeSeq
			}
			if p.ArchivedHistory.AfterSeq > 0 {
				input["after_seq"] = p.ArchivedHistory.AfterSeq
			}
			if p.ArchivedHistory.Limit > 0 {
				input["limit"] = p.ArchivedHistory.Limit
			}
		}
	}

	wire := map[string]any{
		"v":     1,
		"op":    op,
		"input": input,
	}
	if req.Nonce != "" {
		wire["nonce"] = req.Nonce
	}
	if req.Endpoint != "" {
		wire["endpoint"] = req.Endpoint
	}
	if req.ResponseKey != "" {
		wire["response_key"] = req.ResponseKey
	}
	if req.Proof != nil {
		wire["proof"] = sessionProofToJSONVal(req.Proof)
	}
	b, err := json.Marshal(wire)
	if err != nil {
		return nil, buserr.Wrap("invalid_json", "marshal RPC request JSON", err)
	}
	return b, nil
}

func (c *JSONv1Codec) UnmarshalRPCRequest(data []byte) (*agentbusv2.AuthorityRPCRequest, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, buserr.New("invalid_json", "expected JSON object for RPC request")
	}
	var raw struct {
		V           uint32          `json:"v"`
		Op          string          `json:"op"`
		Input       json.RawMessage `json:"input"`
		Nonce       string          `json:"nonce"`
		Endpoint    string          `json:"endpoint"`
		ResponseKey string          `json:"response_key"`
		Proof       json.RawMessage `json:"proof"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, buserr.Wrap("invalid_json", "malformed RPC request JSON", err)
	}
	ver := raw.V
	if ver == 0 {
		ver = 1
	}
	req := &agentbusv2.AuthorityRPCRequest{
		WireVersion: ver,
		Op:          raw.Op,
		Nonce:       raw.Nonce,
		Endpoint:    raw.Endpoint,
		ResponseKey: raw.ResponseKey,
	}
	if len(bytes.TrimSpace(raw.Proof)) > 0 && string(bytes.TrimSpace(raw.Proof)) != "null" {
		proof, err := sessionProofFromJSON(raw.Proof)
		if err != nil {
			return nil, err
		}
		req.Proof = proof
	}

	inputMap := map[string]any{}
	if len(bytes.TrimSpace(raw.Input)) > 0 && string(bytes.TrimSpace(raw.Input)) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw.Input))
		dec.UseNumber()
		if err := dec.Decode(&inputMap); err != nil {
			return nil, buserr.Wrap("invalid_json", "malformed RPC input JSON", err)
		}
	}

	switch raw.Op {
	case "health":
		req.Payload = &agentbusv2.AuthorityRPCRequest_Health{Health: &agentbusv2.HealthRequest{}}
	case "tail":
		req.Payload = &agentbusv2.AuthorityRPCRequest_Tail{Tail: &agentbusv2.TailRequest{}}
	case "history":
		since, _ := inputMap["since"].(string)
		var limit uint32
		if lim, ok := toUint64(inputMap["limit"]); ok && lim <= math.MaxUint32 {
			limit = uint32(lim)
		}
		addr, _ := inputMap["address"].(string)
		box, _ := inputMap["box"].(string)
		thread, _ := inputMap["thread"].(string)
		var roomPtr *string
		if rm, ok := inputMap["room"].(string); ok {
			roomPtr = &rm
		}
		beforeSeq, _ := toUint64(inputMap["before_seq"])
		afterSeq, _ := toUint64(inputMap["after_seq"])
		req.Payload = &agentbusv2.AuthorityRPCRequest_History{
			History: &agentbusv2.HistoryRequest{
				Since:     since,
				Limit:     limit,
				Address:   addr,
				Box:       box,
				Thread:    thread,
				Room:      roomPtr,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
			},
		}
	case "send":
		var envProto *agentbusv2.Envelope
		if rawEnv, ok := inputMap["envelope"]; ok && rawEnv != nil {
			envBytes, err := json.Marshal(rawEnv)
			if err != nil {
				return nil, buserr.Wrap("invalid_envelope", "re-encode send RPC envelope", err)
			}
			envObj, err := decodeJSONEnvelope(envBytes)
			if err != nil {
				return nil, err
			}
			envProto = EnvelopeToProto(envObj)
		}
		sysFlag, _ := inputMap["system"].(bool)
		_, hasRecips := inputMap["recipients"]
		recips := toStringSlice(inputMap["recipients"])
		if len(recips) > 0 {
			hasRecips = true
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_Send{
			Send: &agentbusv2.SendRequest{
				Envelope:      envProto,
				Recipients:    recips,
				System:        sysFlag,
				HasRecipients: hasRecips,
			},
		}
	case "create", "create_room":
		name, _ := inputMap["name"].(string)
		purpose, _ := inputMap["purpose"].(string)
		priv, _ := inputMap["private"].(bool)
		var subject *string
		if s, ok := inputMap["subject"].(string); ok {
			subject = &s
		}
		var protoRef *agentbusv2.ProtocolRef
		if pm, ok := inputMap["protocol"].(map[string]any); ok {
			protoRef = protocolRefFromMap(pm)
		}
		var replayOnJoin *uint32
		if v, ok := toUint64(inputMap["replay_on_join"]); ok && v <= math.MaxUint32 {
			u := uint32(v)
			replayOnJoin = &u
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_CreateRoom{
			CreateRoom: &agentbusv2.CreateRoomRequest{
				Name:         name,
				Purpose:      purpose,
				Subject:      subject,
				Private:      priv,
				Refs:         toStringSlice(inputMap["refs"]),
				Protocol:     protoRef,
				ReplayOnJoin: replayOnJoin,
			},
		}
	case "update", "update_room":
		name, _ := inputMap["name"].(string)
		upd := &agentbusv2.UpdateRoomRequest{Name: name}
		if p, ok := inputMap["purpose"].(string); ok {
			upd.Purpose = &p
		}
		if sub, hasSub := inputMap["subject"]; hasSub {
			if sub == nil {
				upd.ClearSubject = true
			} else if ss, ok := sub.(string); ok {
				upd.Subject = &ss
			}
		}
		if rawRefs, hasRefs := inputMap["refs"]; hasRefs {
			upd.ReplaceRefs = true
			upd.Refs = toStringSlice(rawRefs)
		}
		if pm, ok := inputMap["protocol"].(map[string]any); ok {
			upd.Protocol = protocolRefFromMap(pm)
		}
		if v, ok := toUint64(inputMap["replay_on_join"]); ok && v <= math.MaxUint32 {
			u := uint32(v)
			upd.ReplayOnJoin = &u
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_UpdateRoom{UpdateRoom: upd}
	case "invite":
		room, _ := inputMap["name"].(string)
		if room == "" {
			room, _ = inputMap["room"].(string)
		}
		targets := toStringSlice(inputMap["addresses"])
		if len(targets) == 0 {
			targets = toStringSlice(inputMap["targets"])
		}
		var protoRef *agentbusv2.ProtocolRef
		if pm, ok := inputMap["protocol"].(map[string]any); ok {
			protoRef = protocolRefFromMap(pm)
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_Invite{
			Invite: &agentbusv2.InviteRequest{
				Room:     room,
				Targets:  targets,
				Protocol: protoRef,
			},
		}
	case "join", "join_room":
		req.Payload = &agentbusv2.AuthorityRPCRequest_JoinRoom{JoinRoom: roomActionFromInput(inputMap)}
	case "leave", "leave_room":
		req.Payload = &agentbusv2.AuthorityRPCRequest_LeaveRoom{LeaveRoom: roomActionFromInput(inputMap)}
	case "archive", "archive_room":
		req.Payload = &agentbusv2.AuthorityRPCRequest_ArchiveRoom{ArchiveRoom: roomActionFromInput(inputMap)}
	case "members":
		room, _ := inputMap["name"].(string)
		if room == "" {
			room, _ = inputMap["room"].(string)
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_Members{
			Members: &agentbusv2.MembersRequest{Room: room},
		}
	case "lookup":
		name, _ := inputMap["name"].(string)
		req.Payload = &agentbusv2.AuthorityRPCRequest_Lookup{
			Lookup: &agentbusv2.LookupRequest{Name: name},
		}
	case "list", "list_rooms":
		state, _ := inputMap["state"].(string)
		req.Payload = &agentbusv2.AuthorityRPCRequest_ListRooms{
			ListRooms: &agentbusv2.ListRoomsRequest{State: state},
		}
	case "protocol_barrier":
		req.Payload = &agentbusv2.AuthorityRPCRequest_ProtocolBarrier{
			ProtocolBarrier: &agentbusv2.ProtocolBarrierRequest{},
		}
	case "archived_history":
		room, _ := inputMap["room"].(string)
		if room == "" {
			room, _ = inputMap["name"].(string)
		}
		logID, _ := inputMap["log"].(string)
		beforeSeq, _ := toUint64(inputMap["before_seq"])
		afterSeq, _ := toUint64(inputMap["after_seq"])
		var limit uint32
		if lim, ok := toUint64(inputMap["limit"]); ok && lim <= math.MaxUint32 {
			limit = uint32(lim)
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_ArchivedHistory{
			ArchivedHistory: &agentbusv2.ArchivedRoomHistoryRequest{
				Room:      room,
				Log:       logID,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
				Limit:     limit,
			},
		}
	case "":
		// Allow empty op only if caller checks later; leave payload nil.
	default:
		return nil, buserr.New("bad_request", fmt.Sprintf("unknown authority RPC op %q", raw.Op))
	}

	return req, nil
}

func (c *JSONv1Codec) MarshalRPCResponse(resp *agentbusv2.AuthorityRPCResponse) ([]byte, error) {
	if resp == nil {
		return nil, buserr.New("bad_response", "RPC response cannot be nil")
	}
	if resp.Sealed != nil {
		wire := map[string]any{
			"v":            1,
			"response_key": resp.Sealed.SenderCurvePub,
			"sealed":       base64.StdEncoding.EncodeToString(resp.Sealed.Ciphertext),
		}
		return json.Marshal(wire)
	}
	if resp.Error != nil {
		errObj := map[string]any{
			"code":    resp.Error.Code,
			"message": resp.Error.Message,
		}
		if resp.Error.Category != "" {
			errObj["category"] = resp.Error.Category
		}
		if resp.Error.Retryable {
			errObj["retryable"] = true
		}
		return json.Marshal(map[string]any{
			"v":     1,
			"error": errObj,
		})
	}

	wire := map[string]any{"v": 1}
	switch r := resp.Result.(type) {
	case *agentbusv2.AuthorityRPCResponse_Health:
		wire["op"] = "health"
		res := map[string]any{}
		if r.Health != nil {
			res["ok"] = r.Health.Ok
			if r.Health.Namespace != "" {
				res["namespace"] = r.Health.Namespace
			}
			if len(r.Health.WireCodecs) > 0 {
				res["wire_codecs"] = slices.Clone(r.Health.WireCodecs)
			}
			if r.Health.ActiveWireCodec != "" {
				res["active_wire_codec"] = r.Health.ActiveWireCodec
			}
		}
		wire["result"] = res

	case *agentbusv2.AuthorityRPCResponse_Tail:
		wire["op"] = "tail"
		if r.Tail != nil {
			wire["result"] = r.Tail.Cursor
		} else {
			wire["result"] = ""
		}

	case *agentbusv2.AuthorityRPCResponse_History:
		wire["op"] = "history"
		msgs := make([]map[string]any, 0)
		var more bool
		var nextCursor string
		var archivedBefore uint64
		if r.History != nil {
			more = r.History.HasMore
			nextCursor = r.History.NextCursor
			archivedBefore = r.History.ArchivedBeforeSeq
			for _, row := range r.History.Rows {
				if row == nil {
					continue
				}
				entry := map[string]any{
					"cursor": row.Cursor,
				}
				if row.Seq > 0 {
					entry["seq"] = row.Seq
				}
				if row.Envelope != nil {
					entry["envelope"] = normalizeEnvelopeForJSON(EnvelopeFromProto(row.Envelope))
				}
				msgs = append(msgs, entry)
			}
		}
		res := map[string]any{
			"messages": msgs,
			"more":     more,
		}
		if nextCursor != "" {
			res["next_cursor"] = nextCursor
		}
		if archivedBefore > 0 {
			res["archived_before_seq"] = archivedBefore
		}
		wire["result"] = res

	case *agentbusv2.AuthorityRPCResponse_Send:
		wire["op"] = "send"
		res := map[string]any{}
		if r.Send != nil {
			res["id"] = r.Send.Id
			if r.Send.Seq > 0 {
				res["seq"] = r.Send.Seq
			}
			if r.Send.Cursor != "" {
				res["cursor"] = r.Send.Cursor
			}
			delivered := []string{}
			if len(r.Send.Delivered) > 0 {
				delivered = slices.Clone(r.Send.Delivered)
			}
			res["delivered"] = delivered
			if r.Send.Duplicate {
				res["duplicate"] = true
			}
			if r.Send.Ref != "" {
				res["ref"] = r.Send.Ref
			}
		}
		wire["result"] = res

	case *agentbusv2.AuthorityRPCResponse_CreateRoom:
		wire["op"] = "create"
		res := map[string]any{}
		if r.CreateRoom != nil {
			if r.CreateRoom.Room != nil {
				res["room"] = roomToMap(RoomFromProto(r.CreateRoom.Room))
			}
			res["created"] = r.CreateRoom.Created
		}
		wire["result"] = res

	case *agentbusv2.AuthorityRPCResponse_UpdateRoom:
		wire["op"] = "update"
		if r.UpdateRoom != nil && r.UpdateRoom.Room != nil {
			wire["result"] = roomToMap(RoomFromProto(r.UpdateRoom.Room))
		} else {
			wire["result"] = nil
		}

	case *agentbusv2.AuthorityRPCResponse_Invite:
		wire["op"] = "invite"
		outcomes := make([]adapters.InviteOutcome, 0)
		if r.Invite != nil {
			if r.Invite.Room != "" {
				wire["room"] = r.Invite.Room
			}
			for _, addr := range r.Invite.Invited {
				outcomes = append(outcomes, adapters.InviteOutcome{Address: addr, Status: "invited"})
			}
			for _, f := range r.Invite.Failed {
				if f == nil {
					continue
				}
				reason := f.Reason
				if reason == "" {
					reason = "failed"
				}
				outcomes = append(outcomes, adapters.InviteOutcome{Address: f.Target, Status: reason})
			}
		}
		wire["result"] = outcomes

	case *agentbusv2.AuthorityRPCResponse_JoinRoom:
		wire["op"] = "join"
		marshalRoomActionResp(wire, r.JoinRoom)

	case *agentbusv2.AuthorityRPCResponse_LeaveRoom:
		wire["op"] = "leave"
		marshalRoomActionResp(wire, r.LeaveRoom)

	case *agentbusv2.AuthorityRPCResponse_ArchiveRoom:
		wire["op"] = "archive"
		marshalRoomActionResp(wire, r.ArchiveRoom)

	case *agentbusv2.AuthorityRPCResponse_Members:
		wire["op"] = "members"
		members := make([]adapters.RoomMember, 0)
		if r.Members != nil {
			if r.Members.Room != "" {
				wire["room"] = r.Members.Room
			}
			for _, m := range r.Members.Members {
				if m == nil {
					continue
				}
				members = append(members, adapters.RoomMember{
					Address: m.Address,
					Status:  m.Status,
					At:      m.At,
				})
			}
		}
		wire["result"] = members

	case *agentbusv2.AuthorityRPCResponse_Lookup:
		wire["op"] = "lookup"
		if r.Lookup != nil && r.Lookup.Found && r.Lookup.Room != nil {
			wire["result"] = roomToMap(RoomFromProto(r.Lookup.Room))
		} else {
			wire["result"] = nil
		}

	case *agentbusv2.AuthorityRPCResponse_ListRooms:
		wire["op"] = "list"
		rooms := make([]map[string]any, 0)
		if r.ListRooms != nil {
			for _, rm := range r.ListRooms.Rooms {
				if rm != nil {
					rooms = append(rooms, roomToMap(RoomFromProto(rm)))
				}
			}
		}
		wire["result"] = rooms

	case *agentbusv2.AuthorityRPCResponse_ProtocolBarrier:
		wire["op"] = "protocol_barrier"
		res := map[string]any{}
		if r.ProtocolBarrier != nil {
			res["ok"] = r.ProtocolBarrier.Ok
			if r.ProtocolBarrier.Revision != "" {
				res["revision"] = r.ProtocolBarrier.Revision
			}
			if r.ProtocolBarrier.Sequence > 0 {
				res["sequence"] = r.ProtocolBarrier.Sequence
			}
			if r.ProtocolBarrier.ActiveWireCodec != "" {
				res["active_wire_codec"] = r.ProtocolBarrier.ActiveWireCodec
			}
		}
		wire["result"] = res
	}

	b, err := json.Marshal(wire)
	if err != nil {
		return nil, buserr.Wrap("invalid_json", "marshal RPC response JSON", err)
	}
	return b, nil
}

func (c *JSONv1Codec) UnmarshalRPCResponse(data []byte) (*agentbusv2.AuthorityRPCResponse, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, buserr.New("invalid_json", "expected JSON object for RPC response")
	}
	var raw struct {
		V           uint32          `json:"v"`
		Op          string          `json:"op"`
		Room        string          `json:"room"`
		Status      string          `json:"status"`
		ResponseKey string          `json:"response_key"`
		Sealed      string          `json:"sealed"`
		Result      json.RawMessage `json:"result"`
		Error       *struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Category  string `json:"category"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, buserr.Wrap("invalid_json", "malformed RPC response JSON", err)
	}
	ver := raw.V
	if ver == 0 {
		ver = 1
	}
	resp := &agentbusv2.AuthorityRPCResponse{
		WireVersion: ver,
	}
	if raw.Sealed != "" {
		ct, err := base64.StdEncoding.DecodeString(raw.Sealed)
		if err != nil {
			return nil, buserr.Wrap("bad_response", "invalid base64 in sealed RPC response", err)
		}
		resp.Sealed = &agentbusv2.SealedFrame{
			WireVersion:    ver,
			SenderCurvePub: raw.ResponseKey,
			Ciphertext:     ct,
		}
		return resp, nil
	}
	if raw.Error != nil {
		resp.Error = &agentbusv2.BusError{
			Code:      raw.Error.Code,
			Message:   raw.Error.Message,
			Category:  raw.Error.Category,
			Retryable: raw.Error.Retryable,
		}
		return resp, nil
	}
	if len(bytes.TrimSpace(raw.Result)) == 0 {
		return resp, nil
	}

	op := raw.Op
	if op == "" {
		op = inferRPCResponseOp(raw.Result)
	}

	if err := unmarshalRPCResultByOp(resp, op, raw.Room, raw.Status, raw.Result); err != nil {
		return nil, err
	}
	return resp, nil
}

func marshalRoomActionResp(wire map[string]any, ra *agentbusv2.RoomActionResponse) {
	if ra == nil {
		wire["result"] = nil
		return
	}
	if ra.Status != "" {
		wire["status"] = ra.Status
	}
	if len(ra.Replayed) > 0 {
		replayed := make([]map[string]any, 0, len(ra.Replayed))
		for _, row := range ra.Replayed {
			if row == nil {
				continue
			}
			entry := map[string]any{"cursor": row.Cursor}
			if row.Seq > 0 {
				entry["seq"] = row.Seq
			}
			if row.Envelope != nil {
				entry["envelope"] = normalizeEnvelopeForJSON(EnvelopeFromProto(row.Envelope))
			}
			replayed = append(replayed, entry)
		}
		res := map[string]any{"replayed": replayed}
		if ra.Room != nil {
			res["room"] = roomToMap(RoomFromProto(ra.Room))
		}
		if ra.Status != "" {
			res["status"] = ra.Status
		}
		wire["result"] = res
		return
	}
	if ra.Room != nil {
		wire["result"] = roomToMap(RoomFromProto(ra.Room))
	} else {
		wire["result"] = nil
	}
}

func roomActionFromInput(inputMap map[string]any) *agentbusv2.RoomActionRequest {
	room, _ := inputMap["name"].(string)
	if room == "" {
		room, _ = inputMap["room"].(string)
	}
	var protoRef *agentbusv2.ProtocolRef
	if pm, ok := inputMap["protocol"].(map[string]any); ok {
		protoRef = protocolRefFromMap(pm)
	}
	var replayLast uint32
	if v, ok := toUint64(inputMap["replay_last"]); ok && v <= math.MaxUint32 {
		replayLast = uint32(v)
	}
	return &agentbusv2.RoomActionRequest{
		Room:       room,
		Protocol:   protoRef,
		ReplayLast: replayLast,
	}
}

func sessionProofToJSONVal(p *agentbusv2.SessionProof) any {
	if p.RawProofJson != "" && json.Valid([]byte(p.RawProofJson)) {
		return json.RawMessage(p.RawProofJson)
	}
	m := map[string]any{}
	if p.Session != "" {
		m["id"] = p.Session
		m["session"] = p.Session
	}
	if p.Device != "" {
		m["device"] = p.Device
	}
	if p.Principal != "" {
		m["principal"] = p.Principal
	}
	if p.Endpoint != "" {
		m["endpoint"] = p.Endpoint
	}
	if p.Op != "" {
		m["op"] = p.Op
	}
	if p.Nonce != "" {
		m["nonce"] = p.Nonce
	}
	if p.TsMs != 0 {
		m["at"] = p.TsMs
		m["ts_ms"] = p.TsMs
	}
	sig := p.SignatureB64
	if sig == "" && len(p.Signature) > 0 {
		sig = base64.StdEncoding.EncodeToString(p.Signature)
	}
	if sig != "" {
		m["sig"] = sig
		m["signature_b64"] = sig
	}
	return m
}

func sessionProofFromJSON(raw json.RawMessage) (*agentbusv2.SessionProof, error) {
	trimmed := bytes.TrimSpace(raw)
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, buserr.Wrap("invalid_json", "malformed RPC session proof JSON", err)
	}
	p := &agentbusv2.SessionProof{
		RawProofJson: string(trimmed),
	}
	if s, ok := m["session"].(string); ok && s != "" {
		p.Session = s
	} else if s, ok := m["id"].(string); ok {
		p.Session = s
	}
	if s, ok := m["device"].(string); ok && s != "" {
		p.Device = s
	} else if s, ok := m["lease"].(string); ok {
		p.Device = s
	}
	p.Principal, _ = m["principal"].(string)
	p.Endpoint, _ = m["endpoint"].(string)
	p.Op, _ = m["op"].(string)
	p.Nonce, _ = m["nonce"].(string)
	if n, ok := toInt64(m["ts_ms"]); ok {
		p.TsMs = n
	} else if n, ok := toInt64(m["at"]); ok {
		p.TsMs = n
	}
	if sig, ok := m["signature_b64"].(string); ok && sig != "" {
		p.SignatureB64 = sig
	} else if sig, ok := m["sig"].(string); ok {
		p.SignatureB64 = sig
	}
	if p.SignatureB64 != "" {
		if rawSig, err := base64.StdEncoding.DecodeString(p.SignatureB64); err == nil && len(rawSig) == ed25519.SignatureSize {
			p.Signature = rawSig
		}
	}
	return p, nil
}

func inferRPCResponseOp(rawResult json.RawMessage) string {
	trimmed := bytes.TrimSpace(rawResult)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "lookup"
	}
	switch trimmed[0] {
	case '"':
		return "tail"
	case '[':
		var arr []map[string]any
		if json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0 {
			if _, hasAddr := arr[0]["address"]; hasAddr {
				return "members"
			}
		}
		return "list"
	case '{':
		var m map[string]any
		if json.Unmarshal(trimmed, &m) != nil {
			return ""
		}
		if _, ok := m["messages"]; ok {
			return "history"
		}
		if _, ok := m["rows"]; ok {
			return "history"
		}
		if _, ok := m["delivered"]; ok {
			return "send"
		}
		if _, ok := m["created"]; ok {
			return "create"
		}
		if _, ok := m["revision"]; ok {
			return "protocol_barrier"
		}
		if _, ok := m["sequence"]; ok {
			return "protocol_barrier"
		}
		if _, ok := m["ok"]; ok {
			return "health"
		}
		if _, ok := m["cursor"]; ok {
			return "tail"
		}
		if _, ok := m["rooms"]; ok {
			return "list"
		}
		if _, ok := m["members"]; ok {
			return "members"
		}
		if _, ok := m["invited"]; ok {
			return "invite"
		}
		if _, ok := m["found"]; ok {
			return "lookup"
		}
		if _, ok := m["name"]; ok {
			return "lookup"
		}
	}
	return ""
}

func unmarshalRPCResultByOp(resp *agentbusv2.AuthorityRPCResponse, op, roomHint, statusHint string, rawResult json.RawMessage) error {
	trimmed := bytes.TrimSpace(rawResult)
	switch op {
	case "health":
		var h struct {
			Ok              bool     `json:"ok"`
			Namespace       string   `json:"namespace"`
			WireCodecs      []string `json:"wire_codecs"`
			ActiveWireCodec string   `json:"active_wire_codec"`
		}
		if err := json.Unmarshal(trimmed, &h); err != nil {
			return buserr.Wrap("bad_response", "decode health RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_Health{
			Health: &agentbusv2.HealthResponse{
				Ok:              h.Ok,
				Namespace:       h.Namespace,
				WireCodecs:      h.WireCodecs,
				ActiveWireCodec: h.ActiveWireCodec,
			},
		}

	case "tail":
		var cur string
		if len(trimmed) > 0 && trimmed[0] == '"' {
			if err := json.Unmarshal(trimmed, &cur); err != nil {
				return buserr.Wrap("bad_response", "decode tail RPC response", err)
			}
		} else {
			var obj struct {
				Cursor string `json:"cursor"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return buserr.Wrap("bad_response", "decode tail RPC response", err)
			}
			cur = obj.Cursor
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_Tail{
			Tail: &agentbusv2.TailResponse{Cursor: cur},
		}

	case "history":
		var page struct {
			Messages []struct {
				Seq      uint64          `json:"seq"`
				Cursor   string          `json:"cursor"`
				Envelope json.RawMessage `json:"envelope"`
			} `json:"messages"`
			Rows []struct {
				Seq      uint64          `json:"seq"`
				Cursor   string          `json:"cursor"`
				Envelope json.RawMessage `json:"envelope"`
			} `json:"rows"`
			NextCursor        string `json:"next_cursor"`
			More              bool   `json:"more"`
			HasMore           bool   `json:"has_more"`
			ArchivedBeforeSeq uint64 `json:"archived_before_seq"`
		}
		if err := json.Unmarshal(trimmed, &page); err != nil {
			return buserr.Wrap("bad_response", "decode history RPC response", err)
		}
		src := page.Messages
		if len(src) == 0 && len(page.Rows) > 0 {
			src = page.Rows
		}
		rows := make([]*agentbusv2.HistoryRow, 0, len(src))
		for _, item := range src {
			var envProto *agentbusv2.Envelope
			if len(bytes.TrimSpace(item.Envelope)) > 0 && string(bytes.TrimSpace(item.Envelope)) != "null" {
				envObj, err := decodeJSONEnvelope(item.Envelope)
				if err != nil {
					return err
				}
				envProto = EnvelopeToProto(envObj)
			}
			seq := item.Seq
			if seq == 0 && item.Cursor != "" {
				if parsed, ok := natsutil.ParseCursor(item.Cursor); ok {
					seq = parsed
				}
			}
			rows = append(rows, &agentbusv2.HistoryRow{
				Seq:      seq,
				Cursor:   item.Cursor,
				Envelope: envProto,
			})
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_History{
			History: &agentbusv2.HistoryResponse{
				Rows:              rows,
				NextCursor:        page.NextCursor,
				HasMore:           page.More || page.HasMore,
				ArchivedBeforeSeq: page.ArchivedBeforeSeq,
			},
		}

	case "send":
		var s struct {
			ID        string   `json:"id"`
			Seq       uint64   `json:"seq"`
			Cursor    string   `json:"cursor"`
			Delivered []string `json:"delivered"`
			Duplicate bool     `json:"duplicate"`
			Ref       string   `json:"ref"`
		}
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return buserr.Wrap("bad_response", "decode send RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_Send{
			Send: &agentbusv2.SendResponse{
				Id:        s.ID,
				Seq:       s.Seq,
				Cursor:    s.Cursor,
				Delivered: s.Delivered,
				Duplicate: s.Duplicate,
				Ref:       s.Ref,
			},
		}

	case "create", "create_room":
		var cr struct {
			Room    *adapters.Room `json:"room"`
			Created bool           `json:"created"`
		}
		if err := json.Unmarshal(trimmed, &cr); err != nil {
			return buserr.Wrap("bad_response", "decode create_room RPC response", err)
		}
		var rmProto *agentbusv2.Room
		if cr.Room != nil {
			rmProto = RoomToProto(*cr.Room)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_CreateRoom{
			CreateRoom: &agentbusv2.CreateRoomResponse{
				Room:    rmProto,
				Created: cr.Created,
			},
		}

	case "update", "update_room":
		rmProto, err := decodeRoomOrWrapped(trimmed)
		if err != nil {
			return buserr.Wrap("bad_response", "decode update_room RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_UpdateRoom{
			UpdateRoom: &agentbusv2.UpdateRoomResponse{Room: rmProto},
		}

	case "invite":
		inv := &agentbusv2.InviteResponse{Room: roomHint}
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var outcomes []adapters.InviteOutcome
			if err := json.Unmarshal(trimmed, &outcomes); err != nil {
				return buserr.Wrap("bad_response", "decode invite RPC response", err)
			}
			for _, o := range outcomes {
				if o.Status == "invited" {
					inv.Invited = append(inv.Invited, o.Address)
				} else {
					inv.Failed = append(inv.Failed, &agentbusv2.InviteFailure{
						Target: o.Address,
						Reason: o.Status,
					})
				}
			}
		} else {
			var obj struct {
				Room    string   `json:"room"`
				Invited []string `json:"invited"`
				Failed  []struct {
					Target string `json:"target"`
					Reason string `json:"reason"`
				} `json:"failed"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return buserr.Wrap("bad_response", "decode invite RPC response", err)
			}
			if obj.Room != "" {
				inv.Room = obj.Room
			}
			inv.Invited = obj.Invited
			for _, f := range obj.Failed {
				inv.Failed = append(inv.Failed, &agentbusv2.InviteFailure{
					Target: f.Target,
					Reason: f.Reason,
				})
			}
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_Invite{Invite: inv}

	case "join", "join_room":
		ra, err := decodeRoomActionResp(trimmed, statusHint)
		if err != nil {
			return buserr.Wrap("bad_response", "decode join_room RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_JoinRoom{JoinRoom: ra}

	case "leave", "leave_room":
		ra, err := decodeRoomActionResp(trimmed, statusHint)
		if err != nil {
			return buserr.Wrap("bad_response", "decode leave_room RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_LeaveRoom{LeaveRoom: ra}

	case "archive", "archive_room":
		ra, err := decodeRoomActionResp(trimmed, statusHint)
		if err != nil {
			return buserr.Wrap("bad_response", "decode archive_room RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_ArchiveRoom{ArchiveRoom: ra}

	case "members":
		mr := &agentbusv2.MembersResponse{Room: roomHint}
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var members []adapters.RoomMember
			if err := json.Unmarshal(trimmed, &members); err != nil {
				return buserr.Wrap("bad_response", "decode members RPC response", err)
			}
			for _, m := range members {
				mr.Members = append(mr.Members, &agentbusv2.RoomMember{
					Address: m.Address,
					Status:  m.Status,
					At:      m.At,
				})
			}
		} else {
			var obj struct {
				Room    string                `json:"room"`
				Members []adapters.RoomMember `json:"members"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return buserr.Wrap("bad_response", "decode members RPC response", err)
			}
			if obj.Room != "" {
				mr.Room = obj.Room
			}
			for _, m := range obj.Members {
				mr.Members = append(mr.Members, &agentbusv2.RoomMember{
					Address: m.Address,
					Status:  m.Status,
					At:      m.At,
				})
			}
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_Members{Members: mr}

	case "lookup":
		if string(trimmed) == "null" {
			resp.Result = &agentbusv2.AuthorityRPCResponse_Lookup{
				Lookup: &agentbusv2.LookupResponse{Found: false},
			}
			return nil
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			return buserr.Wrap("bad_response", "decode lookup RPC response", err)
		}
		if _, hasFound := probe["found"]; hasFound {
			var obj struct {
				Room  *adapters.Room `json:"room"`
				Found bool           `json:"found"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return buserr.Wrap("bad_response", "decode lookup RPC response", err)
			}
			var rmProto *agentbusv2.Room
			if obj.Room != nil {
				rmProto = RoomToProto(*obj.Room)
			}
			resp.Result = &agentbusv2.AuthorityRPCResponse_Lookup{
				Lookup: &agentbusv2.LookupResponse{Room: rmProto, Found: obj.Found},
			}
			return nil
		}
		var rm adapters.Room
		if err := json.Unmarshal(trimmed, &rm); err != nil {
			return buserr.Wrap("bad_response", "decode lookup RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_Lookup{
			Lookup: &agentbusv2.LookupResponse{Room: RoomToProto(rm), Found: true},
		}

	case "list", "list_rooms":
		lr := &agentbusv2.ListRoomsResponse{}
		var rooms []adapters.Room
		if len(trimmed) > 0 && trimmed[0] == '[' {
			if err := json.Unmarshal(trimmed, &rooms); err != nil {
				return buserr.Wrap("bad_response", "decode list_rooms RPC response", err)
			}
		} else {
			var obj struct {
				Rooms []adapters.Room `json:"rooms"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return buserr.Wrap("bad_response", "decode list_rooms RPC response", err)
			}
			rooms = obj.Rooms
		}
		for _, rm := range rooms {
			lr.Rooms = append(lr.Rooms, RoomToProto(rm))
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_ListRooms{ListRooms: lr}

	case "protocol_barrier":
		var pb struct {
			Ok              bool   `json:"ok"`
			Revision        string `json:"revision"`
			Sequence        uint64 `json:"sequence"`
			ActiveWireCodec string `json:"active_wire_codec"`
		}
		if err := json.Unmarshal(trimmed, &pb); err != nil {
			return buserr.Wrap("bad_response", "decode protocol_barrier RPC response", err)
		}
		resp.Result = &agentbusv2.AuthorityRPCResponse_ProtocolBarrier{
			ProtocolBarrier: &agentbusv2.ProtocolBarrierResponse{
				Ok:              pb.Ok,
				Revision:        pb.Revision,
				Sequence:        pb.Sequence,
				ActiveWireCodec: pb.ActiveWireCodec,
			},
		}

	default:
		return buserr.New("bad_response", fmt.Sprintf("unable to decode RPC response for op %q", op))
	}
	return nil
}

func decodeRoomOrWrapped(trimmed []byte) (*agentbusv2.Room, error) {
	if string(trimmed) == "null" {
		return nil, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return nil, err
	}
	if rawRoom, hasRoom := probe["room"]; hasRoom {
		if string(bytes.TrimSpace(rawRoom)) == "null" {
			return nil, nil
		}
		var rm adapters.Room
		if err := json.Unmarshal(rawRoom, &rm); err != nil {
			return nil, err
		}
		return RoomToProto(rm), nil
	}
	var rm adapters.Room
	if err := json.Unmarshal(trimmed, &rm); err != nil {
		return nil, err
	}
	return RoomToProto(rm), nil
}

func decodeRoomActionResp(trimmed []byte, statusHint string) (*agentbusv2.RoomActionResponse, error) {
	if string(trimmed) == "null" {
		return &agentbusv2.RoomActionResponse{Status: statusHint}, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return nil, err
	}
	if _, hasRoom := probe["room"]; hasRoom {
		var obj struct {
			Room     *adapters.Room `json:"room"`
			Status   string         `json:"status"`
			Replayed []struct {
				Seq      uint64          `json:"seq"`
				Cursor   string          `json:"cursor"`
				Envelope json.RawMessage `json:"envelope"`
			} `json:"replayed"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, err
		}
		var rmProto *agentbusv2.Room
		if obj.Room != nil {
			rmProto = RoomToProto(*obj.Room)
		}
		st := obj.Status
		if st == "" {
			st = statusHint
		}
		var replayed []*agentbusv2.HistoryRow
		for _, item := range obj.Replayed {
			var envProto *agentbusv2.Envelope
			if len(bytes.TrimSpace(item.Envelope)) > 0 && string(bytes.TrimSpace(item.Envelope)) != "null" {
				envObj, err := decodeJSONEnvelope(item.Envelope)
				if err != nil {
					return nil, err
				}
				envProto = EnvelopeToProto(envObj)
			}
			seq := item.Seq
			if seq == 0 && item.Cursor != "" {
				if parsed, ok := natsutil.ParseCursor(item.Cursor); ok {
					seq = parsed
				}
			}
			replayed = append(replayed, &agentbusv2.HistoryRow{
				Seq:      seq,
				Cursor:   item.Cursor,
				Envelope: envProto,
			})
		}
		return &agentbusv2.RoomActionResponse{Room: rmProto, Status: st, Replayed: replayed}, nil
	}
	var rm adapters.Room
	if err := json.Unmarshal(trimmed, &rm); err != nil {
		return nil, err
	}
	return &agentbusv2.RoomActionResponse{
		Room:   RoomToProto(rm),
		Status: statusHint,
	}, nil
}
