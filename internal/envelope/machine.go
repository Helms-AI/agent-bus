package envelope

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/markers"
)

const (
	MachineLineDefaultKeyPattern = `^[A-Z][A-Z0-9]+-[0-9]+$`
	MachineLineHeadLength        = 12
)

// MachineStates lists valid states for the structured machine status line.
var MachineStates = []string{"queued", "running", "pass", "fail", "ready", "merged"}

// MachineExtras defines fixed output ordering for optional extra key=value pairs.
var MachineExtras = []string{"asof", "re", "jira", "turn"}

var (
	reHeadHex      = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
	reDigitsOnly   = regexp.MustCompile(`^[0-9]+$`)
	reTurnValue    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reUUID         = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reTokenKV      = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]*)=([^\s]+)$`)
	reLineHeader   = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]{0,63}):\s+(.+)$`)
)

// MachineFields holds the normalized machine-readable status line fields.
type MachineLineFields struct {
	Key   string            `json:"key"`
	PR    *int              `json:"pr"`
	Head  *string           `json:"head"`
	State string            `json:"state"`
	Extra map[string]string `json:"extra"`
}

// ParsedMachineLine represents a parsed first-line status header in a message body.
type ParsedMachineLine struct {
	Sender string            `json:"sender"`
	Marker string            `json:"marker"`
	Key    string            `json:"key"`
	PR     *int              `json:"pr"`
	Head   *string           `json:"head"`
	State  string            `json:"state"`
	Extra  map[string]string `json:"extra"`
}

func newMachineLineError(msg string) error {
	return errors.New("invalid_machine_line", msg)
}

func isValidMachineState(s string) bool {
	for _, st := range MachineStates {
		if st == s {
			return true
		}
	}
	return false
}

// MachineFields validates and normalizes CLI/input machine-line fields.
// Returns (nil, nil) when no machine-line fields were supplied.
func MachineFields(input map[string]any, keyPattern ...string) (*MachineLineFields, error) {
	if len(input) == 0 {
		return nil, nil
	}
	rawStr := func(k string) string {
		v, exists := input[k]
		if !exists || v == nil {
			return ""
		}
		switch tv := v.(type) {
		case string:
			return strings.TrimSpace(tv)
		case int:
			return strconv.Itoa(tv)
		case int64:
			return strconv.FormatInt(tv, 10)
		case float64:
			if tv == float64(int64(tv)) {
				return strconv.FormatInt(int64(tv), 10)
			}
			return fmt.Sprint(tv)
		default:
			return strings.TrimSpace(fmt.Sprint(tv))
		}
	}

	key := rawStr("key")
	state := rawStr("state")
	prRaw := rawStr("pr")
	headRaw := rawStr("head")
	asof := rawStr("asof")
	re := rawStr("re")
	jira := rawStr("jira")
	if jira == "" {
		jira = rawStr("refId")
	}
	turn := rawStr("turn")

	anyGiven := key != "" || state != "" || prRaw != "" || headRaw != "" ||
		asof != "" || re != "" || jira != "" || turn != ""
	if !anyGiven {
		return nil, nil
	}
	if key == "" || state == "" {
		return nil, newMachineLineError("--key and --state go together (and --pr, --head need both)")
	}

	patStr := MachineLineDefaultKeyPattern
	if len(keyPattern) > 0 && keyPattern[0] != "" {
		patStr = keyPattern[0]
	}
	pat, err := regexp.Compile(patStr)
	if err != nil {
		return nil, newMachineLineError(fmt.Sprintf("invalid key pattern %q: %v", patStr, err))
	}
	if !pat.MatchString(key) {
		return nil, newMachineLineError(fmt.Sprintf("--key %q is not a ticket key (pattern %s)", key, patStr))
	}

	if !isValidMachineState(state) {
		return nil, newMachineLineError(fmt.Sprintf("--state %q: use one of %s", state, strings.Join(MachineStates, ", ")))
	}

	var pr *int
	if prRaw != "" {
		n, ok := parseUintString(prRaw)
		if !ok {
			return nil, newMachineLineError(fmt.Sprintf("--pr %q: a pull request number", prRaw))
		}
		pr = &n
	}

	var head *string
	if headRaw != "" {
		if !reHeadHex.MatchString(headRaw) {
			return nil, newMachineLineError(fmt.Sprintf("--head %q: 7 to 40 hex digits of a commit", headRaw))
		}
		short := strings.ToLower(headRaw)
		if len(short) > MachineLineHeadLength {
			short = short[:MachineLineHeadLength]
		}
		head = &short
	}

	extra := map[string]string{}
	for _, pair := range []struct {
		flag string
		val  string
	}{
		{"asof", asof},
		{"re", re},
		{"jira", jira},
	} {
		if pair.val == "" {
			continue
		}
		if reUUID.MatchString(pair.val) || !reDigitsOnly.MatchString(pair.val) {
			return nil, newMachineLineError(fmt.Sprintf("--%s %q: a Jira comment id (digits), not a message id: a bus message id goes in --reply-to", pair.flag, pair.val))
		}
		extra[pair.flag] = pair.val
	}
	if turn != "" {
		if !reTurnValue.MatchString(turn) {
			return nil, newMachineLineError(fmt.Sprintf("--turn %q: an agent or side name, or none", turn))
		}
		extra["turn"] = turn
	}

	return &MachineLineFields{
		Key:   key,
		PR:    pr,
		Head:  head,
		State: state,
		Extra: extra,
	}, nil
}

