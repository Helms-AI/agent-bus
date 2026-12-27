package wire

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func strPtr(s string) *string   { return &s }
func f64Ptr(v float64) *float64 { return &v }

func sampleHex64(ch byte) string {
	return strings.Repeat(string(ch), 64)
}

func makeRealisticEnvelope(t testing.TB, kp *crypto.Ed25519Keypair) *envelope.Envelope {
	t.Helper()
	env, err := envelope.CreateEnvelope(envelope.CreateInput{
		ID:      "0195f8a2-7b3c-7d4e-8f90-123456789abc",
		Room:    strPtr("engineering-ops"),
		Thread:  "PROJ-42",
		From:    "worker-alpha",
		To:      "coordinator",
		Marker:  "PROGRESS",
		Subject: "Completed transport framing verification",
		Body:    "All canonical backbone events and authority RPC payloads passed round-trip serialization checks cleanly.",
		Refs:    []string{"https://example.invalid/pr/128", "commit:0123456789abcdef"},
		ReplyTo: strPtr("0195f8a2-7b3c-7d4e-8f90-000000000001"),
		Needs:   "ack",
		TS:      "2026-04-10T15:30:45.123Z",
		TTL:     f64Ptr(300),
		Via:     []string{"nats"},
		V:       strPtr("abcdef0123456789abcdef0123456789abcdef01"),
		Protocol: &envelope.ProtocolRef{
			ID:       "core.default",
			Sequence: 7,
			Revision: sampleHex64('a'),
			Digest:   sampleHex64('b'),
		},
		ProtocolFields: map[string]any{
			"priority": "high",
			"attempt":  int64(2),
			"verified": true,
		},
	})
	if err != nil {
		t.Fatalf("CreateEnvelope failed: %v", err)
	}
	if kp != nil {
		sig, err := crypto.SignTuple(env.SigningTuple(), kp.PrivateKey)
		if err != nil {
			t.Fatalf("SignTuple failed: %v", err)
		}
		env.SessionAuth = &envelope.SessionAuth{
			ID:  sampleHex64('c'),
			Sig: sig,
		}
	}
	return env
}

func TestConverters(t *testing.T) {
	// Needs
	for _, tc := range []struct {
		s string
		p agentbusv2.Needs
	}{
		{"none", agentbusv2.Needs_NEEDS_NONE},
		{"ack", agentbusv2.Needs_NEEDS_ACK},
		{"answer", agentbusv2.Needs_NEEDS_ANSWER},
		{"", agentbusv2.Needs_NEEDS_UNSPECIFIED},
	} {
		if got := NeedsToProto(tc.s); got != tc.p {
			t.Fatalf("NeedsToProto(%q) = %v, want %v", tc.s, got, tc.p)
		}
		if got := NeedsFromProto(tc.p); got != tc.s {
			t.Fatalf("NeedsFromProto(%v) = %q, want %q", tc.p, got, tc.s)
		}
	}

	// RoomState
	for _, tc := range []struct {
		s string
		p agentbusv2.RoomState
	}{
		{"open", agentbusv2.RoomState_ROOM_STATE_OPEN},
		{"archived", agentbusv2.RoomState_ROOM_STATE_ARCHIVED},
		{"", agentbusv2.RoomState_ROOM_STATE_UNSPECIFIED},
	} {
		if got := RoomStateToProto(tc.s); got != tc.p {
			t.Fatalf("RoomStateToProto(%q) = %v, want %v", tc.s, got, tc.p)
		}
		if got := RoomStateFromProto(tc.p); got != tc.s {
			t.Fatalf("RoomStateFromProto(%v) = %q, want %q", tc.p, got, tc.s)
		}
	}

	// WireCodec
	for _, tc := range []struct {
		s string
		p agentbusv2.WireCodecKind
	}{
		{CodecJSONV1, agentbusv2.WireCodecKind_WIRE_CODEC_KIND_JSON_V1},
		{CodecProtobufV2, agentbusv2.WireCodecKind_WIRE_CODEC_KIND_PROTOBUF_V2},
		{"", agentbusv2.WireCodecKind_WIRE_CODEC_KIND_UNSPECIFIED},
	} {
		if got := WireCodecToProto(tc.s); got != tc.p {
			t.Fatalf("WireCodecToProto(%q) = %v, want %v", tc.s, got, tc.p)
		}
		if got := WireCodecFromProto(tc.p); got != tc.s {
			t.Fatalf("WireCodecFromProto(%v) = %q, want %q", tc.p, got, tc.s)
		}
	}

	// FieldValue
	fvStr, err := FieldValueToProto("hello")
	if err != nil || FieldValueFromProto(fvStr) != "hello" {
		t.Fatalf("string FieldValue round-trip failed: %v %v", fvStr, err)
	}
	fvInt, err := FieldValueToProto(float64(42))
	if err != nil || FieldValueFromProto(fvInt) != int64(42) {
		t.Fatalf("int FieldValue round-trip failed: %v %v", fvInt, err)
	}
	fvNum, err := FieldValueToProto(json.Number("9007199254740991"))
	if err != nil || FieldValueFromProto(fvNum) != int64(9007199254740991) {
		t.Fatalf("json.Number FieldValue round-trip failed: %v %v", fvNum, err)
	}
	fvBool, err := FieldValueToProto(true)
	if err != nil || FieldValueFromProto(fvBool) != true {
		t.Fatalf("bool FieldValue round-trip failed: %v %v", fvBool, err)
	}
	if _, err := FieldValueToProto(3.14); err == nil {
		t.Fatal("expected error for non-integer float64 FieldValue")
	}
	if _, err := FieldValueToProto([]string{"bad"}); err == nil {
		t.Fatal("expected error for unsupported slice FieldValue")
	}
	if FieldValueFromProto(nil) != nil {
		t.Fatal("expected nil for nil FieldValue")
	}

	// ProtocolRef
	pr := &envelope.ProtocolRef{
		ID:       "core.default",
		Sequence: 11,
		Revision: sampleHex64('1'),
		Digest:   sampleHex64('2'),
	}
	if got := ProtocolRefFromProto(ProtocolRefToProto(pr)); !reflect.DeepEqual(got, pr) {
		t.Fatalf("ProtocolRef round-trip mismatch:\ngot:  %+v\nwant: %+v", got, pr)
	}
	if ProtocolRefToProto(nil) != nil || ProtocolRefFromProto(nil) != nil {
		t.Fatal("nil ProtocolRef should stay nil")
	}

	// Room
	rm := adapters.Room{
		Name:       "ops-room",
		Purpose:    "operations coordination",
		Subject:    strPtr("PROJ-10"),
		Private:    true,
		Owner:      "alice",
		State:      "archived",
		CreatedAt:  "2026-04-10T10:00:00.000Z",
		ArchivedAt: strPtr("2026-04-10T12:00:00.000Z"),
		Refs:       []string{"https://example.invalid/runbook/1"},
	}
	rmProto := RoomToProto(rm)
	if rmProto.CreatedUnixNs == 0 || rmProto.ArchivedUnixNs == 0 {
		t.Fatalf("expected unix ns timestamps populated on Room proto: %+v", rmProto)
	}
	gotRoom := RoomFromProto(rmProto)
	if !reflect.DeepEqual(gotRoom, rm) {
		t.Fatalf("Room round-trip mismatch:\ngot:  %+v\nwant: %+v", gotRoom, rm)
	}
}

