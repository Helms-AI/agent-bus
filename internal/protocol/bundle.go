package protocol

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/markers"
)

// Wire codec capability and mode constants for fleet wire cutover governance.
const (
	CapWireProtobufV2   = "wire-protobuf-v2"
	WireCodecAuto       = "auto"
	WireCodecJSONV1     = "json-v1"
	WireCodecProtobufV2 = "protobuf-v2"
)

// SupportedCapabilities lists grammar capabilities implemented by this runtime.
var SupportedCapabilities = []string{
	"message-rules-v1",
	"instructions-v1",
	"machine-lines-v1",
	"routes-v1",
	CapWireProtobufV2,
}

// builtinCapabilities preserves the v1.4.0 compatibility baseline capabilities so
// BuiltinGenesis keeps its exact canonical digest and revision across releases.
var builtinCapabilities = []string{
	"message-rules-v1",
	"instructions-v1",
	"machine-lines-v1",
	"routes-v1",
}

var (
	bundleIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
	fieldKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	digitsRe   = regexp.MustCompile(`^[0-9]+$`)
)

// FieldSpec describes an allowed typed protocol_fields attribute.
type FieldSpec struct {
	Type string `json:"type"`
	Enum []any  `json:"enum,omitempty"`
}

// RuleSpec defines message constraints for a given marker under an active protocol.
type RuleSpec struct {
	Required []string `json:"required,omitempty"`
	Needs    string   `json:"needs,omitempty"`
	States   []string `json:"states,omitempty"`
}

// Bundle is a validated protocol definition (schema v1).
type Bundle struct {
	Schema            int                  `json:"schema"`
	ID                string               `json:"id"`
	Title             string               `json:"title"`
	Instructions      string               `json:"instructions"`
	AllowOtherMarkers bool                 `json:"allow_other_markers"`
	Capabilities      []string             `json:"capabilities"`
	Fields            map[string]FieldSpec `json:"fields"`
	Rules             map[string]RuleSpec  `json:"rules"`
	Routes            []string             `json:"routes,omitempty"`
	WireCodec         string               `json:"wire_codec,omitempty"`
	Source            map[string]any       `json:"source,omitempty"`
}

// BuiltinProtocol returns the default v1 compatibility protocol bundle.
func BuiltinProtocol() *Bundle {
	return &Bundle{
		Schema:            1,
		ID:                "agent-bus",
		Title:             "Agent Bus compatibility baseline",
		Instructions:      "",
		AllowOtherMarkers: true,
		Capabilities:      slices.Clone(builtinCapabilities),
		Fields:            map[string]FieldSpec{},
		Rules:             map[string]RuleSpec{},
	}
}

// Clone returns a deep copy of Bundle.
func (b *Bundle) Clone() *Bundle {
	if b == nil {
		return nil
	}
	cp := *b
	cp.Capabilities = slices.Clone(b.Capabilities)
	cp.Fields = make(map[string]FieldSpec, len(b.Fields))
	for k, f := range b.Fields {
		fCopy := FieldSpec{Type: f.Type}
		if f.Enum != nil {
			fCopy.Enum = slices.Clone(f.Enum)
		}
		cp.Fields[k] = fCopy
	}
	cp.Rules = make(map[string]RuleSpec, len(b.Rules))
	for k, r := range b.Rules {
		rCopy := RuleSpec{Needs: r.Needs}
		if r.Required != nil {
			rCopy.Required = slices.Clone(r.Required)
		}
		if r.States != nil {
			rCopy.States = slices.Clone(r.States)
		}
		cp.Rules[k] = rCopy
	}
	if b.Routes != nil {
		cp.Routes = slices.Clone(b.Routes)
	}
	if b.Source != nil {
		cp.Source = make(map[string]any, len(b.Source))
		for k, v := range b.Source {
			cp.Source[k] = v
		}
	}
	return &cp
}

