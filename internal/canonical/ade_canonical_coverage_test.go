package canonical

import (
	"encoding/json"
	"math"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type adeCanonicalPayload struct {
	Tags  []string `json:"tags"`
	Count uint64   `json:"count"`
	Note  string   `json:"note,omitempty"`
}

func TestADECanonicalTypedContainers(t *testing.T) {
	payload := adeCanonicalPayload{Tags: []string{"<new>", "a&b"}, Count: 9007199254740993}
	encoded, err := Bytes(&payload, true)
	if err != nil || string(encoded) != `{"count":9007199254740993,"tags":["<new>","a&b"]}` {
		t.Fatalf("tagged structure: %s %v", encoded, err)
	}
	var missing *adeCanonicalPayload
	rows := []*adeCanonicalPayload{missing, &payload}
	got, err := Encode(&rows, true)
	if err != nil || got != "[null,"+string(encoded)+"]" {
		t.Fatalf("typed array: %s %v", got, err)
	}
	labels := map[string]string{"key.2": "two", "key": "root", "key.1": "one"}
	if got, err := Encode(labels, true); err != nil || got != `{"key":"root","key.1":"one","key.2":"two"}` {
		t.Fatalf("ordered labels: %s %v", got, err)
	}
	if lessUTF16("key", "key") || lessUTF16("key.1", "key") || !lessUTF16("key", "key.1") {
		t.Fatal("prefix sort does not form a strict order")
	}
	type key string
	counts := map[key][2]int16{"z": {2, 1}, "a": {-3, 0}}
	if got, err := Encode(counts, true); err != nil || got != `{"a":[-3,0],"z":[2,1]}` {
		t.Fatalf("typed map: %s %v", got, err)
	}
	if got, err := Encode([]string{"one", "two"}, true); err != nil || got != `["one","two"]` {
		t.Fatalf("string array: %s %v", got, err)
	}
	var unset []int32
	if got, err := Encode(unset, true); err != nil || got != "null" {
		t.Fatalf("nil slice: %s %v", got, err)
	}
	var absent map[string]int
	if got, err := Encode(absent, true); err != nil || got != "null" {
		t.Fatalf("nil map: %s %v", got, err)
	}
	if got, err := Encode(map[int]string{1: "non-string key"}, false); !buserr.HasCode(err, "invalid_canonical") || got != "" {
		t.Fatalf("map keys must be strings: %s %v", got, err)
	}
	type invalidPayload struct {
		Amount float64 `json:"amount"`
	}
	if got, err := Bytes(invalidPayload{Amount: math.NaN()}, true); !buserr.HasCode(err, "invalid_canonical") || got != nil {
		t.Fatalf("struct error emitted partial bytes: %s %v", got, err)
	}
}

func TestADECanonicalNumbers(t *testing.T) {
	// Decode the heterogeneous wire tuple before substituting Go-native
	// numeric widths, so each must produce the same signed decimal text.
	const wire = `[-8,-16,-32,-64,1,8,16,32,64,1.25,0]`
	raw, err := DecodeRaw([]byte(wire))
	fields, ok := raw.([]any)
	if err != nil || !ok || len(fields) != 11 {
		t.Fatalf("unexpected numeric tuple: %v", err)
	}
	fields[0], fields[1], fields[2], fields[3] = int8(-8), int16(-16), int32(-32), int64(-64)
	fields[4], fields[5], fields[6], fields[7], fields[8] = uint(1), uint8(8), uint16(16), uint32(32), uint64(64)
	fields[9], fields[10] = float32(1.25), math.Copysign(0, -1)
	if got, err := Encode(fields, true); err != nil || got != wire {
		t.Fatalf("numeric tuple: %s %v", got, err)
	}
	large := json.Number("9223372036854775808")
	data, err := Bytes(large, true)
	var value float64
	if err != nil || json.Unmarshal(data, &value) != nil || value != math.Exp2(63) {
		t.Fatalf("out-of-range signed integer: %s %v", data, err)
	}
	for _, bad := range []json.Number{"not-numeric", "NaN", "+Inf", "-Inf"} {
		if got, err := Encode(bad, true); !buserr.HasCode(err, "invalid_canonical") || got != "" {
			t.Fatalf("strict number %q: %s %v", bad, got, err)
		}
		if got, err := Encode(bad, false); err != nil || got != "null" {
			t.Fatalf("permissive number %q: %s %v", bad, got, err)
		}
	}
}

func TestADECanonicalUndefinedAndNestedErrors(t *testing.T) {
	raw, err := DecodeRaw([]byte(`["start",null,"end"]`))
	fields, ok := raw.([]any)
	if err != nil || !ok || len(fields) != 3 || fields[1] != nil {
		t.Fatalf("unexpected nullable tuple: %v", err)
	}
	fields[1] = Undefined{}
	if got, err := Encode(fields, true); !buserr.HasCode(err, "invalid_canonical") || got != "" {
		t.Fatalf("strict undefined slot: %s %v", got, err)
	}
	if got, err := Encode(fields, false); err != nil || got != `["start",null,"end"]` {
		t.Fatalf("slot ordering changed: %s %v", got, err)
	}
	if got, err := Encode(Undefined{}, false); err != nil || got != "null" {
		t.Fatalf("standalone undefined: %s %v", got, err)
	}
	if got, err := Encode(map[string]Undefined{"unset": {}}, true); !buserr.HasCode(err, "invalid_canonical") || got != "" {
		t.Fatalf("strict undefined property: %s %v", got, err)
	}
	fields[1] = map[string][]float64{"samples": {2, math.NaN()}}
	if got, err := Bytes(fields, true); !buserr.HasCode(err, "invalid_canonical") || got != nil {
		t.Fatalf("nested error returned partial bytes: %s %v", got, err)
	}
	fields[1] = func() {}
	if got, err := Encode(fields, true); !buserr.HasCode(err, "invalid_canonical") || got != "" {
		t.Fatalf("strict unsupported value: %s %v", got, err)
	}
	if got, err := Encode(fields, false); err != nil || got != `["start",null,"end"]` {
		t.Fatalf("unsupported value moved surrounding data: %s %v", got, err)
	}
}

func TestADECanonicalMergeWireObjects(t *testing.T) {
	if got, err := DecodeRaw([]byte(`{"tags":[`)); err == nil || got != nil {
		t.Fatal("incomplete wire document returned a value")
	}
	base, err := DecodeRaw([]byte(`{"profile":{"label":"build","optional":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	over, err := DecodeRaw([]byte(`{"profile":{"optional":null,"constructor":2},"__proto__":3,"prototype":4}`))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := Encode(DeepMerge(base, over), true)
	if err != nil || merged != `{"profile":{"label":"build","optional":null}}` {
		t.Fatalf("explicit null or reserved key merge: %s %v", merged, err)
	}
	if got, err := Encode(base, true); err != nil || got != `{"profile":{"label":"build","optional":1}}` {
		t.Fatalf("merge changed base: %s %v", got, err)
	}
}