func TestEnvelopeRoundTripBothCodecs(t *testing.T) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair failed: %v", err)
	}

	minimal, err := envelope.CreateEnvelope(envelope.CreateInput{
		ID:      "env-minimal-1",
		Thread:  "general",
		From:    "alice",
		To:      "bob",
		Marker:  "INFO",
		Subject: "Minimal check",
		Body:    "Hello",
		Needs:   "none",
		TS:      "2026-04-10T15:00:00.000Z",
	})
	if err != nil {
		t.Fatalf("CreateEnvelope minimal failed: %v", err)
	}
	full := makeRealisticEnvelope(t, kp)

	// Verify SessionAuth populates BOTH raw 64B signature and signature_b64.
	fullProto := EnvelopeToProto(full)
	if fullProto.SessionAuth == nil {
		t.Fatal("expected SessionAuth in proto")
	}
	if len(fullProto.SessionAuth.Signature) != ed25519.SignatureSize {
		t.Fatalf("expected 64B raw signature, got %d bytes", len(fullProto.SessionAuth.Signature))
	}
	if fullProto.SessionAuth.SignatureB64 != full.SessionAuth.Sig {
		t.Fatalf("signature_b64 mismatch: got %q want %q", fullProto.SessionAuth.SignatureB64, full.SessionAuth.Sig)
	}

	// Verify EnvelopeFromProto works when only raw Signature is populated.
	rawOnlyProto := proto.Clone(fullProto).(*agentbusv2.Envelope)
	rawOnlyProto.SessionAuth.SignatureB64 = ""
	if fromRaw := EnvelopeFromProto(rawOnlyProto); fromRaw.SessionAuth.Sig != full.SessionAuth.Sig {
		t.Fatalf("EnvelopeFromProto failed to reconstruct sig from raw 64B signature: got %q want %q", fromRaw.SessionAuth.Sig, full.SessionAuth.Sig)
	}

	// Verify EnvelopeFromProto works when only SignatureB64 is populated.
	b64OnlyProto := proto.Clone(fullProto).(*agentbusv2.Envelope)
	b64OnlyProto.SessionAuth.Signature = nil
	if fromB64 := EnvelopeFromProto(b64OnlyProto); fromB64.SessionAuth.Sig != full.SessionAuth.Sig {
		t.Fatalf("EnvelopeFromProto failed to preserve signature_b64: got %q want %q", fromB64.SessionAuth.Sig, full.SessionAuth.Sig)
	}

	for _, codec := range []Codec{NewJSONv1Codec(), NewProtobufV2Codec()} {
		for _, tc := range []struct {
			name string
			env  *envelope.Envelope
		}{
			{"minimal", minimal},
			{"full", full},
		} {
			t.Run(codec.Name()+"/"+tc.name, func(t *testing.T) {
				raw, err := codec.MarshalEnvelope(tc.env)
				if err != nil {
					t.Fatalf("MarshalEnvelope failed: %v", err)
				}
				if codec.Name() == CodecProtobufV2 && !IsProtobufV2(raw) {
					t.Fatalf("expected MagicV2 prefix for protobuf-v2")
				}
				if codec.Name() == CodecJSONV1 && IsProtobufV2(raw) {
					t.Fatalf("unexpected MagicV2 prefix on json-v1")
				}
				got, err := codec.UnmarshalEnvelope(raw)
				if err != nil {
					t.Fatalf("UnmarshalEnvelope failed: %v", err)
				}
				if got.Refs == nil || got.Via == nil {
					t.Fatalf("expected non-nil Refs and Via slices, got refs=%v via=%v", got.Refs, got.Via)
				}
				if !reflect.DeepEqual(got, tc.env) {
					t.Fatalf("envelope round-trip mismatch:\ngot:  %+v\nwant: %+v", got, tc.env)
				}
				if err := envelope.Validate(got); err != nil {
					t.Fatalf("round-tripped envelope failed Validate: %v", err)
				}
			})
		}
	}
}

