package state

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// KVRows abstracts CAS key-value operations over either in-memory buckets or JetStream KV.
type KVRows interface {
	Value(ctx context.Context, key string) (any, error)
	Set(ctx context.Context, key string, val any) error
	Delete(ctx context.Context, key string) error
	Once(ctx context.Context, key string, val any) (bool, error)
	Change(ctx context.Context, key string, fn func(old any) (next any, keep bool, result any, err error)) (any, error)
	List(ctx context.Context, prefix string) ([]string, error)
	Leased(ctx context.Context, key string, fn func() (any, error)) (any, error)
}

const kvFetchConcurrency = 16

// DispositionLookup reads the handled marker or deferred flag for a row in
// an immutable inbox batch. The caller still owns filtering and admission.
type DispositionLookup[T string | bool] func(index int) (T, error)

// PrefetchDispositions overlaps independent KV reads on the same connection.
// Return errors at their original row so a failed read cannot be mistaken for
// an unhandled message. Other stores retain sequential, on-demand reads.
func PrefetchDispositions[T string | bool](ctx context.Context, store Store, count int, read DispositionLookup[T]) DispositionLookup[T] {
	if _, ok := store.(*KVState); !ok || count < 2 {
		return read
	}
	type result struct {
		value T
		err   error
	}
	results := make([]result, count)
	workers := min(count, kvFetchConcurrency)
	var wg sync.WaitGroup
	for start := range workers {
		wg.Go(func() {
			for i := start; i < count && ctx.Err() == nil; i += workers {
				results[i].value, results[i].err = read(i)
			}
		})
	}
	wg.Wait()
	return func(i int) (T, error) {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		return results[i].value, results[i].err
	}
}

// FetchKVValues reads multiple keys from KVRows using bounded concurrency over
// the shared connection so remote NATS JetStream scans avoid N sequential WAN RTTs
// without requiring consumer creation grants.
func FetchKVValues(ctx context.Context, rows KVRows, keys []string) map[string]any {
	out := make(map[string]any, len(keys))
	if len(keys) == 0 || rows == nil {
		return out
	}
	if len(keys) == 1 {
		if v, err := rows.Value(ctx, keys[0]); err == nil && v != nil {
			out[keys[0]] = v
		}
		return out
	}
	workers := kvFetchConcurrency
	if len(keys) < workers {
		workers = len(keys)
	}
	jobs := make(chan string, len(keys))
	for _, k := range keys {
		jobs <- k
	}
	close(jobs)

	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for k := range jobs {
				if ctx.Err() != nil {
					return
				}
				if v, err := rows.Value(ctx, k); err == nil && v != nil {
					mu.Lock()
					out[k] = v
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return out
}

type memKVItem struct {
	raw []byte
	rev uint64
}

// MemoryKVRows implements KVRows with CAS revision checks for fast deterministic testing.
type MemoryKVRows struct {
	mu    sync.Mutex
	items map[string]memKVItem
	seq   uint64
}

// NewMemoryKVRows constructs an in-memory KVRows instance.
func NewMemoryKVRows() *MemoryKVRows {
	return &MemoryKVRows{items: make(map[string]memKVItem)}
}

func (m *MemoryKVRows) Value(_ context.Context, key string) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[key]
	if !ok {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(it.raw, &v); err != nil {
		return nil, err
	}
	return v, nil
}

func (m *MemoryKVRows) Set(_ context.Context, key string, val any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	m.items[key] = memKVItem{raw: raw, rev: m.seq}
	return nil
}

func (m *MemoryKVRows) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.items, key)
	m.mu.Unlock()
	return nil
}

func (m *MemoryKVRows) Once(_ context.Context, key string, val any) (bool, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.items[key]; exists {
		return false, nil
	}
	m.seq++
	m.items[key] = memKVItem{raw: raw, rev: m.seq}
	return true, nil
}

