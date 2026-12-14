package adapters

import (
	"encoding/json"
	"math"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

type natsNumericFixture interface {
	int | int32 | int64 | uint32 | uint64 | float64 | json.Number
}

func checkNatsInt[T natsNumericFixture](t *testing.T, input T, want int64, valid bool) {
	t.Helper()
	if got, ok := natsToInt64(input); got != want || ok != valid {
		t.Errorf("numeric decoding %v (%T) = %d, %v; want %d, %v", input, input, got, ok, want, valid)
	}
}

func TestNatsWireTranslationAcrossJSONClientEncodings(t *testing.T) {
	checkNatsInt(t, 17, 17, true)
	checkNatsInt(t, int32(-7), -7, true)
	checkNatsInt(t, int64(math.MinInt64), math.MinInt64, true)
	checkNatsInt(t, uint32(21), 21, true)
	checkNatsInt(t, uint64(math.MaxInt64), math.MaxInt64, true)
	checkNatsInt(t, uint64(math.MaxInt64)+1, 0, false)
	checkNatsInt(t, 4.0, 4, true)
	checkNatsInt(t, 4.25, 0, false)
	checkNatsInt(t, math.NaN(), 0, false)
	checkNatsInt(t, math.Inf(1), 0, false)
	checkNatsInt(t, json.Number("7"), 7, true)
	checkNatsInt(t, json.Number("7e1"), 70, true)
	checkNatsInt(t, json.Number("7.5"), 0, false)
	checkNatsInt(t, json.Number("not-a-number"), 0, false)
	if _, ok := natsToInt64("7"); ok {
		t.Fatal("literal strings were coerced to wire numbers")
	}
	if _, ok := natsToUint64(-1); ok {
		t.Fatal("negative sequence was coerced to unsigned")
	}
	ref := envelope.ProtocolRef{ID: "fixture", Sequence: 21, Revision: "revision", Digest: "digest"}
	for _, got := range []*agentbusv2.ProtocolRef{natsProtoRefFromAny(ref), natsProtoRefFromAny(&ref)} {
		if got == nil || *natsProtocolRefFromProto(got) != ref {
			t.Fatalf("typed protocol reference did not round-trip: %+v", got)
		}
	}
	if natsProtoRefFromAny("fixture") != nil {
		t.Fatal("malformed reference produced a protocol selection")
	}

	// Legacy JSON crosses the untyped decoder in production. Validate the mapped
	// fields immediately before using the wire translation.
	document := natsInputAsMap(struct {
		Room     string               `json:"room"`
		Protocol envelope.ProtocolRef `json:"protocol"`
	}{Room: "review", Protocol: ref})
	action := natsRoomActionFromInput(document, nil)
	if action.Room != "review" || action.Protocol == nil || *natsProtocolRefFromProto(action.Protocol) != ref {
		t.Fatalf("legacy JSON reference did not round-trip: %+v", action)
	}
	action = natsRoomActionFromInput(struct {
		Name string `json:"name"`
	}{"preferred"}, &agentbusv2.ProtocolRef{Id: "outer"})
	if action.Room != "preferred" || action.Protocol.Id != "outer" {
		t.Fatalf("explicit reference or room name was discarded: %+v", action)
	}
	if natsInputAsMap(nil) == nil || len(natsInputAsMap(make(chan string))) != 0 {
		t.Fatal("missing or unencodable input produced a nonempty document")
	}
}

func TestNatsCollectionAndContentTypeTranslation(t *testing.T) {
	recipients := []string{"reader", "writer"}
	cloned := natsToStringSlice(recipients)
	cloned[0] = "outside"
	if recipients[0] != "reader" {
		t.Fatal("recipient translation retained caller slice alias")
	}
	// This mirrors mixed JSON input at the codec boundary.
	mixed := natsInputAsMap(struct {
		Recipients json.RawMessage `json:"recipients"`
	}{json.RawMessage(`["reader",false,"writer"]`)})
	if got := natsToStringSlice(mixed["recipients"]); !slices.Equal(got, recipients) {
		t.Fatalf("mixed JSON recipients = %v", got)
	}
	if got := natsToStringSlice("reader"); got != nil {
		t.Fatalf("scalar recipient was treated as a list: %v", got)
	}
	const media = "application/protobuf"
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"", false}, {"application/json", false},
		{" Application/Protobuf ; charset=binary", true}, {media, true},
	} {
		if got := wireMediaTypeMatches(tc.header, media); got != tc.want {
			t.Errorf("match for %q = %v, want %v", tc.header, got, tc.want)
		}
	}
}