func TestBackboneEventAllEightKindsRoundTrip(t *testing.T) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair failed: %v", err)
	}
	env := makeRealisticEnvelope(t, kp)

	events := []struct {
		name         string
		expectedKind string
		ev           *agentbusv2.BackboneEvent
	}{
		{
			name:         "post",
			expectedKind: "post",
			ev: &agentbusv2.BackboneEvent{
				V:        1,
				Seq:      1,
				Cursor:   natsutil.CursorFor(1),
				Ts:       env.TS,
				TsUnixNs: parseTimestampUnixNs(env.TS),
				Source:   "nats",
				Body: &agentbusv2.BackboneEvent_Post{
					Post: &agentbusv2.PostEvent{
						Envelope: EnvelopeToProto(env),
						Targets:  []string{"coordinator", "worker-beta"},
					},
				},
			},
		},
		{
			name:         "create",
			expectedKind: "create",
			ev: &agentbusv2.BackboneEvent{
				V:        1,
				Seq:      2,
				Cursor:   natsutil.CursorFor(2),
				Ts:       "2026-04-10T15:31:00.000Z",
				TsUnixNs: parseTimestampUnixNs("2026-04-10T15:31:00.000Z"),
				Source:   "nats",
				Body: &agentbusv2.BackboneEvent_CreateRoom{
					CreateRoom: &agentbusv2.CreateRoomEvent{
						Room: RoomToProto(adapters.Room{
							Name:      "engineering-ops",
							Purpose:   "delivery coordination",
							Subject:   strPtr("PROJ-42"),
							Private:   true,
							Owner:     "alice",
							State:     "open",
							CreatedAt: "2026-04-10T15:31:00.000Z",
							Refs:      []string{"https://example.invalid/doc/1"},
						}),
					},
				},
			},
		},
		{
			name:         "update_set_fields",
			expectedKind: "update",
			ev: &agentbusv2.BackboneEvent{
				V:        1,
				Seq:      3,
				Cursor:   natsutil.CursorFor(3),
				Ts:       "2026-04-10T15:32:00.000Z",
				TsUnixNs: parseTimestampUnixNs("2026-04-10T15:32:00.000Z"),
				Body: &agentbusv2.BackboneEvent_UpdateRoom{
					UpdateRoom: &agentbusv2.UpdateRoomEvent{
						Name: "engineering-ops",
						Changes: &agentbusv2.RoomUpdateChanges{
							Purpose:     strPtr("updated purpose"),
							Subject:     strPtr("PROJ-99"),
							ReplaceRefs: true,
							Refs:        []string{"https://example.invalid/doc/2"},
						},
					},
				},
			},
		},
		{
			name:         "update_clear_subject_and_refs",
			expectedKind: "update",
			ev: &agentbusv2.BackboneEvent{
				V:      1,
				Seq:    4,
				Cursor: natsutil.CursorFor(4),
				Body: &agentbusv2.BackboneEvent_UpdateRoom{
					UpdateRoom: &agentbusv2.UpdateRoomEvent{
						Name: "engineering-ops",
						Changes: &agentbusv2.RoomUpdateChanges{
							ClearSubject: true,
							ReplaceRefs:  true,
							Refs:         []string{},
						},
					},
				},
			},
		},
		{
			name:         "members",
			expectedKind: "members",
			ev: &agentbusv2.BackboneEvent{
				V:      1,
				Seq:    5,
				Cursor: natsutil.CursorFor(5),
				Body: &agentbusv2.BackboneEvent_Members{
					Members: &agentbusv2.MembersEvent{
						Name: "engineering-ops",
						Changes: []*agentbusv2.MemberChange{
							{Address: "bob", Status: "invited"},
							{Address: "carol", Status: "member"},
						},
					},
				},
			},
		},
		{
			name:         "archive",
			expectedKind: "archive",
			ev: &agentbusv2.BackboneEvent{
				V:        1,
				Seq:      6,
				Cursor:   natsutil.CursorFor(6),
				Ts:       "2026-04-10T16:00:00.000Z",
				TsUnixNs: parseTimestampUnixNs("2026-04-10T16:00:00.000Z"),
				Body: &agentbusv2.BackboneEvent_ArchiveRoom{
					ArchiveRoom: &agentbusv2.ArchiveRoomEvent{
						Name: "engineering-ops",
						At:   "2026-04-10T16:00:00.000Z",
					},
				},
			},
		},
		{
			name:         "protocol",
			expectedKind: "protocol",
			ev: &agentbusv2.BackboneEvent{
				V:      1,
				Seq:    7,
				Cursor: natsutil.CursorFor(7),
				Body: &agentbusv2.BackboneEvent_ProtocolBarrier{
					ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{
						Previous: sampleHex64('0'),
						Ref: &agentbusv2.ProtocolRef{
							Id:       "core.default",
							Sequence: 8,
							Revision: sampleHex64('d'),
							Digest:   sampleHex64('e'),
						},
					},
				},
			},
		},
		{
			name:         "binding",
			expectedKind: "binding",
			ev: &agentbusv2.BackboneEvent{
				V:      1,
				Seq:    8,
				Cursor: natsutil.CursorFor(8),
				Body: &agentbusv2.BackboneEvent_Binding{
					Binding: &agentbusv2.BindingEvent{
						Endpoint:  "worker-alpha.sess1",
						Principal: "worker-alpha",
					},
				},
			},
		},
		{
			name:         "runtime",
			expectedKind: "runtime",
			ev: &agentbusv2.BackboneEvent{
				V:        1,
				Seq:      9,
				Cursor:   natsutil.CursorFor(9),
				Ts:       "2026-04-10T16:05:00.000Z",
				TsUnixNs: parseTimestampUnixNs("2026-04-10T16:05:00.000Z"),
				Source:   "extension-host",
				Body: &agentbusv2.BackboneEvent_Runtime{
					Runtime: &agentbusv2.RuntimeEvent{
						Id:        "evt-runtime-9",
						EventType: "extension.checkpoint",
						Tier:      "runtime",
						Actor:     "wiretap-1",
						DataJson:  `{"ok":true,"seq":9}`,
					},
				},
			},
		},
	}

	for _, codec := range []Codec{NewJSONv1Codec(), NewProtobufV2Codec()} {
		for _, tc := range events {
			t.Run(codec.Name()+"/"+tc.name, func(t *testing.T) {
				raw, err := codec.MarshalBackboneEvent(tc.ev)
				if err != nil {
					t.Fatalf("MarshalBackboneEvent failed: %v", err)
				}
				if codec.Name() == CodecJSONV1 {
					var m map[string]any
					if err := json.Unmarshal(raw, &m); err != nil {
						t.Fatalf("JSON output invalid: %v", err)
					}
					if m["v"] != float64(1) {
						t.Fatalf("expected v=1 in v1.4.0 JSON, got %v", m["v"])
					}
					if m["kind"] != tc.expectedKind {
						t.Fatalf("expected kind=%q, got %v", tc.expectedKind, m["kind"])
					}
				}
				got, err := codec.UnmarshalBackboneEvent(raw)
				if err != nil {
					t.Fatalf("UnmarshalBackboneEvent failed: %v", err)
				}
				if !proto.Equal(got, tc.ev) {
					t.Fatalf("BackboneEvent round-trip mismatch:\ngot:  %v\nwant: %v", got, tc.ev)
				}
			})
		}
	}

	// Verify BackboneEventToMap and explicit seq override in BackboneEventFromJSON.
	legacyMembers := []byte(`{"v":1,"kind":"members","name":"ops","changes":[["alice","member"],["bob","invited"]]}`)
	parsed, err := BackboneEventFromJSON(42, legacyMembers)
	if err != nil {
		t.Fatalf("BackboneEventFromJSON failed: %v", err)
	}
	if parsed.Seq != 42 || parsed.Cursor != natsutil.CursorFor(42) {
		t.Fatalf("expected seq=42 cursor=%s, got seq=%d cursor=%s", natsutil.CursorFor(42), parsed.Seq, parsed.Cursor)
	}
	asMap := BackboneEventToMap(parsed)
	if asMap["kind"] != "members" || asMap["name"] != "ops" || asMap["v"] != 1 {
		t.Fatalf("unexpected BackboneEventToMap output: %#v", asMap)
	}
}