// FormatLine serializes the structured first-line machine header.
func FormatLine(sender, marker string, f MachineLineFields) string {
	parts := []string{
		fmt.Sprintf("%s: %s", sender, marker),
		"key=" + f.Key,
	}
	if f.PR != nil {
		parts = append(parts, fmt.Sprintf("pr=%d", *f.PR))
	}
	if f.Head != nil {
		parts = append(parts, "head="+*f.Head)
	}
	parts = append(parts, "state="+f.State)

	if len(f.Extra) > 0 {
		seen := make(map[string]struct{})
		for _, k := range MachineExtras {
			if v, ok := f.Extra[k]; ok && v != "" {
				parts = append(parts, k+"="+v)
				seen[k] = struct{}{}
			}
		}
		var rest []string
		for k := range f.Extra {
			if _, ok := seen[k]; !ok {
				rest = append(rest, k)
			}
		}
		sort.Strings(rest)
		for _, k := range rest {
			if v := f.Extra[k]; v != "" {
				parts = append(parts, k+"="+v)
			}
		}
	}
	return strings.Join(parts, " ")
}

// ParseLine parses the first line of body into a structured ParsedMachineLine or nil.
func ParseLine(body string) *ParsedMachineLine {
	if body == "" {
		return nil
	}
	norm := strings.ReplaceAll(body, "\r\n", "\n")
	firstLine, _, _ := strings.Cut(norm, "\n")
	m := reLineHeader.FindStringSubmatch(firstLine)
	if len(m) != 3 {
		return nil
	}
	sender := m[1]
	rest := m[2]

	// Determine marker token(s). Known multi-word markers (like PROTOCOL CHANGE) take precedence.
	marker, tail := splitMachineMarker(rest)
	if marker == "" || tail == "" {
		return nil
	}

	tokens := strings.Fields(tail)
	kv := make(map[string]string)
	var unknownOrder []string
	for _, tok := range tokens {
		// Allow trailing sentence punctuation right after the last valid KV (e.g. `state=ready.`).
		cleanTok := strings.TrimRight(tok, ".,;:")
		km := reTokenKV.FindStringSubmatch(cleanTok)
		if len(km) != 3 {
			// Trailing prose stops KV parsing only if required fields were already collected.
			break
		}
		k, val := km[1], km[2]
		if _, dup := kv[k]; dup {
			return nil
		}
		kv[k] = val
		unknownOrder = append(unknownOrder, k)
	}

	key := kv["key"]
	state := kv["state"]
	if key == "" || state == "" || !isValidMachineState(state) {
		return nil
	}

	var pr *int
	if prStr, ok := kv["pr"]; ok {
		n, valid := parseUintString(prStr)
		if !valid {
			return nil
		}
		pr = &n
	}

	var head *string
	if hStr, ok := kv["head"]; ok {
		if !reHeadHex.MatchString(hStr) {
			return nil
		}
		h := strings.ToLower(hStr)
		if len(h) > MachineLineHeadLength {
			h = h[:MachineLineHeadLength]
		}
		head = &h
	}

	extra := make(map[string]string)
	for _, k := range []string{"asof", "re", "jira"} {
		if v, ok := kv[k]; ok {
			if !reDigitsOnly.MatchString(v) {
				return nil
			}
			extra[k] = v
		}
	}
	if turn, ok := kv["turn"]; ok {
		if !reTurnValue.MatchString(turn) {
			return nil
		}
		extra["turn"] = turn
	}
	for _, k := range unknownOrder {
		switch k {
		case "key", "pr", "head", "state", "asof", "re", "jira", "turn":
		default:
			extra[k] = kv[k]
		}
	}

	return &ParsedMachineLine{
		Sender: sender,
		Marker: marker,
		Key:    key,
		PR:     pr,
		Head:   head,
		State:  state,
		Extra:  extra,
	}
}

func splitMachineMarker(rest string) (string, string) {
	known := append([]string{}, markers.DefaultMarkers...)
	sort.Slice(known, func(i, j int) bool { return len(known[i]) > len(known[j]) })
	for _, mk := range known {
		if strings.HasPrefix(rest, mk+" ") {
			return mk, strings.TrimSpace(rest[len(mk)+1:])
		}
	}
	idx := strings.IndexByte(rest, ' ')
	if idx <= 0 {
		return "", ""
	}
	candidate := rest[:idx]
	if !MarkerBodyRe.MatchString(candidate) {
		return "", ""
	}
	return candidate, strings.TrimSpace(rest[idx+1:])
}

// WithMachineLine prepends the formatted machine line unless the body already starts with the identical line.
func WithMachineLine(body, sender, marker string, fields *MachineLineFields) (string, error) {
	if fields == nil {
		return body, nil
	}
	desired := FormatLine(sender, marker, *fields)
	existing := ParseLine(body)
	if existing != nil {
		if !machineLinesEqual(existing, sender, marker, fields) {
			return "", newMachineLineError("body already starts with a different machine line")
		}
		return body, nil
	}
	if strings.TrimSpace(body) == "" {
		return desired, nil
	}
	return desired + "\n\n" + body, nil
}

func machineLinesEqual(p *ParsedMachineLine, sender, marker string, f *MachineLineFields) bool {
	if p.Sender != sender || p.Marker != marker || p.Key != f.Key || p.State != f.State {
		return false
	}
	if (p.PR == nil) != (f.PR == nil) || (p.PR != nil && *p.PR != *f.PR) {
		return false
	}
	if (p.Head == nil) != (f.Head == nil) || (p.Head != nil && *p.Head != *f.Head) {
		return false
	}
	if len(p.Extra) != len(f.Extra) {
		return false
	}
	for k, v := range p.Extra {
		if f.Extra[k] != v {
			return false
		}
	}
	return true
}
