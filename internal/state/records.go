package state

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/markers"
)

const (
	RecordMaxAttempts = 5
	RecordLeaseTTL    = 15 * time.Minute
)

var (
	RecordStates = []string{"pending", "claimed", "done", "failed"}
)

// RecordTarget identifies the extracted opaque external reference target for a queued record.
type RecordTarget struct {
	Issue string `json:"issue"`
	From  string `json:"from"` // line | thread | subject | subject-word
}

// NextRecordItem is handed out to a leased record-worker consumer.
type NextRecordItem struct {
	ID         string  `json:"id"`
	Issue      *string `json:"issue"`
	Body       string  `json:"body"`
	Attempts   int     `json:"attempts"`
	Lease      string  `json:"lease"`
	LeaseUntil string  `json:"lease_until"`
	Marker     string  `json:"marker"`
}

// ExtractRecordTarget checks machine line key -> thread -> whole subject -> subject first word.
func ExtractRecordTarget(env *envelope.Envelope, ticketPattern ...string) *RecordTarget {
	patStr := envelope.MachineLineDefaultKeyPattern
	if len(ticketPattern) > 0 && ticketPattern[0] != "" {
		patStr = ticketPattern[0]
	}
	pat, err := regexp.Compile(patStr)
	if err != nil {
		pat = regexp.MustCompile(envelope.MachineLineDefaultKeyPattern)
	}
	if ml := envelope.ParseLine(env.Body); ml != nil && pat.MatchString(ml.Key) {
		return &RecordTarget{Issue: ml.Key, From: "line"}
	}
	if pat.MatchString(env.Thread) {
		return &RecordTarget{Issue: env.Thread, From: "thread"}
	}
	if pat.MatchString(strings.TrimSpace(env.Subject)) {
		return &RecordTarget{Issue: strings.TrimSpace(env.Subject), From: "subject"}
	}
	firstWord, _, _ := strings.Cut(strings.TrimSpace(env.Subject), " ")
	if pat.MatchString(firstWord) {
		return &RecordTarget{Issue: firstWord, From: "subject-word"}
	}
	return nil
}

// RecordSinkSPI defines operations shared by filesystem RecordSink and JetStream KVRecordSink.
type RecordSinkSPI interface {
	Write(ctx context.Context, env *envelope.Envelope) (map[string]any, error)
	List(ctx context.Context, status ...string) ([]map[string]any, error)
	Get(ctx context.Context, id string) (map[string]any, error)
	Claim(ctx context.Context, limit ...int) ([]map[string]any, error)
	Next(ctx context.Context) (*NextRecordItem, error)
	Done(ctx context.Context, id string, meta map[string]any) (map[string]any, error)
	Fail(ctx context.Context, id, reason string, lease ...string) (map[string]any, error)
	Skip(ctx context.Context, id, reason string, lease ...string) (map[string]any, error)
}

func randomLeaseToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func buildRecordDoc(env *envelope.Envelope, pat string, now time.Time) map[string]any {
	tgt := ExtractRecordTarget(env, pat)
	var tgtAny any
	if tgt != nil {
		tgtAny = map[string]any{"issue": tgt.Issue, "from": tgt.From}
	}
	return map[string]any{
		"v":          1,
		"id":         env.ID,
		"status":     "pending",
		"state":      "pending",
		"created_at": now.UTC().Format("2006-01-02T15:04:05.000Z"),
		"attempts":   0,
		"target":     tgtAny,
		"marker":     env.Marker,
		"from":       env.From,
		"thread":     env.Thread,
		"subject":    env.Subject,
		"text":       envelope.ToText(env, envelope.TextOptions{Meta: envelope.MetaID}),
		"envelope":   env,
		"history":    []any{},
	}
}

func toNextItem(rec map[string]any) *NextRecordItem {
	var issuePtr *string
	if tMap, ok := rec["target"].(map[string]any); ok {
		if iss, ok := tMap["issue"].(string); ok && iss != "" {
			issuePtr = &iss
		}
	}
	attempts := 0
	switch tv := rec["attempts"].(type) {
	case int:
		attempts = tv
	case float64:
		attempts = int(tv)
	}
	lease, _ := rec["lease"].(string)
	leaseUntil, _ := rec["lease_until"].(string)
	return &NextRecordItem{
		ID:         fmt.Sprint(rec["id"]),
		Issue:      issuePtr,
		Body:       fmt.Sprint(rec["text"]),
		Attempts:   attempts,
		Lease:      lease,
		LeaseUntil: leaseUntil,
		Marker:     fmt.Sprint(rec["marker"]),
	}
}