func TestAuthorityRPCRoundTripBothCodecs(t *testing.T) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair failed: %v", err)
	}
	env := makeRealisticEnvelope(t, kp)
	protoRef := &agentbusv2.ProtocolRef{
		Id:       "core.default",
		Sequence: 4,
		Revision: sampleHex64('a'),
		Digest:   sampleHex64('b'),
	}
	rmProto := RoomToProto(adapters.Room{
		Name:      "ops",
		Purpose:   "operations",
		Subject:   strPtr("PROJ-7"),
		Private:   false,
		Owner:     "alice",
		State:     "open",
		CreatedAt: "2026-04-10T12:00:00.000Z",
		Refs:      []string{"https://example.invalid/ref/1"},
	})
	curveSender, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair failed: %v", err)
	}
	defer curveSender.Wipe()
	curveRecip, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair failed: %v", err)
	}
	defer curveRecip.Wipe()
	recipPub, _ := curveRecip.PublicKey()
	sealedFrame, err := SealFrame(curveSender, recipPub, []byte(`{"v":1,"result":{"ok":true}}`))
	if err != nil {
		t.Fatalf("SealFrame failed: %v", err)
	}

	rawProofSig := make([]byte, ed25519.SignatureSize)
	for i := range rawProofSig {
		rawProofSig[i] = byte(i + 1)
	}
	proofSigB64 := base64.StdEncoding.EncodeToString(rawProofSig)
	legacyProofJSON := `{"at":1712760000000,"id":"sess-1","lease":"lease-1","sig":"` + proofSigB64 + `"}`

	requests := []struct {
		name string
		req  *agentbusv2.AuthorityRPCRequest
	}{
		{
			name: "health",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "health",
				Nonce:       "n1",
				Payload:     &agentbusv2.AuthorityRPCRequest_Health{Health: &agentbusv2.HealthRequest{}},
			},
		},
		{
			name: "tail",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "tail",
				Nonce:       "n2",
				Payload:     &agentbusv2.AuthorityRPCRequest_Tail{Tail: &agentbusv2.TailRequest{}},
			},
		},
		{
			name: "history",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "history",
				Nonce:       "n3",
				Payload: &agentbusv2.AuthorityRPCRequest_History{
					History: &agentbusv2.HistoryRequest{Since: natsutil.CursorFor(5), Limit: 50},
				},
			},
		},
		{
			name: "send_with_proof",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "send",
				Nonce:       "n4",
				Endpoint:    "worker-alpha",
				ResponseKey: recipPub,
				Proof: &agentbusv2.SessionProof{
					Session:      "sess-1",
					Device:       "lease-1",
					TsMs:         1712760000000,
					Signature:    rawProofSig,
					SignatureB64: proofSigB64,
					RawProofJson: legacyProofJSON,
				},
				Payload: &agentbusv2.AuthorityRPCRequest_Send{
					Send: &agentbusv2.SendRequest{Envelope: EnvelopeToProto(env)},
				},
			},
		},
		{
			name: "create_room",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "create",
				Nonce:       "n5",
				Payload: &agentbusv2.AuthorityRPCRequest_CreateRoom{
					CreateRoom: &agentbusv2.CreateRoomRequest{
						Name:     "ops",
						Purpose:  "operations",
						Subject:  strPtr("PROJ-7"),
						Private:  true,
						Refs:     []string{"https://example.invalid/ref/1"},
						Protocol: protoRef,
					},
				},
			},
		},
		{
			name: "update_room",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "update",
				Nonce:       "n6",
				Payload: &agentbusv2.AuthorityRPCRequest_UpdateRoom{
					UpdateRoom: &agentbusv2.UpdateRoomRequest{
						Name:         "ops",
						Purpose:      strPtr("new purpose"),
						ClearSubject: true,
						ReplaceRefs:  true,
						Refs:         []string{"https://example.invalid/ref/2"},
						Protocol:     protoRef,
					},
				},
			},
		},
		{
			name: "invite",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "invite",
				Nonce:       "n7",
				Payload: &agentbusv2.AuthorityRPCRequest_Invite{
					Invite: &agentbusv2.InviteRequest{
						Room:     "ops",
						Targets:  []string{"bob", "carol"},
						Protocol: protoRef,
					},
				},
			},
		},
		{
			name: "join_room",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "join",
				Nonce:       "n8",
				Payload: &agentbusv2.AuthorityRPCRequest_JoinRoom{
					JoinRoom: &agentbusv2.RoomActionRequest{Room: "ops", Protocol: protoRef},
				},
			},
		},
		{
			name: "leave_room",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "leave",
				Nonce:       "n9",
				Payload: &agentbusv2.AuthorityRPCRequest_LeaveRoom{
					LeaveRoom: &agentbusv2.RoomActionRequest{Room: "ops", Protocol: protoRef},
				},
			},
		},
		{
			name: "archive_room",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "archive",
				Nonce:       "n10",
				Payload: &agentbusv2.AuthorityRPCRequest_ArchiveRoom{
					ArchiveRoom: &agentbusv2.RoomActionRequest{Room: "ops", Protocol: protoRef},
				},
			},
		},
		{
			name: "members",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "members",
				Nonce:       "n11",
				Payload:     &agentbusv2.AuthorityRPCRequest_Members{Members: &agentbusv2.MembersRequest{Room: "ops"}},
			},
		},
		{
			name: "lookup",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "lookup",
				Nonce:       "n12",
				Payload:     &agentbusv2.AuthorityRPCRequest_Lookup{Lookup: &agentbusv2.LookupRequest{Name: "ops"}},
			},
		},
		{
			name: "list_rooms",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "list",
				Nonce:       "n13",
				Payload:     &agentbusv2.AuthorityRPCRequest_ListRooms{ListRooms: &agentbusv2.ListRoomsRequest{State: "open"}},
			},
		},
		{
			name: "protocol_barrier",
			req: &agentbusv2.AuthorityRPCRequest{
				WireVersion: 1,
				Op:          "protocol_barrier",
				Nonce:       "n14",
				Payload:     &agentbusv2.AuthorityRPCRequest_ProtocolBarrier{ProtocolBarrier: &agentbusv2.ProtocolBarrierRequest{}},
			},
		},
	}

	for _, codec := range []Codec{NewJSONv1Codec(), NewProtobufV2Codec()} {
		for _, tc := range requests {
			t.Run("req/"+codec.Name()+"/"+tc.name, func(t *testing.T) {
				raw, err := codec.MarshalRPCRequest(tc.req)
				if err != nil {
					t.Fatalf("MarshalRPCRequest failed: %v", err)
				}
				got, err := codec.UnmarshalRPCRequest(raw)
				if err != nil {
					t.Fatalf("UnmarshalRPCRequest failed: %v", err)
				}
				if !proto.Equal(got, tc.req) {
					t.Fatalf("RPC request round-trip mismatch:\ngot:  %v\nwant: %v", got, tc.req)
				}
			})
		}
	}

	responses := []struct {
		name string
		resp *agentbusv2.AuthorityRPCResponse
	}{
		{
			name: "error",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Error: &agentbusv2.BusError{
					Code:      "not_member",
					Message:   "sender is not a room member",
					Category:  "policy",
					Retryable: false,
				},
			},
		},
		{
			name: "sealed",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Sealed: &agentbusv2.SealedFrame{
					WireVersion:    1,
					SenderCurvePub: sealedFrame.SenderCurvePub,
					Ciphertext:     sealedFrame.Ciphertext,
				},
			},
		},
		{
			name: "health",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Health{
					Health: &agentbusv2.HealthResponse{
						Ok:              true,
						Namespace:       "bus",
						WireCodecs:      []string{CodecJSONV1, CodecProtobufV2},
						ActiveWireCodec: CodecProtobufV2,
					},
				},
			},
		},
		{
			name: "tail",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Tail{
					Tail: &agentbusv2.TailResponse{Cursor: natsutil.CursorFor(99)},
				},
			},
		},
		{
			name: "history",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_History{
					History: &agentbusv2.HistoryResponse{
						Rows: []*agentbusv2.HistoryRow{
							{Seq: 10, Cursor: natsutil.CursorFor(10), Envelope: EnvelopeToProto(env)},
						},
						NextCursor: natsutil.CursorFor(10),
						HasMore:    true,
					},
				},
			},
		},
		{
			name: "send",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Send{
					Send: &agentbusv2.SendResponse{
						Id:        env.ID,
						Seq:       11,
						Cursor:    natsutil.CursorFor(11),
						Delivered: []string{"coordinator"},
					},
				},
			},
		},
		{
			name: "create_room",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_CreateRoom{
					CreateRoom: &agentbusv2.CreateRoomResponse{Room: rmProto, Created: true},
				},
			},
		},
		{
			name: "update_room",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_UpdateRoom{
					UpdateRoom: &agentbusv2.UpdateRoomResponse{Room: rmProto},
				},
			},
		},
		{
			name: "invite",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Invite{
					Invite: &agentbusv2.InviteResponse{
						Room:    "ops",
						Invited: []string{"bob"},
						Failed:  []*agentbusv2.InviteFailure{{Target: "carol", Reason: "already_member"}},
					},
				},
			},
		},
		{
			name: "join_room",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_JoinRoom{
					JoinRoom: &agentbusv2.RoomActionResponse{Room: rmProto, Status: "joined"},
				},
			},
		},
		{
			name: "leave_room",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_LeaveRoom{
					LeaveRoom: &agentbusv2.RoomActionResponse{Room: rmProto, Status: "left"},
				},
			},
		},
		{
			name: "archive_room",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_ArchiveRoom{
					ArchiveRoom: &agentbusv2.RoomActionResponse{Room: rmProto, Status: "archived"},
				},
			},
		},
		{
			name: "members",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Members{
					Members: &agentbusv2.MembersResponse{
						Room: "ops",
						Members: []*agentbusv2.RoomMember{
							{Address: "alice", Status: "member", At: "2026-04-10T12:00:00.000Z"},
						},
					},
				},
			},
		},
		{
			name: "lookup_found",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Lookup{
					Lookup: &agentbusv2.LookupResponse{Room: rmProto, Found: true},
				},
			},
		},
		{
			name: "lookup_not_found",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_Lookup{
					Lookup: &agentbusv2.LookupResponse{Found: false},
				},
			},
		},
		{
			name: "list_rooms",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_ListRooms{
					ListRooms: &agentbusv2.ListRoomsResponse{Rooms: []*agentbusv2.Room{rmProto}},
				},
			},
		},
		{
			name: "protocol_barrier",
			resp: &agentbusv2.AuthorityRPCResponse{
				WireVersion: 1,
				Result: &agentbusv2.AuthorityRPCResponse_ProtocolBarrier{
					ProtocolBarrier: &agentbusv2.ProtocolBarrierResponse{
						Ok:              true,
						Revision:        sampleHex64('f'),
						Sequence:        9,
						ActiveWireCodec: CodecProtobufV2,
					},
				},
			},
		},
	}

	for _, codec := range []Codec{NewJSONv1Codec(), NewProtobufV2Codec()} {
		for _, tc := range responses {
			t.Run("resp/"+codec.Name()+"/"+tc.name, func(t *testing.T) {
				raw, err := codec.MarshalRPCResponse(tc.resp)
				if err != nil {
					t.Fatalf("MarshalRPCResponse failed: %v", err)
				}
				got, err := codec.UnmarshalRPCResponse(raw)
				if err != nil {
					t.Fatalf("UnmarshalRPCResponse failed: %v", err)
				}
				if !proto.Equal(got, tc.resp) {
					t.Fatalf("RPC response round-trip mismatch:\ngot:  %v\nwant: %v", got, tc.resp)
				}
			})
		}
	}

	// Verify legacy v1.4.0 JSON responses without "op" hint decode cleanly.
	j := NewJSONv1Codec()
	legacyTail, err := j.UnmarshalRPCResponse([]byte(`{"v":1,"result":"0000000000000007"}`))
	if err != nil || legacyTail.GetTail().GetCursor() != "0000000000000007" {
		t.Fatalf("legacy tail decode failed: resp=%v err=%v", legacyTail, err)
	}
	legacyHealth, err := j.UnmarshalRPCResponse([]byte(`{"v":1,"result":{"ok":true,"namespace":"bus"}}`))
	if err != nil || !legacyHealth.GetHealth().GetOk() || legacyHealth.GetHealth().GetNamespace() != "bus" {
		t.Fatalf("legacy health decode failed: resp=%v err=%v", legacyHealth, err)
	}
	legacyNotFound, err := j.UnmarshalRPCResponse([]byte(`{"v":1,"result":null}`))
	if err != nil || legacyNotFound.GetLookup() == nil || legacyNotFound.GetLookup().Found {
		t.Fatalf("legacy null lookup decode failed: resp=%v err=%v", legacyNotFound, err)
	}
}