// CanonicalMap converts Bundle into a deterministic map matching Node canonical serialization (omitting absent routes/source).
func (b *Bundle) CanonicalMap() map[string]any {
	fieldsMap := make(map[string]any, len(b.Fields))
	for k, f := range b.Fields {
		fm := map[string]any{"type": f.Type}
		if len(f.Enum) > 0 {
			fm["enum"] = f.Enum
		}
		fieldsMap[k] = fm
	}
	rulesMap := make(map[string]any, len(b.Rules))
	for k, r := range b.Rules {
		rm := map[string]any{}
		if r.Required != nil {
			rm["required"] = r.Required
		}
		if r.Needs != "" {
			rm["needs"] = r.Needs
		}
		if r.States != nil {
			rm["states"] = r.States
		}
		rulesMap[k] = rm
	}
	m := map[string]any{
		"schema":              b.Schema,
		"id":                  b.ID,
		"title":               b.Title,
		"instructions":        b.Instructions,
		"allow_other_markers": b.AllowOtherMarkers,
		"capabilities":        b.Capabilities,
		"fields":              fieldsMap,
		"rules":               rulesMap,
	}
	if len(b.Routes) > 0 {
		m["routes"] = b.Routes
	}
	if b.WireCodec != "" {
		m["wire_codec"] = b.WireCodec
	}
	if b.Source != nil {
		m["source"] = b.Source
	}
	return m
}

// Digest returns the SHA-256 hex digest of the canonical bundle map.
func (b *Bundle) Digest() (string, error) {
	return Hash(b.CanonicalMap())
}

// ValidateBundle validates raw (*Bundle or map[string]any) into a canonical Bundle.
func ValidateBundle(raw any) (*Bundle, error) {
	if b, ok := raw.(*Bundle); ok && b != nil {
		return validateBundleMap(bundleToRawMap(b))
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("invalid_protocol", "Protocol bundle must be a JSON object")
	}
	return validateBundleMap(m)
}

func bundleToRawMap(b *Bundle) map[string]any {
	return b.CanonicalMap()
}