func (m *MemoryKVRows) Change(_ context.Context, key string, fn func(old any) (next any, keep bool, result any, err error)) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var oldVal any
	if it, ok := m.items[key]; ok {
		_ = json.Unmarshal(it.raw, &oldVal)
	}
	nextVal, keep, result, err := fn(oldVal)
	if err != nil {
		return nil, err
	}
	if keep {
		return result, nil
	}
	raw, err := json.Marshal(nextVal)
	if err != nil {
		return nil, err
	}
	m.seq++
	m.items[key] = memKVItem{raw: raw, rev: m.seq}
	return result, nil
}

func (m *MemoryKVRows) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.items {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (m *MemoryKVRows) Leased(ctx context.Context, key string, fn func() (any, error)) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn()
}

// NatsKVRows implements KVRows backed by a real JetStream KeyValue bucket + restricted-ACL STREAM.INFO listing.
type NatsKVRows struct {
	js     *natsutil.JSClient
	bucket string
	kv     nats.KeyValue
	mu     sync.Mutex
}

// NewNatsKVRows constructs a JetStream-backed KVRows handle.
func NewNatsKVRows(js *natsutil.JSClient, bucket string, create bool) (*NatsKVRows, error) {
	kv, err := js.KV(bucket, create)
	if err != nil {
		return nil, err
	}
	return &NatsKVRows{js: js, bucket: bucket, kv: kv}, nil
}

func (n *NatsKVRows) Value(_ context.Context, key string) (any, error) {
	ent, err := n.kv.Get(key)
	if err != nil {
		if err == nats.ErrKeyNotFound {
			return nil, nil
		}
		return nil, err
	}
	var v any
	if err := json.Unmarshal(ent.Value(), &v); err != nil {
		return nil, err
	}
	return v, nil
}

func (n *NatsKVRows) Set(_ context.Context, key string, val any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = n.kv.Put(key, raw)
	return err
}

func (n *NatsKVRows) Delete(_ context.Context, key string) error {
	err := n.kv.Delete(key)
	if err == nats.ErrKeyNotFound {
		return nil
	}
	return err
}

func (n *NatsKVRows) Once(_ context.Context, key string, val any) (bool, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return false, err
	}
	_, err = n.kv.Create(key, raw)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "key exists") || strings.Contains(strings.ToLower(err.Error()), "wrong last sequence") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (n *NatsKVRows) Change(_ context.Context, key string, fn func(old any) (next any, keep bool, result any, err error)) (any, error) {
	for attempt := 0; attempt < 16; attempt++ {
		var oldVal any
		var rev uint64
		ent, err := n.kv.Get(key)
		if err != nil && err != nats.ErrKeyNotFound {
			return nil, err
		}
		if err == nil && ent != nil {
			rev = ent.Revision()
			_ = json.Unmarshal(ent.Value(), &oldVal)
		}
		nextVal, keep, result, fnErr := fn(oldVal)
		if fnErr != nil {
			return nil, fnErr
		}
		if keep {
			return result, nil
		}
		raw, err := json.Marshal(nextVal)
		if err != nil {
			return nil, err
		}
		if rev == 0 {
			if _, err = n.kv.Create(key, raw); err == nil {
				return result, nil
			}
		} else {
			if _, err = n.kv.Update(key, raw, rev); err == nil {
				return result, nil
			}
		}
	}
	return nil, errors.New("conflict", "KV CAS retries exhausted for key "+key)
}

func (n *NatsKVRows) List(ctx context.Context, prefix string) ([]string, error) {
	return n.js.ListKVKeys(ctx, n.bucket, prefix)
}

func (n *NatsKVRows) Leased(ctx context.Context, key string, fn func() (any, error)) (any, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn()
}

// KVState stores mailbox floors, deduplications, rooms, and outboxes in JetStream KV buckets,
// scoped strictly to `ownerAgent` (`mailbox_identity` enforcement).
type KVState struct {
	rows       KVRows
	ownerAgent string
	localSec   Store // local-only security fallback for pending enrollments
	now        func() time.Time
	mu         sync.Mutex
}