func TestSignedFrameVerifyBeforeParse(t *testing.T) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair failed: %v", err)
	}
	otherKP, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair (other) failed: %v", err)
	}

	payload := []byte("canonical-protobuf-payload-bytes")

	for _, dom := range []string{DomainEnvelopeV2, DomainProtocolV2, DomainRPCV2, DomainPresenceV2} {
		frame, err := SignFrame(dom, "key-alpha", payload, kp.PrivateKey)
		if err != nil {
			t.Fatalf("SignFrame(%s) failed: %v", dom, err)
		}
		if frame.WireVersion != 2 || frame.Domain != dom || frame.KeyId != "key-alpha" || len(frame.Signature) != ed25519.SignatureSize {
			t.Fatalf("unexpected SignedFrame metadata: %+v", frame)
		}

		// Cross-check exact cryptographic compatibility with crypto.SignDomain on raw []byte.
		expectedSigB64, err := crypto.SignDomain(dom, payload, kp.PrivateKey, "base64", true)
		if err != nil {
			t.Fatalf("crypto.SignDomain failed: %v", err)
		}
		if base64.StdEncoding.EncodeToString(frame.Signature) != expectedSigB64 {
			t.Fatalf("SignFrame signature does not match crypto.SignDomain")
		}

		// Direct VerifyFrame succeeds.
		verified, err := VerifyFrame(frame, dom, kp.PublicKey)
		if err != nil {
			t.Fatalf("VerifyFrame failed: %v", err)
		}
		if !bytes.Equal(verified, payload) {
			t.Fatalf("verified payload mismatch")
		}

		// Wire round-trip via MarshalSignedFrame + UnmarshalAndVerifyFrame succeeds.
		wireBytes, err := MarshalSignedFrame(frame)
		if err != nil {
			t.Fatalf("MarshalSignedFrame failed: %v", err)
		}
		if !IsProtobufV2(wireBytes) {
			t.Fatal("MarshalSignedFrame must start with MagicV2")
		}
		unmarshaled, err := UnmarshalAndVerifyFrame(wireBytes, dom, kp.PublicKey)
		if err != nil {
			t.Fatalf("UnmarshalAndVerifyFrame failed: %v", err)
		}
		if !proto.Equal(unmarshaled, frame) {
			t.Fatalf("SignedFrame mismatch after wire round-trip")
		}
	}

	frame, err := SignFrame(DomainEnvelopeV2, "key-alpha", payload, kp.PrivateKey)
	if err != nil {
		t.Fatalf("SignFrame failed: %v", err)
	}

	// Tampered payload rejected.
	tamperedPayload := proto.Clone(frame).(*agentbusv2.SignedFrame)
	tamperedPayload.Payload[0] ^= 0xff
	if _, err := VerifyFrame(tamperedPayload, DomainEnvelopeV2, kp.PublicKey); err == nil {
		t.Fatal("expected VerifyFrame to reject tampered payload")
	}
	tamperedWire, err := MarshalSignedFrame(tamperedPayload)
	if err != nil {
		t.Fatalf("MarshalSignedFrame failed: %v", err)
	}
	if got, err := UnmarshalAndVerifyFrame(tamperedWire, DomainEnvelopeV2, kp.PublicKey); err == nil || got != nil {
		t.Fatalf("expected UnmarshalAndVerifyFrame to reject tampered payload and return nil frame, got frame=%v err=%v", got, err)
	}

	// Wrong domain rejected.
	if _, err := VerifyFrame(frame, DomainProtocolV2, kp.PublicKey); err == nil {
		t.Fatal("expected VerifyFrame to reject wrong domain")
	}
	validWire, _ := MarshalSignedFrame(frame)
	if _, err := UnmarshalAndVerifyFrame(validWire, DomainRPCV2, kp.PublicKey); err == nil {
		t.Fatal("expected UnmarshalAndVerifyFrame to reject wrong domain")
	}

	// Wrong public key rejected.
	if _, err := VerifyFrame(frame, DomainEnvelopeV2, otherKP.PublicKey); err == nil {
		t.Fatal("expected VerifyFrame to reject wrong public key")
	}
	if _, err := UnmarshalAndVerifyFrame(validWire, DomainEnvelopeV2, otherKP.PublicKey); err == nil {
		t.Fatal("expected UnmarshalAndVerifyFrame to reject wrong public key")
	}

	// Tampered signature rejected.
	badSig := proto.Clone(frame).(*agentbusv2.SignedFrame)
	badSig.Signature[0] ^= 0x01
	if _, err := VerifyFrame(badSig, DomainEnvelopeV2, kp.PublicKey); err == nil {
		t.Fatal("expected VerifyFrame to reject tampered signature")
	}

	// Wrong wire version rejected.
	badVer := proto.Clone(frame).(*agentbusv2.SignedFrame)
	badVer.WireVersion = 1
	if _, err := VerifyFrame(badVer, DomainEnvelopeV2, kp.PublicKey); err == nil {
		t.Fatal("expected VerifyFrame to reject wrong wire version")
	}

	// Missing MagicV2 header rejected.
	if _, err := UnmarshalAndVerifyFrame([]byte(`{"json":true}`), DomainEnvelopeV2, kp.PublicKey); err == nil {
		t.Fatal("expected UnmarshalAndVerifyFrame to reject non-v2 frame")
	}
}