func validateBundleMap(m map[string]any) (*Bundle, error) {
	sch, okSch := asSafeInt(m["schema"])
	if !okSch || sch != 1 {
		return nil, errors.New("invalid_protocol", "Protocol bundle requires schema: 1")
	}

	id, okID := m["id"].(string)
	if !okID || !bundleIDRe.MatchString(id) {
		return nil, errors.New("invalid_protocol", "Invalid protocol id")
	}

	title, okTitle := m["title"].(string)
	if !okTitle || strings.TrimSpace(title) == "" {
		return nil, errors.New("invalid_protocol", "Protocol bundle requires non-empty title")
	}

	instr := ""
	if iv, exists := m["instructions"]; exists && iv != nil {
		s, ok := iv.(string)
		if !ok || len(s) > InstructionLimit {
			return nil, errors.New("invalid_protocol", fmt.Sprintf("Protocol instructions must be <= %d bytes", InstructionLimit))
		}
		instr = s
	}

	allowOther := true
	if av, exists := m["allow_other_markers"]; exists {
		b, ok := av.(bool)
		if !ok {
			return nil, errors.New("invalid_protocol", "allow_other_markers must be boolean")
		}
		allowOther = b
	}

	var caps []string
	if cv, exists := m["capabilities"]; exists && cv != nil {
		arr, ok := coerceAnySlice(cv)
		if !ok {
			return nil, errors.New("invalid_protocol", "capabilities must be a string list")
		}
		seen := make(map[string]struct{}, len(arr))
		for _, item := range arr {
			cs, ok := item.(string)
			if !ok || strings.TrimSpace(cs) == "" {
				return nil, errors.New("invalid_protocol", "Invalid capability entry")
			}
			if _, dup := seen[cs]; dup {
				return nil, errors.New("invalid_protocol", "Duplicate capability "+cs)
			}
			seen[cs] = struct{}{}
			caps = append(caps, cs)
		}
	} else {
		caps = []string{}
	}

	fields := make(map[string]FieldSpec)
	if fv, exists := m["fields"]; exists && fv != nil {
		fm, ok := fv.(map[string]any)
		if !ok {
			return nil, errors.New("invalid_protocol", "fields must be an object")
		}
		for fk, rawSpec := range fm {
			if !fieldKeyRe.MatchString(fk) {
				return nil, errors.New("invalid_protocol", "Invalid field name "+fk)
			}
			sm, ok := rawSpec.(map[string]any)
			if !ok {
				return nil, errors.New("invalid_protocol", "Invalid field spec for "+fk)
			}
			ft, _ := sm["type"].(string)
			if ft != "string" && ft != "integer" && ft != "boolean" {
				return nil, errors.New("invalid_protocol", "Unsupported field type")
			}
			spec := FieldSpec{Type: ft}
			if ev, hasEnum := sm["enum"]; hasEnum && ev != nil {
				earr, ok := coerceAnySlice(ev)
				if !ok || len(earr) == 0 {
					return nil, errors.New("invalid_protocol", "Invalid enum for "+fk)
				}
				seenEnum := make(map[string]struct{}, len(earr))
				for _, item := range earr {
					if !matchesFieldType(ft, item) {
						return nil, errors.New("invalid_protocol", "Invalid enum for "+fk)
					}
					norm := fmt.Sprintf("%T:%v", item, item)
					if _, dup := seenEnum[norm]; dup {
						return nil, errors.New("invalid_protocol", "Invalid enum for "+fk)
					}
					seenEnum[norm] = struct{}{}
					spec.Enum = append(spec.Enum, normalizeFieldVal(ft, item))
				}
			}
			fields[fk] = spec
		}
	}

	rules := make(map[string]RuleSpec)
	if rv, exists := m["rules"]; exists && rv != nil {
		rm, ok := rv.(map[string]any)
		if !ok {
			return nil, errors.New("invalid_protocol", "rules must be an object")
		}
		for mk, rawRule := range rm {
			if mk == "" || len(mk) > 64 || !envelope.MarkerBodyRe.MatchString(mk) || markers.IsControl(mk) || markers.IsEnroll(mk) {
				return nil, errors.New("invalid_protocol", "Invalid or reserved marker "+mk)
			}
			rMap, ok := rawRule.(map[string]any)
			if !ok {
				return nil, errors.New("invalid_protocol", "Invalid rule for "+mk)
			}
			rs := RuleSpec{}
			if reqV, hasReq := rMap["required"]; hasReq && reqV != nil {
				rarr, ok := coerceAnySlice(reqV)
				if !ok {
					return nil, errors.New("invalid_protocol", "Invalid required fields")
				}
				rs.Required = make([]string, 0, len(rarr))
				for _, item := range rarr {
					tok, ok := item.(string)
					if !ok || !validRequiredToken(tok, fields) {
						return nil, errors.New("invalid_protocol", "Invalid required fields")
					}
					rs.Required = append(rs.Required, tok)
				}
			}
			if nv, hasNeeds := rMap["needs"]; hasNeeds && nv != nil {
				ns, ok := nv.(string)
				if !ok || (ns != "ack" && ns != "answer" && ns != "none") {
					return nil, errors.New("invalid_protocol", "Invalid needs requirement")
				}
				rs.Needs = ns
			}
			if sv, hasStates := rMap["states"]; hasStates && sv != nil {
				sarr, ok := coerceAnySlice(sv)
				if !ok || len(sarr) == 0 {
					return nil, errors.New("invalid_protocol", "Invalid states requirement")
				}
				for _, item := range sarr {
					st, ok := item.(string)
					if !ok || !slices.Contains(envelope.MachineStates, st) {
						return nil, errors.New("invalid_protocol", "Invalid state "+fmt.Sprint(item))
					}
					rs.States = append(rs.States, st)
				}
			}
			rules[mk] = rs
		}
	}

	var routes []string
	if rtv, exists := m["routes"]; exists && rtv != nil {
		rarr, ok := coerceAnySlice(rtv)
		if !ok || len(rarr) == 0 {
			return nil, errors.New("invalid_protocol", "routes must be a non-empty list")
		}
		for _, item := range rarr {
			rs, ok := item.(string)
			if !ok || !envelope.AdapterNameRe.MatchString(rs) {
				return nil, errors.New("invalid_protocol", "Invalid route "+fmt.Sprint(item))
			}
			routes = append(routes, rs)
		}
	}

	var wireCodec string
	if wcv, exists := m["wire_codec"]; exists && wcv != nil {
		ws, ok := wcv.(string)
		if !ok {
			return nil, errors.New("invalid_protocol", "wire_codec must be a string")
		}
		switch ws {
		case "", WireCodecJSONV1, WireCodecProtobufV2, WireCodecAuto:
			wireCodec = ws
		default:
			return nil, errors.New("invalid_protocol", fmt.Sprintf("Invalid wire_codec %q (expected json-v1, protobuf-v2, or auto)", ws))
		}
		if wireCodec == WireCodecProtobufV2 && !slices.Contains(caps, CapWireProtobufV2) {
			return nil, errors.New("invalid_protocol", `wire_codec "protobuf-v2" requires capability "wire-protobuf-v2"`)
		}
	}

	var source map[string]any
	if srcv, exists := m["source"]; exists && srcv != nil {
		sm, ok := srcv.(map[string]any)
		if !ok {
			return nil, errors.New("invalid_protocol", "Invalid protocol source")
		}
		if pid, hasPID := sm["page_id"]; hasPID {
			ps, ok := pid.(string)
			if !ok || !digitsRe.MatchString(ps) {
				return nil, errors.New("invalid_protocol", "Invalid source page_id")
			}
		}
		if pv, hasPV := sm["page_version"]; hasPV {
			n, ok := asSafeInt(pv)
			if !ok || n < 1 {
				return nil, errors.New("invalid_protocol", "Invalid source page_version")
			}
		}
		if t, hasT := sm["title"]; hasT {
			ts, ok := t.(string)
			if !ok || strings.TrimSpace(ts) == "" {
				return nil, errors.New("invalid_protocol", "Invalid source title")
			}
		}
		source = make(map[string]any, len(sm))
		for k, v := range sm {
			source[k] = v
		}
	}

	return &Bundle{
		Schema:            1,
		ID:                id,
		Title:             title,
		Instructions:      instr,
		AllowOtherMarkers: allowOther,
		Capabilities:      caps,
		Fields:            fields,
		Rules:             rules,
		Routes:            routes,
		WireCodec:         wireCodec,
		Source:            source,
	}, nil
}

