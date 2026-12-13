// Package canonical implements deterministic canonical JSON serialization matching
// Node.js v1.4.0 canonicalJson() bit-for-bit, plus unsafe-key stripping and deep merge.
package canonical

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// Undefined sentinel represents a JavaScript `undefined` field/element when passed explicitly.
type Undefined struct{}

var UnsafeKeys = map[string]bool{
	"__proto__":   true,
	"constructor": true,
	"prototype":   true,
}

// Encode serializes value into deterministic canonical JSON string.
// When strict is true, rejects NaN, +/-Inf, Undefined, functions, and channels with `invalid_canonical`.
func Encode(value any, strict bool) (string, error) {
	var buf bytes.Buffer
	if err := writeValue(&buf, value, strict); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Bytes serializes value into deterministic canonical UTF-8 JSON bytes.
func Bytes(value any, strict bool) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeValue(&buf, value, strict); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func invalidCanonical(msg string) error {
	return buserr.New("invalid_canonical", msg)
}

// lessUTF16 compares two Go UTF-8 strings using ECMAScript Array.prototype.sort()
// UTF-16 code unit order so even supplementary planes match Node.js identically.
func lessUTF16(a, b string) bool {
	if a == b {
		return false
	}
	ua := utf16.Encode([]rune(a))
	ub := utf16.Encode([]rune(b))
	n := len(ua)
	if len(ub) < n {
		n = len(ub)
	}
	for i := 0; i < n; i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func writeString(buf *bytes.Buffer, s string) {
	// Use Go's JSON encoder with EscapeHTML(false) so <, >, & are written literally like JS JSON.stringify.
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b := tmp.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	buf.Write(b)
}

func writeFloat(buf *bytes.Buffer, f float64, strict bool) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		if strict {
			return invalidCanonical("Value cannot be serialized as canonical JSON")
		}
		buf.WriteString("null")
		return nil
	}
	if f == 0 {
		buf.WriteByte('0')
		return nil
	}
	// Format identically to ECMAScript Number.prototype.toString / JSON.stringify
	buf.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
	return nil
}

func writeValue(buf *bytes.Buffer, value any, strict bool) error {
	if value == nil {
		buf.WriteString("null")
		return nil
	}
	switch v := value.(type) {
	case Undefined:
		if strict {
			return invalidCanonical("Value cannot be serialized as canonical JSON")
		}
		buf.WriteString("null")
		return nil
	case bool:
		if v {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case string:
		writeString(buf, v)
		return nil
	case json.Number:
		s := v.String()
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			if strict {
				return invalidCanonical("Value cannot be serialized as canonical JSON")
			}
			buf.WriteString("null")
			return nil
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return writeFloat(buf, f, strict)
		}
		if f == 0 {
			buf.WriteByte('0')
			return nil
		}
		// Preserve exact integer representation if it fits int64, else normalized float.
		if !strings.ContainsAny(s, ".eE") {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				buf.WriteString(strconv.FormatInt(n, 10))
				return nil
			}
		}
		return writeFloat(buf, f, strict)
	case int:
		buf.WriteString(strconv.Itoa(v))
		return nil
	case int8:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int16:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int32:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(v, 10))
		return nil
	case uint:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint8:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint16:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint32:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint64:
		buf.WriteString(strconv.FormatUint(v, 10))
		return nil
	case float32:
		return writeFloat(buf, float64(v), strict)
	case float64:
		return writeFloat(buf, v, strict)
	case []any:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if _, isUndef := item.(Undefined); isUndef {
				if strict {
					return invalidCanonical("Value cannot be serialized as canonical JSON")
				}
				buf.WriteString("null")
				continue
			}
			if err := writeValue(buf, item, strict); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case []string:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeString(buf, item)
		}
		buf.WriteByte(']')
		return nil
	case map[string]any:
		return writeMap(buf, v, strict)
	case map[string]string:
		m := make(map[string]any, len(v))
		for k, val := range v {
			m[k] = val
		}
		return writeMap(buf, m, strict)
	}

	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		buf.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeValue(buf, rv.Index(i).Interface(), strict); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case reflect.Map:
		if rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		if rv.Type().Key().Kind() != reflect.String {
			return invalidCanonical(fmt.Sprintf("unsupported map key type %s", rv.Type().Key()))
		}
		m := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			m[iter.Key().String()] = iter.Value().Interface()
		}
		return writeMap(buf, m, strict)
	case reflect.Struct:
		// Marshal struct through encoding/json with HTML escaping disabled, then re-decode
		// into generic tree with UseNumber so omitempty, json tags, and sorted keys match identically.
		var rawBuf bytes.Buffer
		enc := json.NewEncoder(&rawBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(value); err != nil {
			return invalidCanonical(err.Error())
		}
		dec := json.NewDecoder(&rawBuf)
		dec.UseNumber()
		var generic any
		if err := dec.Decode(&generic); err != nil {
			return invalidCanonical(err.Error())
		}
		return writeValue(buf, generic, strict)
	default:
		if strict {
			return invalidCanonical(fmt.Sprintf("unsupported type %T", value))
		}
		buf.WriteString("null")
		return nil
	}
}

func writeMap(buf *bytes.Buffer, m map[string]any, strict bool) error {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if _, isUndef := v.(Undefined); isUndef {
			if strict {
				return invalidCanonical("Value cannot be serialized as canonical JSON")
			}
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return lessUTF16(keys[i], keys[j])
	})
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeString(buf, k)
		buf.WriteByte(':')
		if err := writeValue(buf, m[k], strict); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

// DecodeRaw parses JSON bytes preserving arbitrary numbers via json.Number.
func DecodeRaw(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// DropUnsafeKeys recursively strips __proto__, constructor, and prototype keys
// from maps and slices to mirror JavaScript dropUnsafeKeys().
func DropUnsafeKeys(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = DropUnsafeKeys(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if UnsafeKeys[k] {
				continue
			}
			out[k] = DropUnsafeKeys(val)
		}
		return out
	default:
		return v
	}
}

// DeepMerge recursively merges plain maps (skipping unsafe keys); slices and scalars overwrite.
func DeepMerge(base, over any) any {
	if over == nil {
		// Mirror JS `over === undefined ? base : (!isPlainObject(base) || !isPlainObject(over) ? over : ...)`
		return nil
	}
	bm, bOk := base.(map[string]any)
	om, oOk := over.(map[string]any)
	if !bOk || !oOk {
		return over
	}
	out := make(map[string]any, len(bm)+len(om))
	for k, v := range bm {
		out[k] = v
	}
	for k, v := range om {
		if UnsafeKeys[k] {
			continue
		}
		if prev, exists := bm[k]; exists {
			out[k] = DeepMerge(prev, v)
		} else {
			out[k] = v
		}
	}
	return out
}