func TestSealedFrameRoundTripAndTamperRejection(t *testing.T) {
	senderKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair sender failed: %v", err)
	}
	defer senderKP.Wipe()
	recipKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair recipient failed: %v", err)
	}
	defer recipKP.Wipe()
	otherKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair other failed: %v", err)
	}
	defer otherKP.Wipe()

	recipPub, _ := recipKP.PublicKey()
	otherPub, _ := otherKP.PublicKey()
	plaintext := []byte("binary-rpc-response-payload-for-sealed-frame-check")

	sealed, err := SealFrame(senderKP, recipPub, plaintext)
	if err != nil {
		t.Fatalf("SealFrame failed: %v", err)
	}
	if sealed.WireVersion != 2 || len(sealed.Ciphertext) == 0 {
		t.Fatalf("unexpected SealedFrame: %+v", sealed)
	}

	opened, err := OpenFrame(recipKP, sealed)
	if err != nil {
		t.Fatalf("OpenFrame failed: %v", err)
	}
	if !bytes.Equal(opened, plaintext) {
		t.Fatalf("opened plaintext mismatch: got %q want %q", opened, plaintext)
	}

	// Tampered ciphertext rejected.
	tampered := proto.Clone(sealed).(*agentbusv2.SealedFrame)
	tampered.Ciphertext[len(tampered.Ciphertext)-1] ^= 0xff
	if _, err := OpenFrame(recipKP, tampered); err == nil {
		t.Fatal("expected OpenFrame to reject tampered ciphertext")
	}

	// Wrong recipient key rejected.
	if _, err := OpenFrame(otherKP, sealed); err == nil {
		t.Fatal("expected OpenFrame to reject wrong recipient key")
	}

	// Wrong sender pubkey rejected.
	wrongSender := proto.Clone(sealed).(*agentbusv2.SealedFrame)
	wrongSender.SenderCurvePub = otherPub
	if _, err := OpenFrame(recipKP, wrongSender); err == nil {
		t.Fatal("expected OpenFrame to reject wrong sender public key")
	}

	// Invalid recipient pubkey on SealFrame rejected.
	if _, err := SealFrame(senderKP, "not-a-curve-key", plaintext); err == nil {
		t.Fatal("expected SealFrame to reject invalid recipient curve key")
	}
}

func TestDetectNegotiateByNameAndProtoJSON(t *testing.T) {
	// ByName
	c1, err := ByName(CodecJSONV1)
	if err != nil || c1.Name() != CodecJSONV1 || c1.WireVersion() != 1 || c1.ContentType() != ContentTypeJSONV1 {
		t.Fatalf("ByName(json-v1) failed: c=%v err=%v", c1, err)
	}
	c2, err := ByName(CodecProtobufV2)
	if err != nil || c2.Name() != CodecProtobufV2 || c2.WireVersion() != 2 || c2.ContentType() != ContentTypeProtobufV2 {
		t.Fatalf("ByName(protobuf-v2) failed: c=%v err=%v", c2, err)
	}
	if _, err := ByName("xml-v0"); err == nil {
		t.Fatal("expected ByName to fail on unknown codec")
	}

	// IsProtobufV2
	if !IsProtobufV2([]byte{'A', 'B', '2', 0x00, 0x0a}) {
		t.Fatal("expected IsProtobufV2 true for AB2\\x00 prefix")
	}
	if IsProtobufV2([]byte{'A', 'B', '2'}) || IsProtobufV2([]byte(`{"id":"1"}`)) {
		t.Fatal("expected IsProtobufV2 false for short or JSON payload")
	}

	// Detect: magic prefix, header, and legacy JSON fallback.
	protoSample := append([]byte{}, MagicV2[:]...)
	legacyJSON := []byte(`{"id":"1"}`)
	if got := Detect("", protoSample); got.Name() != CodecProtobufV2 {
		t.Fatalf("Detect(magic) = %s, want protobuf-v2", got.Name())
	}
	if got := Detect(ContentTypeJSONV1, protoSample); got.Name() != CodecProtobufV2 {
		t.Fatalf("Detect(json header + magic bytes) = %s, want protobuf-v2", got.Name())
	}
	if got := Detect(ContentTypeProtobufV2, nil); got.Name() != CodecProtobufV2 {
		t.Fatalf("Detect(protobuf header) = %s, want protobuf-v2", got.Name())
	}
	if got := Detect(ContentTypeProtobufV2+"; charset=binary", nil); got.Name() != CodecProtobufV2 {
		t.Fatalf("Detect(protobuf header with param) = %s, want protobuf-v2", got.Name())
	}
	if got := Detect(ContentTypeJSONV1, legacyJSON); got.Name() != CodecJSONV1 {
		t.Fatalf("Detect(json header + json) = %s, want json-v1", got.Name())
	}
	if got := Detect("", legacyJSON); got.Name() != CodecJSONV1 {
		t.Fatalf("Detect(empty header + json) = %s, want json-v1", got.Name())
	}

	// Negotiate
	negCases := []struct {
		accept string
		pref   string
		want   string
	}{
		{ContentTypeProtobufV2, "", CodecProtobufV2},
		{ContentTypeProtobufV2, CodecAuto, CodecProtobufV2},
		{ContentTypeProtobufV2, CodecJSONV1, CodecProtobufV2},
		{ContentTypeJSONV1, CodecProtobufV2, CodecJSONV1},
		{ContentTypeJSONV1, CodecAuto, CodecJSONV1},
		{ContentTypeProtobufV2 + ", " + ContentTypeJSONV1, CodecAuto, CodecProtobufV2},
		{ContentTypeProtobufV2 + ", " + ContentTypeJSONV1, CodecJSONV1, CodecJSONV1},
		{ContentTypeJSONV1 + ";q=1.0, " + ContentTypeProtobufV2 + ";q=0.5", CodecAuto, CodecJSONV1},
		{ContentTypeJSONV1 + ";q=0.5, " + ContentTypeProtobufV2 + ";q=0.9", CodecJSONV1, CodecProtobufV2},
		{"*/*", CodecAuto, CodecProtobufV2},
		{"*/*", CodecJSONV1, CodecJSONV1},
		{"", CodecProtobufV2, CodecProtobufV2},
		{"", CodecJSONV1, CodecJSONV1},
		{"", CodecAuto, CodecJSONV1},
		{"", "", CodecJSONV1},
	}
	for _, tc := range negCases {
		if got := Negotiate(tc.accept, tc.pref).Name(); got != tc.want {
			t.Errorf("Negotiate(%q, %q) = %q, want %q", tc.accept, tc.pref, got, tc.want)
		}
	}

	// MarshalProtoJSON uses snake_case proto names.
	pj, err := MarshalProtoJSON(&agentbusv2.HealthResponse{
		Ok:              true,
		Namespace:       "bus",
		WireCodecs:      []string{CodecJSONV1, CodecProtobufV2},
		ActiveWireCodec: CodecProtobufV2,
	})
	if err != nil {
		t.Fatalf("MarshalProtoJSON failed: %v", err)
	}
	if !strings.Contains(string(pj), `"active_wire_codec"`) || !strings.Contains(string(pj), `"wire_codecs"`) {
		t.Fatalf("expected snake_case proto names in MarshalProtoJSON output, got %s", pj)
	}
	if _, err := MarshalProtoJSON(nil); err == nil {
		t.Fatal("expected error for MarshalProtoJSON(nil)")
	}
}