// RecordSink persists WAL-backed record handoff queues on disk.
type RecordSink struct {
	dir           string
	ticketPattern string
	now           func() time.Time
	mu            sync.Mutex
}

// NewRecordSink creates a filesystem RecordSink under dir.
func NewRecordSink(dir string, ticketPattern string, nowFn ...func() time.Time) *RecordSink {
	fn := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		fn = nowFn[0]
	}
	return &RecordSink{
		dir:           dir,
		ticketPattern: ticketPattern,
		now:           fn,
	}
}

func (r *RecordSink) ensureLayout() error {
	for _, st := range RecordStates {
		if err := os.MkdirAll(filepath.Join(r.dir, st), 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (r *RecordSink) findRecordLocked(id string) (state, filePath string, doc map[string]any) {
	for _, st := range RecordStates {
		p := filepath.Join(r.dir, st, id+".json")
		raw, err := os.ReadFile(p)
		if err == nil {
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				return st, p, m
			}
		}
	}
	return "", "", nil
}

func (r *RecordSink) writeFileLocked(p string, doc map[string]any) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (r *RecordSink) moveStateLocked(id, fromState, toState string, doc map[string]any) error {
	fromPath := filepath.Join(r.dir, fromState, id+".json")
	toPath := filepath.Join(r.dir, toState, id+".json")
	doc["status"] = toState
	doc["state"] = toState

	// Write WAL transition marker so a crash mid-move recovers cleanly.
	txPath := filepath.Join(r.dir, ".transition.json")
	txBytes, _ := json.Marshal(map[string]string{"id": id, "from": fromState, "to": toState})
	_ = os.WriteFile(txPath, txBytes, 0o600)

	if err := r.writeFileLocked(toPath, doc); err != nil {
		return err
	}
	if fromState != toState {
		_ = os.Remove(fromPath)
	}
	_ = os.Remove(txPath)
	return nil
}

func (r *RecordSink) Write(_ context.Context, env *envelope.Envelope) (map[string]any, error) {
	if env == nil {
		return nil, errors.New("invalid_envelope", "missing envelope")
	}
	if markers.Contains(markers.NeverRecordMarkers, env.Marker) {
		return map[string]any{"queued": false, "skipped": true, "id": env.ID}, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLayout(); err != nil {
		return nil, err
	}
	if st, _, existing := r.findRecordLocked(env.ID); st != "" && existing != nil {
		return map[string]any{
			"queued":    false,
			"duplicate": true,
			"state":     st,
			"id":        env.ID,
			"target":    existing["target"],
		}, nil
	}

	doc := buildRecordDoc(env, r.ticketPattern, r.now())
	if err := r.writeFileLocked(filepath.Join(r.dir, "pending", env.ID+".json"), doc); err != nil {
		return nil, err
	}
	var tgtOut any
	if t := ExtractRecordTarget(env, r.ticketPattern); t != nil {
		tgtOut = map[string]any{"issue": t.Issue, "from": t.From}
	}
	return map[string]any{
		"queued": true,
		"id":     env.ID,
		"state":  "pending",
		"target": tgtOut,
	}, nil
}

func isClaimLeaseExpired(doc map[string]any, now time.Time) bool {
	if doc == nil {
		return false
	}
	st, _ := doc["state"].(string)
	if st == "" {
		st, _ = doc["status"].(string)
	}
	if st != "claimed" {
		return false
	}
	lu, _ := doc["lease_until"].(string)
	if lu == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, lu)
	return err == nil && !t.After(now)
}

func normalizeRecordReadView(doc map[string]any, now time.Time) map[string]any {
	if doc == nil || !isClaimLeaseExpired(doc, now) {
		return doc
	}
	cp := make(map[string]any, len(doc)+1)
	for k, v := range doc {
		cp[k] = v
	}
	cp["state"] = "pending"
	cp["status"] = "pending"
	cp["lease_expired"] = true
	delete(cp, "lease")
	delete(cp, "lease_until")
	return cp
}

func (r *RecordSink) Get(_ context.Context, id string) (map[string]any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _, doc := r.findRecordLocked(id)
	return normalizeRecordReadView(doc, r.now()), nil
}

func (r *RecordSink) List(_ context.Context, status ...string) ([]map[string]any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	want := ""
	if len(status) > 0 {
		want = status[0]
	}
	states := RecordStates
	if want == "pending" {
		// Expired leases still stored under claimed/ are reclaimable pending work.
		states = []string{"pending", "claimed"}
	} else if want != "" {
		states = []string{want}
	}
	out := make([]map[string]any, 0)
	for _, st := range states {
		entries, err := os.ReadDir(filepath.Join(r.dir, st))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(r.dir, st, e.Name()))
			if err != nil {
				continue
			}
			var doc map[string]any
			if json.Unmarshal(raw, &doc) == nil {
				view := normalizeRecordReadView(doc, now)
				effState, _ := view["state"].(string)
				if effState == "" {
					effState, _ = view["status"].(string)
				}
				if want == "" || effState == want {
					out = append(out, view)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ci, _ := out[i]["created_at"].(string)
		cj, _ := out[j]["created_at"].(string)
		if ci != cj {
			return ci < cj
		}
		return fmt.Sprint(out[i]["id"]) < fmt.Sprint(out[j]["id"])
	})
	return out, nil
}

func (r *RecordSink) reclaimExpiredLocked(now time.Time) {
	claimedDir := filepath.Join(r.dir, "claimed")
	entries, err := os.ReadDir(claimedDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(claimedDir, e.Name()))
		if err != nil {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		lu, _ := doc["lease_until"].(string)
		if t, err := time.Parse(time.RFC3339Nano, lu); err == nil && !t.After(now) {
			_ = r.moveStateLocked(fmt.Sprint(doc["id"]), "claimed", "pending", doc)
		}
	}
}

func (r *RecordSink) Claim(_ context.Context, limit ...int) ([]map[string]any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLayout(); err != nil {
		return nil, err
	}
	now := r.now()
	r.reclaimExpiredLocked(now)

	pendDir := filepath.Join(r.dir, "pending")
	entries, err := os.ReadDir(pendDir)
	if err != nil {
		return []map[string]any{}, nil
	}
	var docs []map[string]any
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(pendDir, e.Name()))
		if err != nil {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			docs = append(docs, doc)
		}
	}
	sort.Slice(docs, func(i, j int) bool {
		return fmt.Sprint(docs[i]["created_at"]) < fmt.Sprint(docs[j]["created_at"])
	})
	maxClaim := len(docs)
	if len(limit) > 0 && limit[0] > 0 && limit[0] < maxClaim {
		maxClaim = limit[0]
	}

	claimed := make([]map[string]any, 0, maxClaim)
	leaseUntil := now.Add(RecordLeaseTTL).UTC().Format("2006-01-02T15:04:05.000Z")
	for i := 0; i < maxClaim; i++ {
		doc := docs[i]
		attempts, _ := asInt(doc["attempts"])
		doc["attempts"] = attempts + 1
		doc["lease"] = randomLeaseToken()
		doc["lease_until"] = leaseUntil
		if err := r.moveStateLocked(fmt.Sprint(doc["id"]), "pending", "claimed", doc); err != nil {
			return claimed, err
		}
		claimed = append(claimed, doc)
	}
	return claimed, nil
}

