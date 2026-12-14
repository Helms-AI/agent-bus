package adapters

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestNatsProtobufEnvelopePreservesScalarProtocolFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input any
		want  any
	}{
		{name: "string", input: "reviewed", want: "reviewed"},
		{name: "false", input: false, want: false},
		{name: "int", input: int(-7), want: int64(-7)},
		{name: "int8", input: int8(-7), want: int64(-7)},
		{name: "int16", input: int16(-7), want: int64(-7)},
		{name: "int32", input: int32(-7), want: int64(-7)},
		{name: "int64", input: int64(-7), want: int64(-7)},
		{name: "uint", input: uint(8), want: int64(8)},
		{name: "uint8", input: uint8(8), want: int64(8)},
		{name: "uint16", input: uint16(8), want: int64(8)},
		{name: "uint32", input: uint32(8), want: int64(8)},
		{name: "uint64", input: uint64(8), want: int64(8)},
		{name: "integral float", input: float64(0), want: int64(0)},
		{name: "integer JSON value", input: json.Number("9007199254740991"), want: int64(9007199254740991)},
		{name: "exponent JSON value", input: json.Number("1e2"), want: int64(100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &envelope.Envelope{
				ID: "fixture-envelope", Needs: "answer",
				ProtocolFields: map[string]any{"status": tc.input},
			}
			encoded, err := natsEnvelopeToProto(original)
			if err != nil {
				t.Fatal(err)
			}
			decoded := natsEnvelopeFromProto(encoded)
			field, ok := decoded.ProtocolFields["status"]
			if !ok || field != tc.want || decoded.ID != original.ID || decoded.Needs != original.Needs {
				t.Fatalf("round-trip status=%#v (present=%v), id=%s, needs=%s", field, ok, decoded.ID, decoded.Needs)
			}
		})
	}
}

func TestNatsProtobufEnvelopeRejectsNonScalarOrUnsafeProtocolFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input any
	}{
		{name: "out of range unsigned", input: uint64(math.MaxInt64 + 1)},
		{name: "fractional", input: 1.5},
		{name: "above safe float range", input: float64(envelope.MaxSafeInteger) + 1},
		{name: "below safe float range", input: -float64(envelope.MaxSafeInteger) - 1},
		{name: "infinity", input: math.Inf(1)},
		{name: "not a number", input: math.NaN()},
		{name: "out of range JSON integer", input: json.Number("9007199254740992")},
		{name: "out of range JSON exponent", input: json.Number("1e20")},
		{name: "fractional JSON value", input: json.Number("1.5")},
		{name: "malformed JSON number", input: json.Number("invalid")},
		{name: "collection", input: []string{"reviewed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := natsEnvelopeToProto(&envelope.Envelope{ProtocolFields: map[string]any{"status": tc.input}})
			if encoded != nil || !buserr.HasCode(err, "invalid_envelope") {
				t.Fatalf("unexpected encoding outcome for invalid scalar: %v", err)
			}
		})
	}
}