func TestCodecErrorPaths(t *testing.T) {
	j := NewJSONv1Codec()
	p := NewProtobufV2Codec()

	if _, err := j.MarshalEnvelope(nil); err == nil {
		t.Fatal("expected json-v1 MarshalEnvelope(nil) error")
	}
	if _, err := p.MarshalEnvelope(nil); err == nil {
		t.Fatal("expected protobuf-v2 MarshalEnvelope(nil) error")
	}
	badEnv := &envelope.Envelope{
		ID:             "env-bad-pf",
		ProtocolFields: map[string]any{"bad": []string{"unsupported"}},
	}
	if _, err := p.MarshalEnvelope(badEnv); err == nil {
		t.Fatal("expected protobuf-v2 MarshalEnvelope to reject unsupported protocol_fields value")
	}

	if _, err := j.UnmarshalEnvelope([]byte("null")); err == nil {
		t.Fatal("expected json-v1 UnmarshalEnvelope(null) error")
	}
	if _, err := p.UnmarshalEnvelope([]byte(`{"id":"1"}`)); err == nil {
		t.Fatal("expected protobuf-v2 UnmarshalEnvelope without MagicV2 error")
	}
	if _, err := p.UnmarshalBackboneEvent([]byte(`{"kind":"post"}`)); err == nil {
		t.Fatal("expected protobuf-v2 UnmarshalBackboneEvent without MagicV2 error")
	}
	if _, err := p.UnmarshalRPCRequest([]byte(`{"v":1,"op":"health"}`)); err == nil {
		t.Fatal("expected protobuf-v2 UnmarshalRPCRequest without MagicV2 error")
	}
	if _, err := p.UnmarshalRPCResponse([]byte(`{"v":1,"result":{"ok":true}}`)); err == nil {
		t.Fatal("expected protobuf-v2 UnmarshalRPCResponse without MagicV2 error")
	}
	if _, err := BackboneEventFromJSON(0, []byte(`{"v":1,"kind":"unknown"}`)); err == nil {
		t.Fatal("expected BackboneEventFromJSON to reject unknown kind")
	}
	if _, err := BackboneEventToJSON(&agentbusv2.BackboneEvent{V: 1}); err == nil {
		t.Fatal("expected BackboneEventToJSON to reject empty body")
	}
}

func TestWireSizeSavingsProtobufV2VsJSONv1(t *testing.T) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair failed: %v", err)
	}
	env := makeRealisticEnvelope(t, kp)

	jsonCodec := NewJSONv1Codec()
	protoCodec := NewProtobufV2Codec()

	// 1. Realistic Envelope (without duplicating raw+b64 overhead vs JSON keys).
	envNoAuth := env.Clone()
	envNoAuth.SessionAuth = nil
	jsonEnv, err := jsonCodec.MarshalEnvelope(envNoAuth)
	if err != nil {
		t.Fatalf("json MarshalEnvelope failed: %v", err)
	}
	protoEnv, err := protoCodec.MarshalEnvelope(envNoAuth)
	if err != nil {
		t.Fatalf("proto MarshalEnvelope failed: %v", err)
	}
	if len(protoEnv) >= len(jsonEnv) {
		t.Fatalf("expected protobuf-v2 envelope (%dB) smaller than json-v1 (%dB)", len(protoEnv), len(jsonEnv))
	}

	// 2. Signed Envelope (JSON v1 envelope with SessionAuth vs Protobuf v2 SignedFrame over proto envelope).
	jsonSignedEnv, err := jsonCodec.MarshalEnvelope(env)
	if err != nil {
		t.Fatalf("json MarshalEnvelope(signed) failed: %v", err)
	}
	sf, err := SignFrame(DomainEnvelopeV2, env.SessionAuth.ID, protoEnv, kp.PrivateKey)
	if err != nil {
		t.Fatalf("SignFrame failed: %v", err)
	}
	protoSignedWire, err := MarshalSignedFrame(sf)
	if err != nil {
		t.Fatalf("MarshalSignedFrame failed: %v", err)
	}
	if len(protoSignedWire) >= len(jsonSignedEnv) {
		t.Fatalf("expected protobuf-v2 SignedFrame (%dB) smaller than json-v1 signed envelope (%dB)", len(protoSignedWire), len(jsonSignedEnv))
	}

	// 3. Sealed RPC response (JSON v1 base64 sealed JSON vs Protobuf v2 binary SealedFrame over proto response).
	senderKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair failed: %v", err)
	}
	defer senderKP.Wipe()
	recipKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		t.Fatalf("NewCurveKeyPair failed: %v", err)
	}
	defer recipKP.Wipe()
	recipPub, _ := recipKP.PublicKey()

	histResp := &agentbusv2.AuthorityRPCResponse{
		WireVersion: 2,
		Result: &agentbusv2.AuthorityRPCResponse_History{
			History: &agentbusv2.HistoryResponse{
				Rows: []*agentbusv2.HistoryRow{
					{Seq: 1, Cursor: natsutil.CursorFor(1), Envelope: EnvelopeToProto(envNoAuth)},
					{Seq: 2, Cursor: natsutil.CursorFor(2), Envelope: EnvelopeToProto(envNoAuth)},
					{Seq: 3, Cursor: natsutil.CursorFor(3), Envelope: EnvelopeToProto(envNoAuth)},
				},
				NextCursor: natsutil.CursorFor(3),
				HasMore:    false,
			},
		},
	}
	jsonPlain, err := jsonCodec.MarshalRPCResponse(histResp)
	if err != nil {
		t.Fatalf("json MarshalRPCResponse failed: %v", err)
	}
	protoPlain, err := protoCodec.MarshalRPCResponse(histResp)
	if err != nil {
		t.Fatalf("proto MarshalRPCResponse failed: %v", err)
	}
	sfJSON, err := SealFrame(senderKP, recipPub, jsonPlain)
	if err != nil {
		t.Fatalf("SealFrame(json) failed: %v", err)
	}
	sfProto, err := SealFrame(senderKP, recipPub, protoPlain)
	if err != nil {
		t.Fatalf("SealFrame(proto) failed: %v", err)
	}
	jsonSealedResp, err := jsonCodec.MarshalRPCResponse(&agentbusv2.AuthorityRPCResponse{WireVersion: 1, Sealed: sfJSON})
	if err != nil {
		t.Fatalf("json MarshalRPCResponse(sealed) failed: %v", err)
	}
	protoSealedResp, err := protoCodec.MarshalRPCResponse(&agentbusv2.AuthorityRPCResponse{WireVersion: 2, Sealed: sfProto})
	if err != nil {
		t.Fatalf("proto MarshalRPCResponse(sealed) failed: %v", err)
	}
	if len(protoSealedResp)*100 >= len(jsonSealedResp)*75 {
		t.Fatalf("expected protobuf-v2 sealed RPC response (%dB) to be at least 25%% smaller than json-v1 (%dB)", len(protoSealedResp), len(jsonSealedResp))
	}
	t.Logf("wire sizes: envelope json=%dB proto=%dB (%.1f%% smaller); signed json=%dB proto=%dB (%.1f%% smaller); sealed-history json=%dB proto=%dB (%.1f%% smaller)",
		len(jsonEnv), len(protoEnv), 100*float64(len(jsonEnv)-len(protoEnv))/float64(len(jsonEnv)),
		len(jsonSignedEnv), len(protoSignedWire), 100*float64(len(jsonSignedEnv)-len(protoSignedWire))/float64(len(jsonSignedEnv)),
		len(jsonSealedResp), len(protoSealedResp), 100*float64(len(jsonSealedResp)-len(protoSealedResp))/float64(len(jsonSealedResp)),
	)
}