func (r *RecordSink) Next(ctx context.Context) (*NextRecordItem, error) {
	items, err := r.Claim(ctx, 1)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return toNextItem(items[0]), nil
}

func (r *RecordSink) Done(_ context.Context, id string, meta map[string]any) (map[string]any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, _, doc := r.findRecordLocked(id)
	if st == "done" && doc != nil {
		return doc, nil
	}
	if st != "claimed" || doc == nil {
		return nil, errors.New("not_claimed", fmt.Sprintf("record %s is not claimed", id))
	}
	if meta != nil {
		if reqLease, ok := meta["lease"].(string); ok && reqLease != "" && doc["lease"] != reqLease {
			return nil, errors.New("stale_lease", fmt.Sprintf("record %s lease mismatch", id))
		}
		for k, v := range meta {
			if k != "lease" {
				doc[k] = v
			}
		}
	}
	doc["done_at"] = r.now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err := r.moveStateLocked(id, "claimed", "done", doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func (r *RecordSink) Fail(_ context.Context, id, reason string, lease ...string) (map[string]any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, _, doc := r.findRecordLocked(id)
	if st != "claimed" || doc == nil {
		return nil, errors.New("not_claimed", fmt.Sprintf("record %s is not claimed", id))
	}
	if len(lease) > 0 && lease[0] != "" && doc["lease"] != lease[0] {
		return nil, errors.New("stale_lease", fmt.Sprintf("record %s lease mismatch", id))
	}
	attempts, _ := asInt(doc["attempts"])
	if attempts == 0 {
		attempts = 1
		doc["attempts"] = attempts
	}
	doc["last_error"] = reason
	dest := "pending"
	if attempts >= RecordMaxAttempts {
		dest = "failed"
	}
	if err := r.moveStateLocked(id, "claimed", dest, doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func (r *RecordSink) Skip(_ context.Context, id, reason string, lease ...string) (map[string]any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, _, doc := r.findRecordLocked(id)
	if doc == nil {
		return nil, errors.New("not_claimed", fmt.Sprintf("record %s not found", id))
	}
	if len(lease) > 0 && lease[0] != "" && st == "claimed" && doc["lease"] != lease[0] {
		return nil, errors.New("stale_lease", fmt.Sprintf("record %s lease mismatch", id))
	}
	doc["skipped_reason"] = reason
	doc["skipped"] = true
	if err := r.moveStateLocked(id, st, "done", doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// KVRecordSink stores queued records across shared JetStream KV buckets with CAS lease fencing.
type KVRecordSink struct {
	rows          KVRows
	ticketPattern string
	now           func() time.Time
}

// NewKVRecordSink constructs a shared KV-backed record queue.
func NewKVRecordSink(rows KVRows, ticketPattern string, nowFn ...func() time.Time) *KVRecordSink {
	fn := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		fn = nowFn[0]
	}
	return &KVRecordSink{rows: rows, ticketPattern: ticketPattern, now: fn}
}

func (k *KVRecordSink) recordKey(id string) string {
	return "records." + id
}

func (k *KVRecordSink) Write(ctx context.Context, env *envelope.Envelope) (map[string]any, error) {
	if env == nil {
		return nil, errors.New("invalid_envelope", "missing envelope")
	}
	if markers.Contains(markers.NeverRecordMarkers, env.Marker) {
		return map[string]any{"queued": false, "skipped": true, "id": env.ID}, nil
	}
	resAny, err := k.rows.Change(ctx, k.recordKey(env.ID), func(old any) (any, bool, any, error) {
		if oldMap, ok := old.(map[string]any); ok && oldMap != nil {
			return nil, true, map[string]any{
				"queued":    false,
				"duplicate": true,
				"state":     oldMap["state"],
				"id":        env.ID,
				"target":    oldMap["target"],
			}, nil
		}
		doc := buildRecordDoc(env, k.ticketPattern, k.now())
		return doc, false, map[string]any{
			"queued": true,
			"id":     env.ID,
			"state":  "pending",
			"target": doc["target"],
		}, nil
	})
	if err != nil {
		return nil, err
	}
	m, _ := resAny.(map[string]any)
	return m, nil
}

func (k *KVRecordSink) Get(ctx context.Context, id string) (map[string]any, error) {
	v, err := k.rows.Value(ctx, k.recordKey(id))
	if err != nil || v == nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	return normalizeRecordReadView(m, k.now()), nil
}

func (k *KVRecordSink) List(ctx context.Context, status ...string) ([]map[string]any, error) {
	keys, err := k.rows.List(ctx, "records.")
	if err != nil {
		return nil, err
	}
	want := ""
	if len(status) > 0 {
		want = status[0]
	}
	now := k.now()
	vals := FetchKVValues(ctx, k.rows, keys)
	out := make([]map[string]any, 0)
	for _, key := range keys {
		if m, ok := vals[key].(map[string]any); ok {
			view := normalizeRecordReadView(m, now)
			effState, _ := view["state"].(string)
			if effState == "" {
				effState, _ = view["status"].(string)
			}
			if want == "" || effState == want {
				out = append(out, view)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return fmt.Sprint(out[i]["created_at"]) < fmt.Sprint(out[j]["created_at"])
	})
	return out, nil
}

func (k *KVRecordSink) Claim(ctx context.Context, limit ...int) ([]map[string]any, error) {
	keys, err := k.rows.List(ctx, "records.")
	if err != nil {
		return nil, err
	}
	vals := FetchKVValues(ctx, k.rows, keys)
	all := make([]map[string]any, 0, len(vals))
	for _, key := range keys {
		if m, ok := vals[key].(map[string]any); ok {
			all = append(all, m)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return fmt.Sprint(all[i]["created_at"]) < fmt.Sprint(all[j]["created_at"])
	})
	maxClaim := len(all)
	if len(limit) > 0 && limit[0] > 0 {
		maxClaim = limit[0]
	}

	now := k.now()
	leaseUntil := now.Add(RecordLeaseTTL).UTC().Format("2006-01-02T15:04:05.000Z")
	var claimed []map[string]any
	for _, item := range all {
		if len(claimed) >= maxClaim {
			break
		}
		id := fmt.Sprint(item["id"])
		res, err := k.rows.Change(ctx, k.recordKey(id), func(old any) (any, bool, any, error) {
			cur, _ := old.(map[string]any)
			if cur == nil {
				return nil, true, nil, nil
			}
			st, _ := cur["state"].(string)
			claimable := st == "pending"
			if st == "claimed" {
				if lu, ok := cur["lease_until"].(string); ok {
					if t, perr := time.Parse(time.RFC3339Nano, lu); perr == nil && !t.After(now) {
						claimable = true
					}
				}
			}
			if !claimable {
				return nil, true, nil, nil
			}
			attempts, _ := asInt(cur["attempts"])
			cur["attempts"] = attempts + 1
			cur["state"] = "claimed"
			cur["status"] = "claimed"
			cur["lease"] = randomLeaseToken()
			cur["lease_until"] = leaseUntil
			return cur, false, cur, nil
		})
		if err == nil && res != nil {
			if m, ok := res.(map[string]any); ok {
				claimed = append(claimed, m)
			}
		}
	}
	if claimed == nil {
		claimed = []map[string]any{}
	}
	return claimed, nil
}

func (k *KVRecordSink) Next(ctx context.Context) (*NextRecordItem, error) {
	items, err := k.Claim(ctx, 1)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return toNextItem(items[0]), nil
}

func (k *KVRecordSink) Done(ctx context.Context, id string, meta map[string]any) (map[string]any, error) {
	res, err := k.rows.Change(ctx, k.recordKey(id), func(old any) (any, bool, any, error) {
		cur, _ := old.(map[string]any)
		if cur == nil {
			return nil, true, nil, errors.New("not_claimed", "record not found")
		}
		if cur["state"] == "done" {
			return nil, true, cur, nil
		}
		if cur["state"] != "claimed" {
			return nil, true, nil, errors.New("not_claimed", "record is not claimed")
		}
		if meta != nil {
			if reqLease, ok := meta["lease"].(string); ok && reqLease != "" && cur["lease"] != reqLease {
				return nil, true, nil, errors.New("stale_lease", "record lease expired or held by another worker")
			}
			for key, val := range meta {
				if key != "lease" {
					cur[key] = val
				}
			}
		}
		cur["state"] = "done"
		cur["status"] = "done"
		cur["done_at"] = k.now().UTC().Format("2006-01-02T15:04:05.000Z")
		return cur, false, cur, nil
	})
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return m, nil
}

func (k *KVRecordSink) Fail(ctx context.Context, id, reason string, lease ...string) (map[string]any, error) {
	res, err := k.rows.Change(ctx, k.recordKey(id), func(old any) (any, bool, any, error) {
		cur, _ := old.(map[string]any)
		if cur == nil || cur["state"] != "claimed" {
			return nil, true, nil, errors.New("not_claimed", "record is not claimed")
		}
		if len(lease) > 0 && lease[0] != "" && cur["lease"] != lease[0] {
			return nil, true, nil, errors.New("stale_lease", "record lease mismatch")
		}
		attempts, _ := asInt(cur["attempts"])
		if attempts == 0 {
			attempts = 1
		}
		cur["attempts"] = attempts
		cur["last_error"] = reason
		dest := "pending"
		if attempts >= RecordMaxAttempts {
			dest = "failed"
		}
		cur["state"] = dest
		cur["status"] = dest
		return cur, false, cur, nil
	})
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return m, nil
}

func (k *KVRecordSink) Skip(ctx context.Context, id, reason string, lease ...string) (map[string]any, error) {
	res, err := k.rows.Change(ctx, k.recordKey(id), func(old any) (any, bool, any, error) {
		cur, _ := old.(map[string]any)
		if cur == nil {
			return nil, true, nil, errors.New("not_claimed", "record not found")
		}
		if len(lease) > 0 && lease[0] != "" && cur["state"] == "claimed" && cur["lease"] != lease[0] {
			return nil, true, nil, errors.New("stale_lease", "record lease mismatch")
		}
		cur["skipped"] = true
		cur["skipped_reason"] = reason
		cur["state"] = "done"
		cur["status"] = "done"
		return cur, false, cur, nil
	})
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return m, nil
}

func asInt(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	default:
		return 0, false
	}
}