func validRequiredToken(tok string, fields map[string]FieldSpec) bool {
	if tok == "body" || tok == "refs" {
		return true
	}
	if strings.HasPrefix(tok, "fields.") {
		fname := strings.TrimPrefix(tok, "fields.")
		_, ok := fields[fname]
		return ok
	}
	if strings.HasPrefix(tok, "machine.") {
		mkey := strings.TrimPrefix(tok, "machine.")
		switch mkey {
		case "key", "pr", "head", "state", "asof", "re", "jira", "turn":
			return true
		}
	}
	return false
}

func matchesFieldType(typ string, val any) bool {
	switch typ {
	case "string":
		s, ok := val.(string)
		return ok && len(s) <= envelope.MaxProtocolFieldStrLen
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "integer":
		_, ok := asSafeInt(val)
		return ok
	default:
		return false
	}
}

func normalizeFieldVal(typ string, val any) any {
	if typ == "integer" {
		n, _ := asSafeInt(val)
		return float64(n)
	}
	return val
}

func coerceAnySlice(v any) ([]any, bool) {
	switch tv := v.(type) {
	case []any:
		return tv, true
	case []string:
		out := make([]any, len(tv))
		for i, s := range tv {
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func asSafeInt(v any) (int64, bool) {
	switch tv := v.(type) {
	case int:
		return int64(tv), true
	case int64:
		return tv, tv >= -envelope.MaxSafeInteger && tv <= envelope.MaxSafeInteger
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) || math.Trunc(tv) != tv {
			return 0, false
		}
		if tv < -envelope.MaxSafeInteger || tv > envelope.MaxSafeInteger {
			return 0, false
		}
		return int64(tv), true
	default:
		if jn, ok := v.(interface{ Float64() (float64, error) }); ok {
			f, err := jn.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
				return 0, false
			}
			return int64(f), f >= -envelope.MaxSafeInteger && f <= envelope.MaxSafeInteger
		}
		return 0, false
	}
}

// CheckCapabilities ensures every declared capability is implemented by this runtime.
func CheckCapabilities(b *Bundle) error {
	if b == nil {
		return errors.New("invalid_protocol", "missing protocol bundle")
	}
	for _, capName := range b.Capabilities {
		if !slices.Contains(SupportedCapabilities, capName) {
			return errors.New("unsupported_protocol", fmt.Sprintf("Runtime lacks %s capability", capName))
		}
	}
	return nil
}

// EnforceBundle checks message compliance against a validated Bundle.
func EnforceBundle(b *Bundle, env *envelope.Envelope) error {
	if err := CheckCapabilities(b); err != nil {
		return err
	}
	if env == nil {
		return errors.New("protocol_rule", "Missing envelope")
	}

	// Validate all present protocol_fields against declared schemas.
	for fk, val := range env.ProtocolFields {
		spec, exists := b.Fields[fk]
		if !exists {
			continue
		}
		if err := validateFieldValue(fk, spec, val); err != nil {
			return err
		}
	}

	rule, hasRule := b.Rules[env.Marker]
	if !hasRule {
		if !b.AllowOtherMarkers && !markers.IsControl(env.Marker) && !markers.IsEnroll(env.Marker) {
			return errors.New("protocol_rule", fmt.Sprintf("%s is absent from the active protocol", env.Marker))
		}
		return nil
	}

	if rule.Needs != "" && env.Needs != rule.Needs {
		return errors.New("protocol_rule", fmt.Sprintf("%s requires needs=%s", env.Marker, rule.Needs))
	}

	var parsedML *envelope.ParsedMachineLine
	needML := len(rule.States) > 0
	if !needML {
		for _, req := range rule.Required {
			if strings.HasPrefix(req, "machine.") {
				needML = true
				break
			}
		}
	}
	if needML {
		parsedML = envelope.ParseLine(env.Body)
		if parsedML == nil || parsedML.Sender != env.From || parsedML.Marker != env.Marker {
			return errors.New("protocol_rule", fmt.Sprintf("%s requires machine line matching %s: %s", env.Marker, env.From, env.Marker))
		}
	}

	if len(rule.States) > 0 {
		if !slices.Contains(rule.States, parsedML.State) {
			return errors.New("protocol_rule", fmt.Sprintf("%s machine state %q not in allowed states [%s]", env.Marker, parsedML.State, strings.Join(rule.States, ", ")))
		}
	}

	for _, req := range rule.Required {
		switch {
		case req == "body":
			if strings.TrimSpace(env.Body) == "" {
				return errors.New("protocol_rule", fmt.Sprintf("%s requires body", env.Marker))
			}
		case req == "refs":
			if len(env.Refs) == 0 {
				return errors.New("protocol_rule", fmt.Sprintf("%s requires refs", env.Marker))
			}
		case strings.HasPrefix(req, "fields."):
			fname := strings.TrimPrefix(req, "fields.")
			val, exists := env.ProtocolFields[fname]
			if !exists || val == nil {
				return errors.New("protocol_rule", fmt.Sprintf("%s requires fields.%s", env.Marker, fname))
			}
			if spec, ok := b.Fields[fname]; ok {
				if err := validateFieldValue(fname, spec, val); err != nil {
					return err
				}
			}
		case strings.HasPrefix(req, "machine."):
			mkey := strings.TrimPrefix(req, "machine.")
			if !machineFieldPresent(parsedML, mkey) {
				return errors.New("protocol_rule", fmt.Sprintf("%s requires machine.%s", env.Marker, mkey))
			}
		}
	}

	return nil
}

func validateFieldValue(name string, spec FieldSpec, val any) error {
	if !matchesFieldType(spec.Type, val) {
		return errors.New("protocol_rule", fmt.Sprintf("Field %s must match type %s", name, spec.Type))
	}
	if len(spec.Enum) > 0 {
		norm := normalizeFieldVal(spec.Type, val)
		ok := false
		for _, allowed := range spec.Enum {
			if fmt.Sprintf("%v", allowed) == fmt.Sprintf("%v", norm) {
				ok = true
				break
			}
		}
		if !ok {
			return errors.New("protocol_rule", fmt.Sprintf("Field %s value not in allowed enum", name))
		}
	}
	return nil
}

func machineFieldPresent(ml *envelope.ParsedMachineLine, key string) bool {
	if ml == nil {
		return false
	}
	switch key {
	case "key":
		return ml.Key != ""
	case "pr":
		return ml.PR != nil
	case "head":
		return ml.Head != nil
	case "state":
		return ml.State != ""
	default:
		return ml.Extra[key] != ""
	}
}