// NewKVState wraps KVRows for a specific agent mailbox owner.
func NewKVState(rows KVRows, ownerAgent string, localSecurityFallback Store, nowFn ...func() time.Time) *KVState {
	fn := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		fn = nowFn[0]
	}
	return &KVState{
		rows:       rows,
		ownerAgent: ownerAgent,
		localSec:   localSecurityFallback,
		now:        fn,
	}
}

func (k *KVState) checkAgent(agent string) error {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return err
	}
	if k.ownerAgent != "" && agent != k.ownerAgent {
		return errors.New("mailbox_identity", fmt.Sprintf("mailbox is bound to %q, cannot act as %q", k.ownerAgent, agent))
	}
	return nil
}

func (k *KVState) Floor(ctx context.Context, agent, adapter string) (string, error) {
	if err := k.checkAgent(agent); err != nil {
		return "", err
	}
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return "", err
	}
	v, err := k.rows.Value(ctx, "floors."+adapter)
	if err != nil || v == nil {
		return "", err
	}
	if m, ok := v.(map[string]any); ok {
		if ep, _ := m["epoch"].(float64); int(ep) == FloorEpoch {
			s, _ := m["cursor"].(string)
			return s, nil
		}
		return "", nil
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	return "", nil
}

func (k *KVState) SetFloor(ctx context.Context, agent, adapter, cursor string) error {
	if err := k.checkAgent(agent); err != nil {
		return err
	}
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return err
	}
	return k.rows.Set(ctx, "floors."+adapter, map[string]any{
		"cursor": cursor,
		"epoch":  FloorEpoch,
	})
}

func (k *KVState) AdvanceFloor(ctx context.Context, agent, adapter, _ string, next string) error {
	if err := k.checkAgent(agent); err != nil {
		return err
	}
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return err
	}
	_, err := k.rows.Change(ctx, "floors."+adapter, func(old any) (any, bool, any, error) {
		var cur string
		if m, ok := old.(map[string]any); ok {
			if ep, _ := m["epoch"].(float64); int(ep) == FloorEpoch {
				cur, _ = m["cursor"].(string)
			}
		}
		if cur != "" && compareCursors(cur, next) >= 0 {
			return nil, true, cur, nil
		}
		return map[string]any{"cursor": next, "epoch": FloorEpoch}, false, next, nil
	})
	return err
}

func (k *KVState) Rejection(ctx context.Context, agent, adapter, cursor string, reason ...any) (any, error) {
	if err := k.checkAgent(agent); err != nil {
		return nil, err
	}
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return nil, err
	}
	key := "reject." + adapter + "." + crypto.SHA256Hex([]byte(cursor))
	if len(reason) > 0 && reason[0] != nil {
		return k.rows.Change(ctx, key, func(old any) (any, bool, any, error) {
			if old != nil {
				return nil, true, old, nil
			}
			return reason[0], false, reason[0], nil
		})
	}
	v, err := k.rows.Value(ctx, key)
	if v == legacyAttentionRejection {
		return nil, err
	}
	return v, err
}

func (k *KVState) HandledHow(ctx context.Context, agent, id string) (string, error) {
	if err := k.checkAgent(agent); err != nil {
		return "", err
	}
	v, err := k.rows.Value(ctx, "handled."+id)
	if err != nil || v == nil {
		return "", err
	}
	s, _ := v.(string)
	if s == legacyAttentionHandled {
		return "", nil
	}
	return s, nil
}

func (k *KVState) IsHandled(ctx context.Context, agent, id string) (bool, error) {
	how, err := k.HandledHow(ctx, agent, id)
	return how != "", err
}

