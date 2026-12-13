package reactions

import (
	"context"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

const (
	casMaxAttempts = 12
)

// ReactionStore abstracts durable reaction storage across NATS JetStream KV (`ABREACT_<ns>`),
// local filesystem (`<root>/state/reactions/`), and in-memory test backends.
type ReactionStore interface {
	Backend() string
	Bucket() string
	Add(ctx context.Context, in MutateInput) (*MutateResult, error)
	Remove(ctx context.Context, in MutateInput) (*MutateResult, error)
	Get(ctx context.Context, targetID string) (*ReactionSummary, error)
	List(ctx context.Context, filter ListFilter) ([]ReactionSummary, error)
	Close() error
}

func validateTargetID(targetID string) (string, error) {
	id := strings.TrimSpace(targetID)
	if id == "" || !envelope.IDRe.MatchString(id) {
		return "", buserr.New("invalid_id", fmt.Sprintf("invalid target message id %q", targetID))
	}
	return id, nil
}

// targetKey maps an envelope ID (`[A-Za-z0-9_.:-]+`) to a NATS KV / filesystem-safe key.
// Standard UUIDs and slug IDs pass through unchanged; IDs containing `:` are hex-prefixed.
func targetKey(targetID string) string {
	if !strings.ContainsRune(targetID, ':') && !strings.HasPrefix(targetID, "hx_") {
		return targetID
	}
	return "hx_" + hex.EncodeToString([]byte(targetID))
}

func applyAdd(rec *TargetRecord, in MutateInput, canon, glyph, at string) (bool, error) {
	if rec.Room == "" && in.Room != "" {
		rec.Room = in.Room
	}
	if rec.Thread == "" && in.Thread != "" {
		rec.Thread = in.Thread
	}
	for _, existing := range rec.Entries {
		if existing.Emoji == canon && existing.Actor == in.Actor {
			return false, nil
		}
	}
	if len(rec.Entries) >= MaxReactionsPerMsg {
		return false, buserr.New("reaction_limit", fmt.Sprintf("message %s reached maximum reaction limit (%d)", rec.TargetID, MaxReactionsPerMsg))
	}
	kind := in.ActorKind
	if kind == "" {
		kind = "agent"
	}
	rec.Entries = append(rec.Entries, ReactionEntry{
		Emoji:     canon,
		Unicode:   glyph,
		Actor:     in.Actor,
		ActorKind: kind,
		Operator:  in.Operator,
		At:        at,
	})
	rec.UpdatedAt = at
	return true, nil
}

func applyRemove(rec *TargetRecord, canon, actor, at string) bool {
	if rec == nil || len(rec.Entries) == 0 {
		return false
	}
	next := make([]ReactionEntry, 0, len(rec.Entries))
	removed := false
	for _, existing := range rec.Entries {
		if existing.Emoji == canon && existing.Actor == actor {
			removed = true
			continue
		}
		next = append(next, existing)
	}
	if !removed {
		return false
	}
	rec.Entries = next
	rec.UpdatedAt = at
	return true
}

func matchesListFilter(rec *TargetRecord, filter ListFilter) bool {
	if rec == nil || len(rec.Entries) == 0 {
		return false
	}
	if filter.TargetID != "" && rec.TargetID != filter.TargetID {
		return false
	}
	if len(filter.TargetIDs) > 0 && !slices.Contains(filter.TargetIDs, rec.TargetID) {
		return false
	}
	if filter.Room != "" && rec.Room != filter.Room {
		return false
	}
	if filter.Actor != "" {
		found := false
		for _, e := range rec.Entries {
			if e.Actor == filter.Actor {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func sortSummaries(items []ReactionSummary, limit int) []ReactionSummary {
	sort.Slice(items, func(i, j int) bool {
		return items[i].TargetID < items[j].TargetID
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items
}

func isNatsBucketNotFound(err error) bool {
	if err == nil {
		return false
	}
	return stderrors.Is(err, nats.ErrBucketNotFound) ||
		stderrors.Is(err, nats.ErrStreamNotFound) ||
		strings.Contains(strings.ToLower(err.Error()), "bucket not found") ||
		strings.Contains(strings.ToLower(err.Error()), "stream not found")
}

func isNatsCASConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return stderrors.Is(err, nats.ErrKeyExists) ||
		strings.Contains(msg, "wrong last sequence") ||
		strings.Contains(msg, "key exists") ||
		strings.Contains(msg, "10071")
}

// NatsReactionStore persists per-envelope reactions in JetStream KV (`ABREACT_<ns>`)
// with optimistic CAS retries so concurrent peer reactions never clobber one another.
type NatsReactionStore struct {
	js         *natsutil.JSClient
	ownsClient bool
	bucket     string
}

// NewNatsReactionStoreWithClient wraps a pooled JSClient for namespace reactions.
func NewNatsReactionStoreWithClient(js *natsutil.JSClient, namespace string) (*NatsReactionStore, error) {
	bucket, err := natsutil.ReactionBucket(namespace)
	if err != nil {
		return nil, err
	}
	return &NatsReactionStore{
		js:         js,
		ownsClient: false,
		bucket:     bucket,
	}, nil
}

func (s *NatsReactionStore) Backend() string { return "nats-jetstream" }
func (s *NatsReactionStore) Bucket() string  { return s.bucket }
func (s *NatsReactionStore) Close() error {
	if s.ownsClient && s.js != nil {
		s.js.Close()
		s.js = nil
	}
	return nil
}

func (s *NatsReactionStore) mutate(ctx context.Context, in MutateInput, add bool) (*MutateResult, error) {
	targetID, err := validateTargetID(in.TargetID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Actor) == "" {
		return nil, buserr.New("bad_identity", "reaction actor is required")
	}
	canon, glyph, err := NormalizeEmoji(in.Emoji)
	if err != nil {
		return nil, err
	}
	at := in.At
	if at == "" {
		at = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}

	kv, err := s.js.KV(s.bucket, add)
	if err != nil {
		if !add && isNatsBucketNotFound(err) {
			return &MutateResult{
				TargetID: targetID,
				Room:     in.Room,
				Thread:   in.Thread,
				Emoji:    canon,
				Unicode:  glyph,
				Actor:    in.Actor,
				Changed:  false,
				Summary:  ReactionSummary{TargetID: targetID, Room: in.Room, Thread: in.Thread, Groups: []ReactionGroup{}},
			}, nil
		}
		return nil, err
	}
	key := targetKey(targetID)

	for attempt := 0; attempt < casMaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ent, getErr := kv.Get(key)
		var rec TargetRecord
		exists := false
		var rev uint64
		if getErr == nil && ent != nil {
			exists = true
			rev = ent.Revision()
			if err := json.Unmarshal(ent.Value(), &rec); err != nil {
				rec = TargetRecord{SchemaVersion: 1, TargetID: targetID, Entries: []ReactionEntry{}}
			}
			if rec.TargetID == "" {
				rec.TargetID = targetID
			}
		} else if !stderrors.Is(getErr, nats.ErrKeyNotFound) {
			return nil, buserr.Wrap("network", "read reaction record", getErr)
		} else {
			rec = TargetRecord{
				SchemaVersion: 1,
				TargetID:      targetID,
				Room:          in.Room,
				Thread:        in.Thread,
				Entries:       []ReactionEntry{},
			}
		}

		var changed bool
		if add {
			changed, err = applyAdd(&rec, in, canon, glyph, at)
			if err != nil {
				return nil, err
			}
		} else {
			changed = applyRemove(&rec, canon, in.Actor, at)
		}
		if !changed {
			return &MutateResult{
				TargetID: targetID,
				Room:     rec.Room,
				Thread:   rec.Thread,
				Emoji:    canon,
				Unicode:  glyph,
				Actor:    in.Actor,
				Changed:  false,
				Summary:  Summarize(&rec),
			}, nil
		}

		raw, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		if exists {
			_, err = kv.Update(key, raw, rev)
		} else {
			_, err = kv.Create(key, raw)
		}
		if err == nil {
			return &MutateResult{
				TargetID: targetID,
				Room:     rec.Room,
				Thread:   rec.Thread,
				Emoji:    canon,
				Unicode:  glyph,
				Actor:    in.Actor,
				Changed:  true,
				Summary:  Summarize(&rec),
			}, nil
		}
		if !isNatsCASConflict(err) {
			return nil, buserr.Wrap("network", "write reaction record", err)
		}
	}
	return nil, buserr.New("conflict", "concurrent reaction update conflict after retries")
}

func (s *NatsReactionStore) Add(ctx context.Context, in MutateInput) (*MutateResult, error) {
	return s.mutate(ctx, in, true)
}

func (s *NatsReactionStore) Remove(ctx context.Context, in MutateInput) (*MutateResult, error) {
	return s.mutate(ctx, in, false)
}

func (s *NatsReactionStore) Get(_ context.Context, targetID string) (*ReactionSummary, error) {
	id, err := validateTargetID(targetID)
	if err != nil {
		return nil, err
	}
	kv, err := s.js.KV(s.bucket, false)
	if err != nil {
		if isNatsBucketNotFound(err) {
			return &ReactionSummary{TargetID: id, Groups: []ReactionGroup{}}, nil
		}
		return nil, err
	}
	ent, err := kv.Get(targetKey(id))
	if err != nil {
		if stderrors.Is(err, nats.ErrKeyNotFound) {
			return &ReactionSummary{TargetID: id, Groups: []ReactionGroup{}}, nil
		}
		return nil, buserr.Wrap("network", "read reaction record", err)
	}
	var rec TargetRecord
	if err := json.Unmarshal(ent.Value(), &rec); err != nil {
		return nil, buserr.Wrap("bad_state", "decode reaction record", err)
	}
	sum := Summarize(&rec)
	return &sum, nil
}

func (s *NatsReactionStore) List(ctx context.Context, filter ListFilter) ([]ReactionSummary, error) {
	if filter.TargetID != "" {
		sum, err := s.Get(ctx, filter.TargetID)
		if err != nil {
			return nil, err
		}
		if sum.Total == 0 {
			return []ReactionSummary{}, nil
		}
		return []ReactionSummary{*sum}, nil
	}
	kv, err := s.js.KV(s.bucket, false)
	if err != nil {
		if isNatsBucketNotFound(err) {
			return []ReactionSummary{}, nil
		}
		return nil, err
	}
	keys, err := s.js.ListKVKeys(ctx, s.bucket, "")
	if err != nil {
		if stderrors.Is(err, nats.ErrNoKeysFound) {
			return []ReactionSummary{}, nil
		}
		return nil, buserr.Wrap("network", "list reaction keys", err)
	}
	out := make([]ReactionSummary, 0, len(keys))
	for _, k := range keys {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ent, gErr := kv.Get(k)
		if gErr != nil || ent == nil {
			continue
		}
		var rec TargetRecord
		if json.Unmarshal(ent.Value(), &rec) != nil {
			continue
		}
		if !matchesListFilter(&rec, filter) {
			continue
		}
		out = append(out, Summarize(&rec))
	}
	return sortSummaries(out, filter.Limit), nil
}

// FileReactionStore persists reactions as atomic JSON files under `<stateDir>/reactions/`
// for zero-daemon local/offline deployments.
type FileReactionStore struct {
	mu  sync.Mutex
	dir string
}

// NewFileReactionStore creates a local filesystem ReactionStore under `<stateDir>/reactions`.
func NewFileReactionStore(stateDir string) *FileReactionStore {
	return &FileReactionStore{
		dir: filepath.Join(stateDir, "reactions"),
	}
}

func (f *FileReactionStore) Backend() string { return "local-filesystem" }
func (f *FileReactionStore) Bucket() string  { return "" }
func (f *FileReactionStore) Close() error    { return nil }

func (f *FileReactionStore) pathFor(targetID string) string {
	return filepath.Join(f.dir, targetKey(targetID)+".json")
}

func (f *FileReactionStore) readLocked(targetID string) (*TargetRecord, error) {
	raw, err := os.ReadFile(f.pathFor(targetID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var rec TargetRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.TargetID == "" {
		rec.TargetID = targetID
	}
	return &rec, nil
}

func (f *FileReactionStore) writeLocked(rec *TargetRecord) error {
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	dst := f.pathFor(rec.TargetID)
	tmp := fmt.Sprintf("%s.tmp.%d", dst, time.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (f *FileReactionStore) mutate(in MutateInput, add bool) (*MutateResult, error) {
	targetID, err := validateTargetID(in.TargetID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Actor) == "" {
		return nil, buserr.New("bad_identity", "reaction actor is required")
	}
	canon, glyph, err := NormalizeEmoji(in.Emoji)
	if err != nil {
		return nil, err
	}
	at := in.At
	if at == "" {
		at = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readLocked(targetID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		rec = &TargetRecord{
			SchemaVersion: 1,
			TargetID:      targetID,
			Room:          in.Room,
			Thread:        in.Thread,
			Entries:       []ReactionEntry{},
		}
	}
	var changed bool
	if add {
		changed, err = applyAdd(rec, in, canon, glyph, at)
		if err != nil {
			return nil, err
		}
	} else {
		changed = applyRemove(rec, canon, in.Actor, at)
	}
	if changed {
		if err := f.writeLocked(rec); err != nil {
			return nil, err
		}
	}
	return &MutateResult{
		TargetID: targetID,
		Room:     rec.Room,
		Thread:   rec.Thread,
		Emoji:    canon,
		Unicode:  glyph,
		Actor:    in.Actor,
		Changed:  changed,
		Summary:  Summarize(rec),
	}, nil
}

func (f *FileReactionStore) Add(_ context.Context, in MutateInput) (*MutateResult, error) {
	return f.mutate(in, true)
}

func (f *FileReactionStore) Remove(_ context.Context, in MutateInput) (*MutateResult, error) {
	return f.mutate(in, false)
}

func (f *FileReactionStore) Get(_ context.Context, targetID string) (*ReactionSummary, error) {
	id, err := validateTargetID(targetID)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, err := f.readLocked(id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return &ReactionSummary{TargetID: id, Groups: []ReactionGroup{}}, nil
	}
	sum := Summarize(rec)
	return &sum, nil
}

func (f *FileReactionStore) List(_ context.Context, filter ListFilter) ([]ReactionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if filter.TargetID != "" {
		id, err := validateTargetID(filter.TargetID)
		if err != nil {
			return nil, err
		}
		rec, err := f.readLocked(id)
		if err != nil || rec == nil || len(rec.Entries) == 0 {
			return []ReactionSummary{}, err
		}
		return []ReactionSummary{Summarize(rec)}, nil
	}
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []ReactionSummary{}, nil
		}
		return nil, err
	}
	out := make([]ReactionSummary, 0, len(entries))
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(f.dir, de.Name()))
		if rErr != nil {
			continue
		}
		var rec TargetRecord
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if !matchesListFilter(&rec, filter) {
			continue
		}
		out = append(out, Summarize(&rec))
	}
	return sortSummaries(out, filter.Limit), nil
}

// MemoryReactionStore is a thread-safe in-memory ReactionStore for fast unit tests.
type MemoryReactionStore struct {
	mu   sync.Mutex
	docs map[string]*TargetRecord
}

func NewMemoryReactionStore() *MemoryReactionStore {
	return &MemoryReactionStore{docs: make(map[string]*TargetRecord)}
}

func (m *MemoryReactionStore) Backend() string { return "memory" }
func (m *MemoryReactionStore) Bucket() string  { return "" }
func (m *MemoryReactionStore) Close() error    { return nil }

func (m *MemoryReactionStore) Add(_ context.Context, in MutateInput) (*MutateResult, error) {
	return m.mutate(in, true)
}

func (m *MemoryReactionStore) Remove(_ context.Context, in MutateInput) (*MutateResult, error) {
	return m.mutate(in, false)
}

func (m *MemoryReactionStore) mutate(in MutateInput, add bool) (*MutateResult, error) {
	targetID, err := validateTargetID(in.TargetID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Actor) == "" {
		return nil, buserr.New("bad_identity", "reaction actor is required")
	}
	canon, glyph, err := NormalizeEmoji(in.Emoji)
	if err != nil {
		return nil, err
	}
	at := in.At
	if at == "" {
		at = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.docs[targetID]
	if rec == nil {
		rec = &TargetRecord{
			SchemaVersion: 1,
			TargetID:      targetID,
			Room:          in.Room,
			Thread:        in.Thread,
			Entries:       []ReactionEntry{},
		}
		m.docs[targetID] = rec
	}
	var changed bool
	if add {
		changed, err = applyAdd(rec, in, canon, glyph, at)
		if err != nil {
			return nil, err
		}
	} else {
		changed = applyRemove(rec, canon, in.Actor, at)
	}
	return &MutateResult{
		TargetID: targetID,
		Room:     rec.Room,
		Thread:   rec.Thread,
		Emoji:    canon,
		Unicode:  glyph,
		Actor:    in.Actor,
		Changed:  changed,
		Summary:  Summarize(rec),
	}, nil
}

func (m *MemoryReactionStore) Get(_ context.Context, targetID string) (*ReactionSummary, error) {
	id, err := validateTargetID(targetID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.docs[id]
	if rec == nil {
		return &ReactionSummary{TargetID: id, Groups: []ReactionGroup{}}, nil
	}
	sum := Summarize(rec)
	return &sum, nil
}

func (m *MemoryReactionStore) List(_ context.Context, filter ListFilter) ([]ReactionSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ReactionSummary, 0, len(m.docs))
	for _, rec := range m.docs {
		if matchesListFilter(rec, filter) {
			out = append(out, Summarize(rec))
		}
	}
	return sortSummaries(out, filter.Limit), nil
}
