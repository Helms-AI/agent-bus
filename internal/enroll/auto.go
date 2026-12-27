package enroll

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

const (
	DefaultMaxAgeS        = 1800
	DefaultMaxPerDay      = 3
	DefaultMaxTotalPerDay = 10
	MaxExpiresDays        = 400
	dayMillis             = 86_400 * time.Second
)

var (
	autoRuleKeys = map[string]struct{}{
		"agent": {}, "identity": {}, "adapters": {}, "role": {},
		"may_send": {}, "ticket_pattern": {}, "channel": {},
		"max_age_s": {}, "max_per_day": {}, "max_total_per_day": {}, "expires": {},
		"issued_by": {},
	}
	sourceRe       = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)
	authIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._@+-]{0,127}$`)
	agentPatternRe = regexp.MustCompile(`^[A-Za-z0-9*][A-Za-z0-9_.*-]{0,63}$`)
	hasAlphaNumRe  = regexp.MustCompile(`[A-Za-z0-9]`)
	deviceKeyFPRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// IssuerProof records the issuing actor and their Ed25519 device key SHA-256 hex fingerprint
// so redemption paths can re-verify issuer authority at redemption time.
type IssuerProof struct {
	Actor       string `json:"actor"`
	DeviceKeyFP string `json:"device_key_fp"` // SHA-256 hex of issuer's Ed25519 device key
}

// IssuerAuthorityCheck verifies at redemption time that the issuer of a rule, grant,
// or invite is still authorized and that their device key has not been revoked.
type IssuerAuthorityCheck interface {
	VerifyIssuer(ctx context.Context, proof IssuerProof) error
}

// ParseIssuerProof validates a raw map into an *IssuerProof.
func ParseIssuerProof(raw any) (*IssuerProof, error) {
	if raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case IssuerProof:
		cp := v
		if err := ValidateIssuerProof(&cp); err != nil {
			return nil, err
		}
		return &cp, nil
	case *IssuerProof:
		if v == nil {
			return nil, nil
		}
		cp := *v
		if err := ValidateIssuerProof(&cp); err != nil {
			return nil, err
		}
		return &cp, nil
	case map[string]any:
		actor, _ := v["actor"].(string)
		fp, _ := v["device_key_fp"].(string)
		p := &IssuerProof{Actor: actor, DeviceKeyFP: fp}
		if err := ValidateIssuerProof(p); err != nil {
			return nil, err
		}
		return p, nil
	default:
		return nil, fmt.Errorf("issued_by must be { actor, device_key_fp }")
	}
}

// ValidateIssuerProof verifies that actor and device_key_fp are well-formed.
func ValidateIssuerProof(p *IssuerProof) error {
	if p == nil {
		return nil
	}
	if !envelope.AgentRe.MatchString(p.Actor) {
		return fmt.Errorf("issued_by.actor must be a valid agent id")
	}
	if !deviceKeyFPRe.MatchString(p.DeviceKeyFP) {
		return fmt.Errorf("issued_by.device_key_fp must be a 64-character lowercase hex SHA-256 fingerprint")
	}
	return nil
}

// AuthIdentity represents an authenticated external approver identity ({ source, id }).
type AuthIdentity struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}

// NormalizedRule is the validated, ID-stamped rule form used for matching and quotas.
type NormalizedRule struct {
	Index           int            `json:"index"`
	ID              string         `json:"id"`
	Agent           string         `json:"agent"`
	Identities      []AuthIdentity `json:"identities"`
	Adapters        []string       `json:"adapters"`
	Role            *string        `json:"role"`
	MaySend         []string       `json:"may_send"`
	TicketPattern   *string        `json:"ticket_pattern"`
	Channel         []string       `json:"channel"`
	MaxAgeS         int            `json:"max_age_s"`
	MaxPerDay       int            `json:"max_per_day"`
	MaxTotalPerDay  int            `json:"max_total_per_day"`
	ExpiresUnixNano *int64         `json:"expires,omitempty"`
	IssuedBy        *IssuerProof   `json:"issued_by,omitempty"`
}

// OutstandingGrant tracks a standing-approval single live grant per agent.
type OutstandingGrant struct {
	Fingerprint string `json:"fingerprint"`
	GrantID     string `json:"grant_id"`
	ExpiresAt   string `json:"expires_at"`
}

func badRule(i int, msg string) error {
	return buserr.New("bad_config", fmt.Sprintf("registry.auto_approve[%d]: %s", i, msg))
}

// ParseIdentity parses `<source>:<id>` (splitting at the first colon) into AuthIdentity.
func ParseIdentity(text string) (AuthIdentity, error) {
	at := strings.IndexByte(text, ':')
	source := ""
	id := ""
	if at != -1 {
		source = text[:at]
		id = text[at+1:]
	}
	if !sourceRe.MatchString(source) || strings.TrimSpace(id) == "" || strings.Contains(id, "*") || !authIDRe.MatchString(id) {
		return AuthIdentity{}, buserr.New("bad_identity", "give the authenticated identity as <source>:<id>, for example jira:<account id>; the id may not be empty or contain *")
	}
	return AuthIdentity{Source: source, ID: id}, nil
}

// GlobMatch evaluates `*`-wildcard glob patterns matching Node's util.globMatch.
func GlobMatch(pattern, text string) bool {
	if pattern == "*" {
		return true
	}
	parts := strings.Split(pattern, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	re, err := regexp.Compile("^" + strings.Join(parts, ".*") + "$")
	if err != nil {
		return false
	}
	return re.MatchString(text)
}

func parseExpiresTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.000Z07:00", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid date")
}

// ValidateRule validates one entry of `registry.auto_approve` and returns bad_config on violation.
func ValidateRule(rule map[string]any, idx int, now time.Time) error {
	if rule == nil {
		return badRule(idx, "a rule must be an object")
	}
	for k := range rule {
		if _, ok := autoRuleKeys[k]; !ok {
			return badRule(idx, "unknown key "+k)
		}
	}
	a, ok := rule["agent"].(string)
	if !ok || !agentPatternRe.MatchString(a) {
		return badRule(idx, `agent must be an agent id or a glob such as "bp-*"`)
	}
	if !hasAlphaNumRe.MatchString(a) {
		return badRule(idx, fmt.Sprintf(`agent "%s" matches every agent: name an agent, or a family with a literal part such as "bp-*". A wildcard may never replace the identity`, a))
	}
	rawID, exists := rule["identity"]
	if !exists || rawID == nil {
		return badRule(idx, "a rule needs an identity: the authenticated person or account who may enrol this agent. Without one, anybody who can post could enrol their own key")
	}
	var ids []any
	switch v := rawID.(type) {
	case []any:
		ids = v
	case map[string]any:
		ids = []any{v}
	default:
		return badRule(idx, "identity must be { source, id } or a list of them")
	}
	if len(ids) == 0 {
		return badRule(idx, "identity is an empty list: a rule needs at least one identity")
	}
	for _, item := range ids {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			return badRule(idx, "identity must be { source, id } or a list of them")
		}
		src, _ := m["source"].(string)
		id, _ := m["id"].(string)
		if !sourceRe.MatchString(src) {
			return badRule(idx, "identity.source must be a short lower-case name such as jira, teams or github")
		}
		if strings.TrimSpace(id) == "" {
			return badRule(idx, "identity.id is empty: name the account that may enrol this agent")
		}
		if strings.Contains(id, "*") {
			return badRule(idx, `identity.id may not contain "*": a wildcard may never replace the identity`)
		}
		if !authIDRe.MatchString(id) {
			return badRule(idx, "identity.id has characters an account id does not use")
		}
	}
	adList := toStringSlice(rule["adapters"])
	if len(adList) == 0 {
		return badRule(idx, `a rule needs adapters: the most the agent may be given, for example ["slack"]`)
	}
	for _, ad := range adList {
		if !envelope.AdapterNameRe.MatchString(ad) {
			return badRule(idx, "adapters must be adapter names")
		}
	}
	if r, exists := rule["role"]; exists && r != nil {
		rs, ok := r.(string)
		if !ok || !envelope.AgentRe.MatchString(rs) {
			return badRule(idx, "role must be a role name")
		}
	}
	if ms, exists := rule["may_send"]; exists && ms != nil {
		arr, ok := toStringSliceChecked(ms)
		if !ok {
			return badRule(idx, "may_send must be a list of markers (no wildcard)")
		}
		for _, m := range arr {
			if !envelope.MarkerBodyRe.MatchString(m) {
				return badRule(idx, "may_send must be a list of markers (no wildcard)")
			}
		}
	}
	if tp, exists := rule["ticket_pattern"]; exists && tp != nil {
		tps, ok := tp.(string)
		if !ok || len(tps) > 200 {
			return badRule(idx, "ticket_pattern must be a regular expression (at most 200 characters)")
		}
		if _, err := regexp.Compile(tps); err != nil {
			return badRule(idx, "ticket_pattern is not a valid regular expression")
		}
	}
	if ch, exists := rule["channel"]; exists && ch != nil {
		var list []string
		switch cv := ch.(type) {
		case string:
			list = []string{cv}
		default:
			var ok bool
			list, ok = toStringSliceChecked(ch)
			if !ok {
				return badRule(idx, "channel must be a name or a list of names")
			}
		}
		if len(list) == 0 {
			return badRule(idx, "channel must be a name or a list of names")
		}
		for _, c := range list {
			if c == "" || len(c) > 200 {
				return badRule(idx, "channel must be a name or a list of names")
			}
		}
	}
	for _, lim := range []struct {
		key string
		max int
	}{
		{"max_age_s", 86400},
		{"max_per_day", 100},
		{"max_total_per_day", 1000},
	} {
		if raw, exists := rule[lim.key]; exists && raw != nil {
			n, ok := toStrictInt(raw)
			if !ok || n < 1 || n > lim.max {
				return badRule(idx, fmt.Sprintf("%s must be a whole number from 1 to %d", lim.key, lim.max))
			}
		}
	}
	if expRaw, exists := rule["expires"]; exists && expRaw != nil {
		expStr, ok := expRaw.(string)
		if !ok {
			return badRule(idx, `expires must be a date such as "2027-03-01"`)
		}
		t, err := parseExpiresTime(expStr)
		if err != nil {
			return badRule(idx, `expires must be a date such as "2027-03-01"`)
		}
		if t.After(now.Add(time.Duration(MaxExpiresDays) * dayMillis)) {
			return badRule(idx, fmt.Sprintf("expires is more than %d days away: a standing approval should be renewed, not forgotten", MaxExpiresDays))
		}
	}
	if ibRaw, exists := rule["issued_by"]; exists && ibRaw != nil {
		if _, err := ParseIssuerProof(ibRaw); err != nil {
			return badRule(idx, err.Error())
		}
	}
	return nil
}

// ValidateRules validates a raw slice of rule maps.
func ValidateRules(rules []map[string]any, now time.Time) error {
	for i, r := range rules {
		if err := ValidateRule(r, i, now); err != nil {
			return err
		}
	}
	return nil
}

// NormalizeRule builds a NormalizedRule with the exact same SHA-256 12-hex ID calculation as Node.
func NormalizeRule(rule map[string]any, index int) NormalizedRule {
	var rawIDs []any
	switch v := rule["identity"].(type) {
	case []any:
		rawIDs = v
	case map[string]any:
		rawIDs = []any{v}
	}
	ids := make([]AuthIdentity, 0, len(rawIDs))
	idStrings := make([]string, 0, len(rawIDs))
	for _, it := range rawIDs {
		m, _ := it.(map[string]any)
		src, _ := m["source"].(string)
		id, _ := m["id"].(string)
		ids = append(ids, AuthIdentity{Source: src, ID: id})
		idStrings = append(idStrings, src+":"+id)
	}
	sort.Strings(idStrings)

	origAdapters := toStringSlice(rule["adapters"])
	sortedAdapters := uniqueSorted(origAdapters)

	var rolePtr *string
	if r, ok := rule["role"].(string); ok && r != "" {
		rc := r
		rolePtr = &rc
	}

	var maySend []string
	var sortedMaySend any = nil
	if ms := toStringSlice(rule["may_send"]); rule["may_send"] != nil {
		maySend = ms
		sortedMaySend = uniqueSorted(ms)
	}

	var ticketPtr *string
	if tp, ok := rule["ticket_pattern"].(string); ok && tp != "" {
		tc := tp
		ticketPtr = &tc
	}

	var channels []string
	var sortedChannels any = nil
	if ch, exists := rule["channel"]; exists && ch != nil {
		switch cv := ch.(type) {
		case string:
			channels = []string{cv}
		default:
			channels = toStringSlice(ch)
		}
		sc := slices.Clone(channels)
		sort.Strings(sc)
		sortedChannels = sc
	}

	var roleAny any = nil
	if rolePtr != nil {
		roleAny = *rolePtr
	}
	var ticketAny any = nil
	if ticketPtr != nil {
		ticketAny = *ticketPtr
	}

	idPayload, _ := json.Marshal([]any{
		rule["agent"],
		idStrings,
		sortedAdapters,
		roleAny,
		sortedMaySend,
		ticketAny,
		sortedChannels,
	})
	sum := sha256.Sum256(idPayload)
	ruleID := hex.EncodeToString(sum[:])[:12]

	maxAge := DefaultMaxAgeS
	if v, ok := toStrictInt(rule["max_age_s"]); ok {
		maxAge = v
	}
	maxPerDay := DefaultMaxPerDay
	if v, ok := toStrictInt(rule["max_per_day"]); ok {
		maxPerDay = v
	}
	maxTotal := DefaultMaxTotalPerDay
	if v, ok := toStrictInt(rule["max_total_per_day"]); ok {
		maxTotal = v
	}
	var expNano *int64
	if es, ok := rule["expires"].(string); ok && es != "" {
		if t, err := parseExpiresTime(es); err == nil {
			u := t.UnixMilli()
			expNano = &u
		}
	}
	issuedBy, _ := ParseIssuerProof(rule["issued_by"])
	return NormalizedRule{
		Index:           index,
		ID:              ruleID,
		Agent:           fmt.Sprint(rule["agent"]),
		Identities:      ids,
		Adapters:        origAdapters,
		Role:            rolePtr,
		MaySend:         maySend,
		TicketPattern:   ticketPtr,
		Channel:         channels,
		MaxAgeS:         maxAge,
		MaxPerDay:       maxPerDay,
		MaxTotalPerDay:  maxTotal,
		ExpiresUnixNano: expNano,
		IssuedBy:        issuedBy,
	}
}

// SelectRule narrows rules in staged order and returns the single matching rule or a specific refusal code.
func SelectRule(rules []NormalizedRule, agent string, reqAdapters []string, identity AuthIdentity, where string, now time.Time) (*NormalizedRule, error) {
	var c []NormalizedRule
	for _, r := range rules {
		if GlobMatch(r.Agent, agent) {
			c = append(c, r)
		}
	}
	if len(c) == 0 {
		return nil, buserr.New("no_rule", fmt.Sprintf("no standing approval covers %s: the owner has not written a rule for it (registry.auto_approve). The human path still works", agent))
	}

	var next []NormalizedRule
	for _, r := range c {
		for _, i := range r.Identities {
			if i.Source == identity.Source && i.ID == identity.ID {
				next = append(next, r)
				break
			}
		}
	}
	if len(next) == 0 {
		return nil, buserr.New("identity_mismatch", fmt.Sprintf("%s:%s is not an identity the rule for %s allows", identity.Source, identity.ID, agent))
	}
	c = next

	nowMs := now.UnixMilli()
	next = nil
	for _, r := range c {
		if r.ExpiresUnixNano == nil || nowMs <= *r.ExpiresUnixNano {
			next = append(next, r)
		}
	}
	if len(next) == 0 {
		return nil, buserr.New("rule_expired", fmt.Sprintf("the rule for %s has expired: the owner must renew it", agent))
	}
	c = next

	next = nil
	for _, r := range c {
		ok := true
		for _, a := range reqAdapters {
			if !slices.Contains(r.Adapters, a) {
				ok = false
				break
			}
		}
		if ok {
			next = append(next, r)
		}
	}
	if len(next) == 0 {
		return nil, buserr.New("adapters_not_allowed", fmt.Sprintf("the request asks for adapters the rule for %s does not allow (%s)", agent, strings.Join(reqAdapters, ", ")))
	}
	c = next

	next = nil
	for _, r := range c {
		if r.TicketPattern == nil && len(r.Channel) == 0 {
			next = append(next, r)
			continue
		}
		if where == "" {
			continue
		}
		tpOK := r.TicketPattern == nil || regexp.MustCompile(*r.TicketPattern).MatchString(where)
		chOK := len(r.Channel) == 0 || slices.Contains(r.Channel, where)
		if tpOK && chOK {
			next = append(next, r)
		}
	}
	if len(next) == 0 {
		suffix := "none was given (--where)"
		if where != "" {
			suffix = fmt.Sprintf(`"%s" is not one of them`, where)
		}
		return nil, buserr.New("where_not_allowed", fmt.Sprintf("the rule for %s only applies to requests posted in a particular ticket or channel, and %s", agent, suffix))
	}
	c = next

	if len(c) > 1 {
		idxs := make([]string, len(c))
		for i, r := range c {
			idxs[i] = strconv.Itoa(r.Index)
		}
		return nil, buserr.New("ambiguous_rule", fmt.Sprintf("%d rules match %s and %s:%s (numbers %s): make them distinct", len(c), agent, identity.Source, identity.ID, strings.Join(idxs, ", ")))
	}
	res := c[0]
	return &res, nil
}

// AutoState tracks standing-approval quotas, kill switch, outstanding grants, and audit trails.
type AutoState struct {
	Dir string
	Now func() time.Time
}

func NewAutoState(dir string, nowFn func() time.Time) *AutoState {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &AutoState{Dir: dir, Now: nowFn}
}

func (a *AutoState) dayStr() string {
	return a.Now().UTC().Format("2006-01-02")
}

func safeName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func agentHexKey(agent string) string {
	return hex.EncodeToString([]byte(agent))
}

func (a *AutoState) Paused() bool {
	_, err := os.Stat(filepath.Join(a.Dir, "paused"))
	return err == nil
}

func (a *AutoState) SetPaused(on bool) error {
	p := filepath.Join(a.Dir, "paused")
	if on {
		if err := os.MkdirAll(a.Dir, 0o700); err != nil {
			return err
		}
		fd, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = fd.WriteString(a.Now().UTC().Format(time.RFC3339Nano) + "\n")
			_ = fd.Close()
		}
		return nil
	}
	err := os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (a *AutoState) takeSlot(subDir, prefix string, max int) string {
	d := filepath.Join(a.Dir, subDir, a.dayStr())
	_ = os.MkdirAll(d, 0o700)
	for n := 1; n <= max; n++ {
		p := filepath.Join(d, fmt.Sprintf("%s__%d", prefix, n))
		fd, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = fd.WriteString(a.Now().UTC().Format(time.RFC3339Nano) + "\n")
			_ = fd.Close()
			return p
		}
	}
	return ""
}

// Reserve atomically claims one per-agent daily slot and one rule-wide daily slot.
func (a *AutoState) Reserve(ruleID, agent string, maxPerAgent, maxTotal int) (handles []string, full string) {
	mine := a.takeSlot("slots", ruleID+"__"+agentHexKey(agent), maxPerAgent)
	if mine == "" {
		return nil, "agent"
	}
	tot := a.takeSlot("totals", ruleID, maxTotal)
	if tot == "" {
		a.Release([]string{mine})
		return nil, "total"
	}
	return []string{mine, tot}, ""
}

// Release removes previously claimed slot files.
func (a *AutoState) Release(handles []string) {
	for _, h := range handles {
		_ = os.Remove(h)
	}
}

func (a *AutoState) countDir(subDir, prefix string) int {
	d := filepath.Join(a.Dir, subDir, a.dayStr())
	entries, err := os.ReadDir(d)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, prefix) {
			suffix := name[len(prefix):]
			if _, err := strconv.Atoi(suffix); err == nil {
				n++
			}
		}
	}
	return n
}

func (a *AutoState) UsedToday(ruleID, agent string) int {
	return a.countDir("slots", ruleID+"__"+agentHexKey(agent)+"__")
}

func (a *AutoState) UsedTodayByRule(ruleID string) int {
	return a.countDir("totals", ruleID+"__")
}

func (a *AutoState) Outstanding(agent string) *OutstandingGrant {
	b, err := os.ReadFile(filepath.Join(a.Dir, "outstanding", safeName(agent)+".json"))
	if err != nil {
		return nil
	}
	var out OutstandingGrant
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	t, err := parseExpiresTime(out.ExpiresAt)
	if err != nil || !t.After(a.Now()) {
		return nil
	}
	return &out
}

func (a *AutoState) SetOutstanding(agent string, g OutstandingGrant) {
	dir := filepath.Join(a.Dir, "outstanding")
	_ = os.MkdirAll(dir, 0o700)
	b, _ := json.Marshal(g)
	b = append(b, '\n')
	_ = os.WriteFile(filepath.Join(dir, safeName(agent)+".json"), b, 0o600)
}

func (a *AutoState) ClearOutstanding(agent string) *OutstandingGrant {
	held := a.Outstanding(agent)
	_ = os.Remove(filepath.Join(a.Dir, "outstanding", safeName(agent)+".json"))
	return held
}

func (a *AutoState) appendLine(name string, entry map[string]any) {
	_ = os.MkdirAll(a.Dir, 0o700)
	b, _ := json.Marshal(entry)
	b = append(b, '\n')
	fd, err := os.OpenFile(filepath.Join(a.Dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = fd.Write(b)
	_ = fd.Close()
}

func (a *AutoState) tailLines(name string, max int) []map[string]any {
	b, err := os.ReadFile(filepath.Join(a.Dir, name))
	if err != nil {
		return []map[string]any{}
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []map[string]any{}
	}
	if len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	out := make([]map[string]any, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m != nil {
			out = append(out, m)
		}
	}
	return out
}

func (a *AutoState) Audit(entry map[string]any) { a.appendLine("audit.jsonl", entry) }
func (a *AutoState) LastAudit(n int) []map[string]any {
	if n <= 0 {
		n = 20
	}
	return a.tailLines("audit.jsonl", n)
}
func (a *AutoState) LogRelease(entry map[string]any) { a.appendLine("releases.jsonl", entry) }
func (a *AutoState) LastReleases(n int) []map[string]any {
	if n <= 0 {
		n = 20
	}
	return a.tailLines("releases.jsonl", n)
}
func (a *AutoState) Attempt(entry map[string]any) { a.appendLine("attempts.jsonl", entry) }
func (a *AutoState) RecentAttempts(n int) []map[string]any {
	if n <= 0 {
		n = 200
	}
	return a.tailLines("attempts.jsonl", n)
}

// RevokeDeviceKey durably marks an issuer's device key fingerprint as revoked so standing
// rules and unspent grants stamped with that key fail redemption with inviter_revoked.
func (a *AutoState) RevokeDeviceKey(deviceKeyFP string) error {
	fp := strings.ToLower(strings.TrimSpace(deviceKeyFP))
	if !deviceKeyFPRe.MatchString(fp) {
		return buserr.New("bad_key", "device_key_fp must be a 64-character lowercase hex SHA-256 fingerprint")
	}
	dir := filepath.Join(a.Dir, "revoked_keys")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(dir, fp)
	fd, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, _ = fd.WriteString(a.Now().UTC().Format(time.RFC3339Nano) + "\n")
		_ = fd.Close()
		return nil
	}
	if os.IsExist(err) {
		return nil
	}
	return err
}

// IsDeviceKeyRevoked reports whether deviceKeyFP has been revoked in AutoState.
func (a *AutoState) IsDeviceKeyRevoked(deviceKeyFP string) bool {
	fp := strings.ToLower(strings.TrimSpace(deviceKeyFP))
	if !deviceKeyFPRe.MatchString(fp) {
		return false
	}
	_, err := os.Stat(filepath.Join(a.Dir, "revoked_keys", fp))
	return err == nil
}

// StampRuleIssuer attaches an IssuerProof to a raw standing-approval rule map.
func StampRuleIssuer(rule map[string]any, proof IssuerProof) error {
	if err := ValidateIssuerProof(&proof); err != nil {
		return buserr.New("bad_config", err.Error())
	}
	rule["issued_by"] = map[string]any{
		"actor":         proof.Actor,
		"device_key_fp": proof.DeviceKeyFP,
	}
	return nil
}

// RuleTemplate builds and validates a starter `registry.auto_approve` rule.
func RuleTemplate(agent string, identities []AuthIdentity, adapters []string, role, expires string, now time.Time) (map[string]any, error) {
	when := expires
	if when == "" {
		when = "90d"
	}
	if strings.HasSuffix(when, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(when, "d")); err == nil {
			when = now.Add(time.Duration(days) * dayMillis).UTC().Format("2006-01-02")
		}
	}
	idObjs := make([]any, len(identities))
	for i, id := range identities {
		idObjs[i] = map[string]any{"source": id.Source, "id": id.ID}
	}
	var idField any = idObjs
	if len(idObjs) == 1 {
		idField = idObjs[0]
	}
	rule := map[string]any{
		"agent":     agent,
		"identity":  idField,
		"adapters":  slices.Clone(adapters),
		"max_age_s": DefaultMaxAgeS,
		"max_per_day": DefaultMaxPerDay,
		"expires":   when,
	}
	if role != "" {
		rule["role"] = role
	}
	if err := ValidateRule(rule, 0, now); err != nil {
		return nil, err
	}
	return rule, nil
}

func toStringSlice(raw any) []string {
	out, _ := toStringSliceChecked(raw)
	return out
}

func toStringSliceChecked(raw any) ([]string, bool) {
	switch v := raw.(type) {
	case []string:
		return slices.Clone(v), true
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func uniqueSorted(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func toStrictInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		i := int(v)
		return i, float64(i) == v
	case json.Number:
		i, err := v.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}