func (k *KVState) MarkHandled(ctx context.Context, agent, id, how string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	if how == "" {
		how = "ack"
	}
	key := "handled." + id
	if created, err := k.rows.Once(ctx, key, how); err != nil || created {
		return created, err
	}
	// Only a legacy attention rejection can be replaced. CAS preserves any
	// concurrent acknowledgement or rejection from a verified reader.
	updated, err := k.rows.Change(ctx, key, func(old any) (any, bool, any, error) {
		if old != legacyAttentionHandled {
			return nil, true, false, nil
		}
		return how, false, true, nil
	})
	return updated == true, err
}

func (k *KVState) IsDeferred(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	v, err := k.rows.Value(ctx, "deferred."+id)
	return v != nil, err
}

func (k *KVState) MarkDeferred(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	return k.rows.Once(ctx, "deferred."+id, true)
}

func (k *KVState) IsAnnounced(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	v, err := k.rows.Value(ctx, "announced."+id)
	return v != nil, err
}

func (k *KVState) MarkAnnounced(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	return k.rows.Once(ctx, "announced."+id, true)
}

func (k *KVState) ClaimAnnouncements(ctx context.Context, agent string, fn func() (any, error)) (any, error) {
	if err := k.checkAgent(agent); err != nil {
		return nil, err
	}
	return k.rows.Leased(ctx, "locks.announcements", fn)
}

func (k *KVState) IsTimedOut(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	v, err := k.rows.Value(ctx, "timeouts."+id)
	return v != nil, err
}

func (k *KVState) MarkTimedOut(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	return k.rows.Once(ctx, "timeouts."+id, true)
}

func (k *KVState) IsReceipted(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	v, err := k.rows.Value(ctx, "receipts."+id)
	return v != nil, err
}

func (k *KVState) MarkReceipted(ctx context.Context, agent, id string) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	return k.rows.Once(ctx, "receipts."+id, true)
}

func (k *KVState) Once(ctx context.Context, key string) (bool, error) {
	return k.rows.Once(ctx, "notices."+crypto.SHA256Hex([]byte(key)), true)
}

func (k *KVState) QueueAck(ctx context.Context, agent, id string, record map[string]any) (bool, error) {
	if err := k.checkAgent(agent); err != nil {
		return false, err
	}
	return k.rows.Once(ctx, "acks."+id, record)
}

func (k *KVState) PendingAcks(ctx context.Context, agent string) ([]map[string]any, error) {
	if err := k.checkAgent(agent); err != nil {
		return nil, err
	}
	keys, err := k.rows.List(ctx, "acks.")
	if err != nil {
		return nil, err
	}
	vals := FetchKVValues(ctx, k.rows, keys)
	out := make([]map[string]any, 0, len(vals))
	for _, key := range keys {
		if m, ok := vals[key].(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (k *KVState) RemoveAck(ctx context.Context, agent, id string) error {
	if err := k.checkAgent(agent); err != nil {
		return err
	}
	return k.rows.Delete(ctx, "acks."+id)
}

func (k *KVState) IsPaused(ctx context.Context, adapter string) (bool, error) {
	keys := []string{"pause.all"}
	if adapter != "" && adapter != "ALL" {
		keys = append(keys, "pause."+adapter)
	}
	// Read both switches together on every call. A failed read must block
	// delivery even for consumers that only inspect the pause flag.
	read := PrefetchDispositions(ctx, k, len(keys), func(i int) (bool, error) {
		value, err := k.rows.Value(ctx, keys[i])
		return value != nil, err
	})
	paused := false
	for i := range keys {
		set, err := read(i)
		if err != nil {
			return true, err
		}
		paused = paused || set
	}
	return paused, nil
}

func (k *KVState) SetPaused(ctx context.Context, adapter string, paused bool, reason ...string) error {
	key := "pause.all"
	if adapter != "" && adapter != "ALL" {
		key = "pause." + adapter
	}
	if !paused {
		return k.rows.Delete(ctx, key)
	}
	nowISO := k.now().UTC().Format("2006-01-02T15:04:05.000Z")
	var r, by string
	if len(reason) > 0 {
		r = reason[0]
	}
	if len(reason) > 1 {
		by = reason[1]
	}
	return k.rows.Set(ctx, key, EncodePauseRecord(nowISO, r, by))
}

func (k *KVState) PausedList(ctx context.Context) (map[string]string, error) {
	keys, err := k.rows.List(ctx, "pause.")
	if err != nil {
		return nil, err
	}
	vals := FetchKVValues(ctx, k.rows, keys)
	out := make(map[string]string, len(vals))
	for _, key := range keys {
		name := strings.TrimPrefix(key, "pause.")
		if name == "all" {
			name = "ALL"
		}
		out[name] = fmt.Sprint(vals[key])
	}
	return out, nil
}

func (k *KVState) GetRoom(ctx context.Context, name string) (map[string]any, error) {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return nil, err
	}
	v, err := k.rows.Value(ctx, "rooms."+name)
	if err != nil || v == nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	return m, nil
}

func (k *KVState) PutRoom(ctx context.Context, room map[string]any) error {
	name, _ := room["name"].(string)
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return err
	}
	return k.rows.Set(ctx, "rooms."+name, room)
}

func (k *KVState) MergeRoom(ctx context.Context, name string, patch map[string]any) (map[string]any, error) {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return nil, err
	}
	res, err := k.rows.Change(ctx, "rooms."+name, func(old any) (any, bool, any, error) {
		cur, _ := old.(map[string]any)
		if cur == nil {
			cur = map[string]any{"name": name, "refs": []any{}, "adapters": map[string]any{}}
		}
		merged := canonical.DeepMerge(cur, patch).(map[string]any)
		merged["name"] = name
		return merged, false, merged, nil
	})
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return m, nil
}