// --- Benchmarks ---

func BenchmarkEnvelopeJSONv1(b *testing.B) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		b.Fatal(err)
	}
	env := makeRealisticEnvelope(b, kp)
	codec := NewJSONv1Codec()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := codec.MarshalEnvelope(env)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := codec.UnmarshalEnvelope(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnvelopeProtobufV2(b *testing.B) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		b.Fatal(err)
	}
	env := makeRealisticEnvelope(b, kp)
	codec := NewProtobufV2Codec()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := codec.MarshalEnvelope(env)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := codec.UnmarshalEnvelope(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBackboneReplayJSONv1(b *testing.B) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		b.Fatal(err)
	}
	env := makeRealisticEnvelope(b, kp)
	ev := &agentbusv2.BackboneEvent{
		V:        1,
		Seq:      100,
		Cursor:   natsutil.CursorFor(100),
		Ts:       env.TS,
		TsUnixNs: parseTimestampUnixNs(env.TS),
		Source:   "nats",
		Body: &agentbusv2.BackboneEvent_Post{
			Post: &agentbusv2.PostEvent{
				Envelope: EnvelopeToProto(env),
				Targets:  []string{"coordinator", "worker-beta"},
			},
		},
	}
	codec := NewJSONv1Codec()
	raw, err := codec.MarshalBackboneEvent(ev)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := codec.UnmarshalBackboneEvent(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBackboneReplayProtobufV2(b *testing.B) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		b.Fatal(err)
	}
	env := makeRealisticEnvelope(b, kp)
	ev := &agentbusv2.BackboneEvent{
		V:        2,
		Seq:      100,
		Cursor:   natsutil.CursorFor(100),
		Ts:       env.TS,
		TsUnixNs: parseTimestampUnixNs(env.TS),
		Source:   "nats",
		Body: &agentbusv2.BackboneEvent_Post{
			Post: &agentbusv2.PostEvent{
				Envelope: EnvelopeToProto(env),
				Targets:  []string{"coordinator", "worker-beta"},
			},
		},
	}
	codec := NewProtobufV2Codec()
	raw, err := codec.MarshalBackboneEvent(ev)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := codec.UnmarshalBackboneEvent(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSignCanonicalJSONv1(b *testing.B) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		b.Fatal(err)
	}
	env := makeRealisticEnvelope(b, nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sig, err := crypto.SignTuple(env.SigningTuple(), kp.PrivateKey)
		if err != nil {
			b.Fatal(err)
		}
		if !crypto.VerifyTuple(env.SigningTuple(), sig, kp.PublicKey) {
			b.Fatal("VerifyTuple failed")
		}
	}
}

func BenchmarkSignSignedFrameV2(b *testing.B) {
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		b.Fatal(err)
	}
	env := makeRealisticEnvelope(b, nil)
	protoCodec := NewProtobufV2Codec()
	payload, err := protoCodec.MarshalEnvelope(env)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame, err := SignFrame(DomainEnvelopeV2, "key-alpha", payload, kp.PrivateKey)
		if err != nil {
			b.Fatal(err)
		}
		wireBytes, err := MarshalSignedFrame(frame)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := UnmarshalAndVerifyFrame(wireBytes, DomainEnvelopeV2, kp.PublicKey); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBackboneRoomUpdatePreservesOmittedAndClearedFields(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes string
	}{
		{name: "leave previous metadata intact", changes: `{}`},
		{name: "clear optional metadata", changes: `{"subject":null,"refs":[]}`},
		{name: "replace metadata", changes: `{"purpose":"Review changes","subject":"Review","refs":["urn:example:review"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"kind":"update","name":"review","seq":4,"v":2,"changes":` + tc.changes + `}`)
			decoded, err := BackboneEventFromJSON(19, raw)
			if err != nil {
				t.Fatal(err)
			}
			if decoded.GetSeq() != 19 || decoded.GetV() != 2 || decoded.GetCursor() != natsutil.CursorFor(19) {
				t.Fatalf("metadata did not use the broker sequence: %v", decoded)
			}
			binary, err := decoded.MarshalVT()
			if err != nil {
				t.Fatal(err)
			}
			restored := new(agentbusv2.BackboneEvent)
			if err := restored.UnmarshalVT(binary); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(BackboneEventToMap(restored)["changes"])
			if err != nil {
				t.Fatal(err)
			}
			var wantMap, gotMap map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.changes), &wantMap); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(got, &gotMap); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotMap, wantMap) {
				t.Fatalf("projected changes = %s; want %s", got, tc.changes)
			}
		})
	}
}

func TestProtocolFieldIntegersKeepTheirValueAcrossGoAndJSON(t *testing.T) {
	for _, number := range []struct {
		value any
		want  int64
	}{
		{int(-42), -42}, {int8(-128), -128}, {int16(-32768), -32768},
		{int32(math.MinInt32), math.MinInt32}, {int64(math.MinInt64), math.MinInt64},
		{uint(42), 42}, {uint8(math.MaxUint8), math.MaxUint8}, {uint16(math.MaxUint16), math.MaxUint16},
		{uint32(math.MaxUint32), math.MaxUint32}, {uint64(math.MaxInt64), math.MaxInt64},
		{json.Number("9e2"), 900}, {json.Number("-9007199254740991"), -9007199254740991},
	} {
		encoded, err := FieldValueToProto(number.value)
		if err != nil || FieldValueFromProto(encoded) != number.want {
			t.Errorf("encode %T(%v) = %v, %v; want %d", number.value, number.value, encoded, err, number.want)
		}
	}
	for _, value := range []any{
		uint64(math.MaxInt64) + 1, math.NaN(), math.Inf(1), math.Inf(-1), float64(9007199254740992),
		json.Number("-9007199254740992"), json.Number("1e400"), json.Number("2e-1"), json.Number("invalid"),
	} {
		if encoded, err := FieldValueToProto(value); err == nil || encoded != nil {
			t.Errorf("unsafe numeric field %T(%v) = %v, %v; want rejection", value, value, encoded, err)
		}
	}
}

func TestRuntimeEventProjectionAcceptsLegacyDataAndPreservesTypes(t *testing.T) {
	for _, tc := range []struct {
		name, payload, want string
	}{
		{"structured data wins", `,"data":{"count":7,"healthy":false},"data_json":"{}"`, `{"count":7,"healthy":false}`},
		{"legacy data", `,"data_json":"{\"count\":7,\"check\":[true,null]}"`, `{"check":[true,null],"count":7}`},
		{"legacy invalid data", `,"data_json":"broken"`, `{}`},
		{"legacy null data", `,"data_json":"null"`, `{}`},
		{"no data", "", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const header = `{"kind":"runtime","id":"review","event_type":"worker.status","tier":"runtime"`
			decoded, err := BackboneEventFromJSON(1, []byte(header+tc.payload+"}"))
			if err != nil {
				t.Fatal(err)
			}
			projected := BackboneEventToMap(decoded)
			if projected["id"] != "review" || projected["event_type"] != "worker.status" || projected["tier"] != "runtime" {
				t.Fatalf("runtime event identity was lost: %v", projected)
			}
			if _, hasActor := projected["actor"]; hasActor {
				t.Fatal("an omitted actor should remain absent")
			}
			if got, err := json.Marshal(projected["data"]); err != nil || string(got) != tc.want {
				t.Fatalf("projected data = %s, %v; want %s", got, err, tc.want)
			}
		})
	}
}