func (k *KVState) DeleteRoom(ctx context.Context, name string) error {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return err
	}
	return k.rows.Delete(ctx, "rooms."+name)
}

func (k *KVState) ListRooms(ctx context.Context, stateFilter ...string) ([]map[string]any, error) {
	keys, err := k.rows.List(ctx, "rooms.")
	if err != nil {
		return nil, err
	}
	want := ""
	if len(stateFilter) > 0 {
		want = stateFilter[0]
	}
	vals := FetchKVValues(ctx, k.rows, keys)
	var out []map[string]any
	for _, key := range keys {
		if m, ok := vals[key].(map[string]any); ok {
			if want == "" || m["state"] == want {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func (k *KVState) TouchRoom(ctx context.Context, name string, isoTS ...string) error {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return err
	}
	ts := k.now().UTC().Format("2006-01-02T15:04:05.000Z")
	if len(isoTS) > 0 && isoTS[0] != "" {
		ts = isoTS[0]
	}
	return k.rows.Set(ctx, "activity."+name, ts)
}

func (k *KVState) LastActivity(ctx context.Context, name string) (string, error) {
	v, err := k.rows.Value(ctx, "activity."+name)
	if err != nil || v == nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

func (k *KVState) HasEnrollPending(ctx context.Context, agent string) (bool, error) {
	if k.localSec != nil {
		return k.localSec.HasEnrollPending(ctx, agent)
	}
	return false, nil
}

func (k *KVState) SetEnrollPending(ctx context.Context, agent string, pending bool) error {
	if k.localSec != nil {
		return k.localSec.SetEnrollPending(ctx, agent, pending)
	}
	return nil
}

func (k *KVState) Outbox(agent string) OutboxStore {
	return &KVOutbox{kv: k, agent: agent}
}

func (k *KVState) Health(_ context.Context) (map[string]any, error) {
	return map[string]any{"ok": true, "type": "nats-kv", "agent": k.ownerAgent}, nil
}

func (k *KVState) Close() error { return nil }

// KVOutbox persists idempotent submission journals in JetStream KV.
type KVOutbox struct {
	kv    *KVState
	agent string
}

func (o *KVOutbox) keyFor(subKey string) (string, error) {
	if err := validateSafeSegment("submission ID", subKey, SafeKeyRe); err != nil {
		return "", errors.New("bad_submission", "submission ID must be a valid 1-128 character ID")
	}
	return "submissions." + crypto.SHA256Hex([]byte(subKey)), nil
}

func (o *KVOutbox) Get(ctx context.Context, key string) (map[string]any, error) {
	kvKey, err := o.keyFor(key)
	if err != nil {
		return nil, err
	}
	v, err := o.kv.rows.Value(ctx, kvKey)
	if err != nil || v == nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	return m, nil
}

func (o *KVOutbox) List(ctx context.Context) ([]map[string]any, error) {
	keys, err := o.kv.rows.List(ctx, "submissions.")
	if err != nil {
		return nil, err
	}
	vals := FetchKVValues(ctx, o.kv.rows, keys)
	var out []map[string]any
	for _, k := range keys {
		if m, ok := vals[k].(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (o *KVOutbox) Submit(ctx context.Context, key string, input any, envelope map[string]any, routes []string, sendFn func(route string, rec map[string]any) (map[string]any, error)) (map[string]any, error) {
	if err := o.kv.checkAgent(o.agent); err != nil {
		return nil, err
	}
	kvKey, err := o.keyFor(key)
	if err != nil {
		return nil, err
	}
	canonIn, err := canonical.Bytes(input, false)
	if err != nil {
		return nil, err
	}
	sig := crypto.SHA256Hex(canonIn)

	journal := submissionJournal{rows: o.kv.rows, key: kvKey}
	claimAny, err := journal.change(ctx, func(old any) (any, bool, any, error) {
		if oldMap, ok := old.(map[string]any); ok && oldMap != nil {
			if oldSig, _ := oldMap["signature"].(string); oldSig != sig {
				return nil, true, nil, errors.New("submission_conflict", "this submission ID already identifies a different message")
			}
			return nil, true, oldMap, nil
		}
		routeAny := make([]any, len(routes))
		for i, r := range routes {
			routeAny[i] = r
		}
		fresh := map[string]any{
			"key":          key,
			"signature":    sig,
			"input":        input,
			"envelope":     envelope,
			"routes":       routeAny,
			"destinations": map[string]any{},
		}
		return fresh, false, fresh, nil
	})
	if err != nil {
		return nil, err
	}
	rec := claimAny.(map[string]any)
	dests, _ := rec["destinations"].(map[string]any)
	if dests == nil {
		dests = map[string]any{}
	}

	for _, r := range routes {
		if d, ok := dests[r].(map[string]any); ok {
			if okVal, _ := d["ok"].(bool); okVal {
				continue
			}
		}
		if sendFn != nil {
			res, sendErr := sendFn(r, rec)
			var routeRes map[string]any
			if sendErr != nil {
				routeRes = map[string]any{"ok": false, "error": sendErr.Error()}
			} else if res != nil {
				routeRes = res
			} else {
				routeRes = map[string]any{"ok": true}
			}
			updated, updateErr := journal.change(ctx, func(old any) (any, bool, any, error) {
				cur, _ := old.(map[string]any)
				if current, _ := cur["signature"].(string); current != sig {
					return nil, true, nil, errors.New("submission_conflict", "the outbox claim changed before receipt confirmation")
				}
				d, _ := cur["destinations"].(map[string]any)
				if d == nil {
					d = map[string]any{}
				}
				if previous, ok := d[r].(map[string]any); ok && previous["ok"] == true {
					// A failed retry cannot revoke a receipt already confirmed by a peer.
					return nil, true, cur, nil
				}
				d[r] = routeRes
				cur["destinations"] = d
				return cur, false, cur, nil
			})
			if updateErr != nil {
				return rec, updateErr
			}
			if um, ok := updated.(map[string]any); ok {
				rec = um
			}
			if sendErr != nil {
				return rec, sendErr
			}
		}
	}
	return rec, nil
}
