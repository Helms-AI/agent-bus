package extensions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/state"
)

var (
	kvPrefixRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	kvBucketRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	dlqSeqIDRe  = regexp.MustCompile(`^seq-(\d+)$`)
)

func checkExtNameOrAll(name string) error {
	if name == "ALL" || envelope.AdapterNameRe.MatchString(name) {
		return nil
	}
	return buserr.New("bad_extension", fmt.Sprintf("bad extension name %q", name))
}

func checkExtName(name string) error {
	if !envelope.AdapterNameRe.MatchString(name) {
		return buserr.New("bad_extension", fmt.Sprintf("bad extension name %q", name))
	}
	return nil
}

// MemoryExtensionStore implements Store in memory for tests and embedded wiring.
type MemoryExtensionStore struct {
	mu          sync.RWMutex
	checkpoints map[string]Checkpoint
	paused      map[string]bool
	inboundSeen map[string]map[string]struct{}
	deadLetters map[string][]DeadLetterRecord
	now         func() time.Time
}

func NewMemoryExtensionStore(nowFn ...func() time.Time) *MemoryExtensionStore {
	fn := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		fn = nowFn[0]
	}
	return &MemoryExtensionStore{
		checkpoints: make(map[string]Checkpoint),
		paused:      make(map[string]bool),
		inboundSeen: make(map[string]map[string]struct{}),
		deadLetters: make(map[string][]DeadLetterRecord),
		now:         fn,
	}
}

func (m *MemoryExtensionStore) GetCheckpoint(_ context.Context, name string) (Checkpoint, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return Checkpoint{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp, ok := m.checkpoints[name]
	if !ok {
		return Checkpoint{Seq: 0, Cursors: map[string]string{}}, nil
	}
	out := Checkpoint{Seq: cp.Seq, Cursors: make(map[string]string, len(cp.Cursors)), UpdatedAt: cp.UpdatedAt}
	for k, v := range cp.Cursors {
		out.Cursors[k] = v
	}
	return out, nil
}

func (m *MemoryExtensionStore) SetCheckpoint(_ context.Context, name string, seq *uint64, cursors map[string]string) (Checkpoint, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return Checkpoint{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.checkpoints[name]
	if prev.Cursors == nil {
		prev.Cursors = make(map[string]string)
	}
	if seq != nil {
		prev.Seq = *seq
	}
	for k, v := range cursors {
		prev.Cursors[k] = v
	}
	ts := m.now().UTC().Format("2006-01-02T15:04:05.000Z")
	prev.UpdatedAt = &ts
	m.checkpoints[name] = prev
	out := Checkpoint{Seq: prev.Seq, Cursors: make(map[string]string, len(prev.Cursors)), UpdatedAt: prev.UpdatedAt}
	for k, v := range prev.Cursors {
		out.Cursors[k] = v
	}
	return out, nil
}

func (m *MemoryExtensionStore) IsPaused(_ context.Context, name string) (bool, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.paused["ALL"] || m.paused[name], nil
}

func (m *MemoryExtensionStore) SetPaused(_ context.Context, name string, paused bool) error {
	if err := checkExtNameOrAll(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if paused {
		m.paused[name] = true
	} else {
		delete(m.paused, name)
	}
	return nil
}

func (m *MemoryExtensionStore) HasInboundSeen(_ context.Context, name, id string) (bool, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	set := m.inboundSeen[name]
	if set == nil {
		return false, nil
	}
	_, ok := set[id]
	return ok, nil
}

func (m *MemoryExtensionStore) MarkInboundSeen(_ context.Context, name, id string) error {
	if err := checkExtNameOrAll(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inboundSeen[name] == nil {
		m.inboundSeen[name] = make(map[string]struct{})
	}
	m.inboundSeen[name][id] = struct{}{}
	return nil
}

func (m *MemoryExtensionStore) AddDeadLetter(_ context.Context, name string, rec DeadLetterRecord) (DeadLetterRecord, error) {
	if err := checkExtName(name); err != nil {
		return DeadLetterRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.deadLetters[name]
	idx := -1
	for i, existing := range list {
		if existing.ID == rec.ID {
			idx = i
			break
		}
	}
	if idx >= 0 {
		list[idx] = rec
	} else {
		list = append(list, rec)
	}
	m.deadLetters[name] = list
	return rec, nil
}

func (m *MemoryExtensionStore) ListDeadLetters(_ context.Context, name string, limit int) ([]DeadLetterRecord, error) {
	if err := checkExtName(name); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.deadLetters[name]
	if limit > 0 && len(src) > limit {
		src = src[:limit]
	}
	out := make([]DeadLetterRecord, len(src))
	copy(out, src)
	return out, nil
}

func (m *MemoryExtensionStore) RemoveDeadLetter(_ context.Context, name, idOrSeq string) (bool, error) {
	if err := checkExtName(name); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.deadLetters[name]
	out := make([]DeadLetterRecord, 0, len(list))
	removed := false
	for _, r := range list {
		if MatchesDeadLetterKey(r, idOrSeq) {
			removed = true
			continue
		}
		out = append(out, r)
	}
	m.deadLetters[name] = out
	return removed, nil
}

func (m *MemoryExtensionStore) ClearDeadLetters(_ context.Context, name string) (int, error) {
	if err := checkExtName(name); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.deadLetters[name])
	delete(m.deadLetters, name)
	return n, nil
}

func (m *MemoryExtensionStore) Health(context.Context) (map[string]any, error) {
	return map[string]any{"ok": true, "type": "memory"}, nil
}

func (m *MemoryExtensionStore) Close() error { return nil }

// FileExtensionStore persists extension state atomically under 0700/0600 POSIX files.
type FileExtensionStore struct {
	mu       sync.Mutex
	root     string
	readOnly bool
	now      func() time.Time
}

func NewFileExtensionStore(root string, readOnly bool, nowFn ...func() time.Time) *FileExtensionStore {
	fn := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		fn = nowFn[0]
	}
	return &FileExtensionStore{root: root, readOnly: readOnly, now: fn}
}

func (f *FileExtensionStore) writable() error {
	if f.readOnly {
		return buserr.New("read_only", "extension state storage is open for reading only")
	}
	return nil
}

func (f *FileExtensionStore) cpFile(name string) string {
	return filepath.Join(f.root, "checkpoints", name+".json")
}

func (f *FileExtensionStore) pauseFile(name string) string {
	return filepath.Join(f.root, "paused", name)
}

func (f *FileExtensionStore) seenFile(name, id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(f.root, "seen", name, hex.EncodeToString(sum[:])[:32])
}

func (f *FileExtensionStore) dlqFile(name string) string {
	return filepath.Join(f.root, "dlq", name+".json")
}

func (f *FileExtensionStore) writeAtomic(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", p, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (f *FileExtensionStore) readCheckpointLocked(name string) Checkpoint {
	b, err := os.ReadFile(f.cpFile(name))
	if err != nil {
		return Checkpoint{Seq: 0, Cursors: map[string]string{}}
	}
	var cp Checkpoint
	if json.Unmarshal(b, &cp) != nil {
		return Checkpoint{Seq: 0, Cursors: map[string]string{}}
	}
	if cp.Cursors == nil {
		cp.Cursors = map[string]string{}
	}
	return cp
}

func (f *FileExtensionStore) GetCheckpoint(_ context.Context, name string) (Checkpoint, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return Checkpoint{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readCheckpointLocked(name), nil
}

func (f *FileExtensionStore) SetCheckpoint(_ context.Context, name string, seq *uint64, cursors map[string]string) (Checkpoint, error) {
	if err := f.writable(); err != nil {
		return Checkpoint{}, err
	}
	if err := checkExtNameOrAll(name); err != nil {
		return Checkpoint{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.readCheckpointLocked(name)
	if seq != nil {
		cp.Seq = *seq
	}
	for k, v := range cursors {
		cp.Cursors[k] = v
	}
	ts := f.now().UTC().Format("2006-01-02T15:04:05.000Z")
	cp.UpdatedAt = &ts
	raw, _ := json.MarshalIndent(cp, "", "  ")
	raw = append(raw, '\n')
	if err := f.writeAtomic(f.cpFile(name), raw); err != nil {
		return Checkpoint{}, err
	}
	return cp, nil
}

func (f *FileExtensionStore) IsPaused(_ context.Context, name string) (bool, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return false, err
	}
	if _, err := os.Stat(f.pauseFile("ALL")); err == nil {
		return true, nil
	}
	_, err := os.Stat(f.pauseFile(name))
	return err == nil, nil
}

func (f *FileExtensionStore) SetPaused(_ context.Context, name string, paused bool) error {
	if err := f.writable(); err != nil {
		return err
	}
	if err := checkExtNameOrAll(name); err != nil {
		return err
	}
	p := f.pauseFile(name)
	if paused {
		return f.writeAtomic(p, []byte(f.now().UTC().Format(time.RFC3339Nano)+"\n"))
	}
	err := os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (f *FileExtensionStore) HasInboundSeen(_ context.Context, name, id string) (bool, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return false, err
	}
	_, err := os.Stat(f.seenFile(name, id))
	return err == nil, nil
}

func (f *FileExtensionStore) MarkInboundSeen(_ context.Context, name, id string) error {
	if err := f.writable(); err != nil {
		return err
	}
	if err := checkExtNameOrAll(name); err != nil {
		return err
	}
	p := f.seenFile(name, id)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	fd, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	_, _ = fd.WriteString(f.now().UTC().Format(time.RFC3339Nano) + "\n")
	return fd.Close()
}

func (f *FileExtensionStore) readDLQLocked(name string) []DeadLetterRecord {
	b, err := os.ReadFile(f.dlqFile(name))
	if err != nil {
		return nil
	}
	var list []DeadLetterRecord
	if json.Unmarshal(b, &list) != nil {
		return nil
	}
	return list
}

func (f *FileExtensionStore) writeDLQLocked(name string, list []DeadLetterRecord) error {
	raw, _ := json.MarshalIndent(list, "", "  ")
	raw = append(raw, '\n')
	return f.writeAtomic(f.dlqFile(name), raw)
}

func (f *FileExtensionStore) AddDeadLetter(_ context.Context, name string, rec DeadLetterRecord) (DeadLetterRecord, error) {
	if err := f.writable(); err != nil {
		return DeadLetterRecord{}, err
	}
	if err := checkExtName(name); err != nil {
		return DeadLetterRecord{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.readDLQLocked(name)
	idx := -1
	for i, existing := range list {
		if existing.ID == rec.ID {
			idx = i
			break
		}
	}
	if idx >= 0 {
		list[idx] = rec
	} else {
		list = append(list, rec)
	}
	if err := f.writeDLQLocked(name, list); err != nil {
		return DeadLetterRecord{}, err
	}
	return rec, nil
}

func (f *FileExtensionStore) ListDeadLetters(_ context.Context, name string, limit int) ([]DeadLetterRecord, error) {
	if err := checkExtName(name); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.readDLQLocked(name)
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (f *FileExtensionStore) RemoveDeadLetter(_ context.Context, name, idOrSeq string) (bool, error) {
	if err := f.writable(); err != nil {
		return false, err
	}
	if err := checkExtName(name); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.readDLQLocked(name)
	out := make([]DeadLetterRecord, 0, len(list))
	removed := false
	for _, r := range list {
		if MatchesDeadLetterKey(r, idOrSeq) {
			removed = true
			continue
		}
		out = append(out, r)
	}
	if !removed {
		return false, nil
	}
	return true, f.writeDLQLocked(name, out)
}

func (f *FileExtensionStore) ClearDeadLetters(_ context.Context, name string) (int, error) {
	if err := f.writable(); err != nil {
		return 0, err
	}
	if err := checkExtName(name); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.readDLQLocked(name)
	n := len(list)
	_ = os.Remove(f.dlqFile(name))
	return n, nil
}

func (f *FileExtensionStore) Health(context.Context) (map[string]any, error) {
	return map[string]any{"ok": true, "type": "file", "root": f.root}, nil
}

func (f *FileExtensionStore) Close() error { return nil }

// KVExtensionStore backs extension state on JetStream KeyValue buckets via state.KVRows.
type KVExtensionStore struct {
	bucket     string
	dlqBucket  string
	prefix     string
	readOnly   bool
	rows       state.KVRows
	dlqRows    state.KVRows
	ownsClient bool
	client     *natsutil.JSClient
	now        func() time.Time
}

// KVStoreOptions configures NewKVExtensionStore.
type KVStoreOptions struct {
	Client       *natsutil.JSClient
	ClientConfig natsutil.ClientConfig
	Env          map[string]string
	Bucket       string
	DLQBucket    string
	Prefix       string
	ReadOnly     bool
	Rows         state.KVRows
	DLQRows      state.KVRows
	Now          func() time.Time
}

// NewKVExtensionStore opens or connects a JetStream KV extension state store.
func NewKVExtensionStore(ctx context.Context, opts KVStoreOptions) (*KVExtensionStore, error) {
	bucket := opts.Bucket
	if bucket == "" {
		bucket = opts.ClientConfig.Bucket
	}
	if bucket == "" {
		bucket = "AGENT_BUS_EXTENSIONS"
	}
	if !kvBucketRe.MatchString(bucket) {
		return nil, buserr.New("bad_store", fmt.Sprintf("invalid KVExtensionStore bucket %q", bucket))
	}
	prefix := opts.Prefix
	if prefix == "" {
		prefix = "ext"
	}
	if !kvPrefixRe.MatchString(prefix) {
		return nil, buserr.New("bad_store", fmt.Sprintf("invalid KVExtensionStore prefix %q", prefix))
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	rows := opts.Rows
	var client *natsutil.JSClient
	owns := false
	if rows == nil {
		client = opts.Client
		if client == nil {
			opened, err := natsutil.OpenJetStream(ctx, opts.ClientConfig, opts.Env)
			if err != nil {
				return nil, err
			}
			client = opened
			owns = true
		}
		provision := opts.ClientConfig.Provision && !opts.ReadOnly
		kvRows, err := state.NewNatsKVRows(client, bucket, provision)
		if err != nil {
			if owns {
				client.Close()
			}
			return nil, err
		}
		rows = kvRows
	}
	dlqBucket := strings.TrimSpace(opts.DLQBucket)
	dlqRows := opts.DLQRows
	if dlqRows == nil && dlqBucket != "" && dlqBucket != bucket && client != nil {
		if !kvBucketRe.MatchString(dlqBucket) {
			if owns {
				client.Close()
			}
			return nil, buserr.New("bad_store", fmt.Sprintf("invalid KVExtensionStore dlq bucket %q", dlqBucket))
		}
		provision := opts.ClientConfig.Provision && !opts.ReadOnly
		dr, dErr := state.NewNatsKVRows(client, dlqBucket, provision)
		if dErr != nil {
			if owns {
				client.Close()
			}
			return nil, dErr
		}
		dlqRows = dr
	}
	if dlqRows == nil {
		dlqRows = rows
		if dlqBucket == "" {
			dlqBucket = bucket
		}
	}
	return &KVExtensionStore{
		bucket:     bucket,
		dlqBucket:  dlqBucket,
		prefix:     prefix,
		readOnly:   opts.ReadOnly,
		rows:       rows,
		dlqRows:    dlqRows,
		ownsClient: owns,
		client:     client,
		now:        nowFn,
	}, nil
}

func (k *KVExtensionStore) writable() error {
	if k.readOnly {
		return buserr.New("read_only", "extension state storage is open for reading only")
	}
	return nil
}

func (k *KVExtensionStore) cpKey(name string) string { return k.prefix + ".cp." + name }
func (k *KVExtensionStore) pauseKey(name string) string {
	return k.prefix + ".pause." + name
}
func (k *KVExtensionStore) seenKey(name, id string) string {
	sum := sha256.Sum256([]byte(id))
	return k.prefix + ".seen." + name + "." + hex.EncodeToString(sum[:])[:32]
}
func (k *KVExtensionStore) dlqPrefix(name string) string {
	return k.prefix + ".dlq." + name
}
func (k *KVExtensionStore) dlqKey(name, id string) string {
	if m := dlqSeqIDRe.FindStringSubmatch(id); len(m) == 2 {
		if n, err := strconv.ParseUint(m[1], 10, 64); err == nil {
			return fmt.Sprintf("%s.s%016d", k.dlqPrefix(name), n)
		}
	}
	sum := sha256.Sum256([]byte(id))
	return k.dlqPrefix(name) + ".h" + hex.EncodeToString(sum[:])[:32]
}

func (k *KVExtensionStore) GetCheckpoint(ctx context.Context, name string) (Checkpoint, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return Checkpoint{}, err
	}
	val, err := k.rows.Value(ctx, k.cpKey(name))
	if err != nil || val == nil {
		return Checkpoint{Seq: 0, Cursors: map[string]string{}}, err
	}
	b, _ := json.Marshal(val)
	var cp Checkpoint
	_ = json.Unmarshal(b, &cp)
	if cp.Cursors == nil {
		cp.Cursors = map[string]string{}
	}
	return cp, nil
}

func (k *KVExtensionStore) SetCheckpoint(ctx context.Context, name string, seq *uint64, cursors map[string]string) (Checkpoint, error) {
	if err := k.writable(); err != nil {
		return Checkpoint{}, err
	}
	if err := checkExtNameOrAll(name); err != nil {
		return Checkpoint{}, err
	}
	var out Checkpoint
	_, err := k.rows.Change(ctx, k.cpKey(name), func(cur any) (any, bool, any, error) {
		prev := Checkpoint{Cursors: map[string]string{}}
		if cur != nil {
			b, _ := json.Marshal(cur)
			_ = json.Unmarshal(b, &prev)
			if prev.Cursors == nil {
				prev.Cursors = map[string]string{}
			}
		}
		if seq != nil {
			prev.Seq = *seq
		}
		for ck, cv := range cursors {
			prev.Cursors[ck] = cv
		}
		ts := k.now().UTC().Format("2006-01-02T15:04:05.000Z")
		prev.UpdatedAt = &ts
		out = prev
		b, _ := json.Marshal(prev)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, false, out, nil
	})
	return out, err
}

func (k *KVExtensionStore) IsPaused(ctx context.Context, name string) (bool, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return false, err
	}
	if all, _ := k.rows.Value(ctx, k.pauseKey("ALL")); all != nil {
		return true, nil
	}
	val, err := k.rows.Value(ctx, k.pauseKey(name))
	return val != nil, err
}

func (k *KVExtensionStore) SetPaused(ctx context.Context, name string, paused bool) error {
	if err := k.writable(); err != nil {
		return err
	}
	if err := checkExtNameOrAll(name); err != nil {
		return err
	}
	if paused {
		return k.rows.Set(ctx, k.pauseKey(name), map[string]any{"paused": true, "at": k.now().UTC().Format(time.RFC3339Nano)})
	}
	return k.rows.Delete(ctx, k.pauseKey(name))
}

func (k *KVExtensionStore) HasInboundSeen(ctx context.Context, name, id string) (bool, error) {
	if err := checkExtNameOrAll(name); err != nil {
		return false, err
	}
	val, err := k.rows.Value(ctx, k.seenKey(name, id))
	return val != nil, err
}

func (k *KVExtensionStore) MarkInboundSeen(ctx context.Context, name, id string) error {
	if err := k.writable(); err != nil {
		return err
	}
	if err := checkExtNameOrAll(name); err != nil {
		return err
	}
	return k.rows.Set(ctx, k.seenKey(name, id), map[string]any{"at": k.now().UTC().Format(time.RFC3339Nano)})
}

func (k *KVExtensionStore) AddDeadLetter(ctx context.Context, name string, rec DeadLetterRecord) (DeadLetterRecord, error) {
	if err := k.writable(); err != nil {
		return DeadLetterRecord{}, err
	}
	if err := checkExtName(name); err != nil {
		return DeadLetterRecord{}, err
	}
	b, _ := json.Marshal(rec)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if err := k.dlqRows.Set(ctx, k.dlqKey(name, rec.ID), m); err != nil {
		return DeadLetterRecord{}, err
	}
	return rec, nil
}

func (k *KVExtensionStore) ListDeadLetters(ctx context.Context, name string, limit int) ([]DeadLetterRecord, error) {
	if err := checkExtName(name); err != nil {
		return nil, err
	}
	keys, err := k.dlqRows.List(ctx, k.dlqPrefix(name)+".")
	if err != nil {
		return nil, err
	}
	sort.Strings(keys)
	var out []DeadLetterRecord
	for _, key := range keys {
		val, err := k.dlqRows.Value(ctx, key)
		if err != nil || val == nil {
			continue
		}
		b, _ := json.Marshal(val)
		var rec DeadLetterRecord
		if json.Unmarshal(b, &rec) == nil {
			out = append(out, rec)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (k *KVExtensionStore) RemoveDeadLetter(ctx context.Context, name, idOrSeq string) (bool, error) {
	if err := k.writable(); err != nil {
		return false, err
	}
	if err := checkExtName(name); err != nil {
		return false, err
	}
	keys, err := k.dlqRows.List(ctx, k.dlqPrefix(name)+".")
	if err != nil {
		return false, err
	}
	removed := false
	for _, key := range keys {
		val, err := k.dlqRows.Value(ctx, key)
		if err != nil || val == nil {
			continue
		}
		b, _ := json.Marshal(val)
		var rec DeadLetterRecord
		if json.Unmarshal(b, &rec) == nil && MatchesDeadLetterKey(rec, idOrSeq) {
			_ = k.dlqRows.Delete(ctx, key)
			removed = true
		}
	}
	return removed, nil
}

func (k *KVExtensionStore) ClearDeadLetters(ctx context.Context, name string) (int, error) {
	if err := k.writable(); err != nil {
		return 0, err
	}
	if err := checkExtName(name); err != nil {
		return 0, err
	}
	keys, err := k.dlqRows.List(ctx, k.dlqPrefix(name)+".")
	if err != nil {
		return 0, err
	}
	for _, key := range keys {
		_ = k.dlqRows.Delete(ctx, key)
	}
	return len(keys), nil
}

func (k *KVExtensionStore) Health(context.Context) (map[string]any, error) {
	return map[string]any{"ok": true, "type": "kv", "bucket": k.bucket, "dlq_bucket": k.dlqBucket}, nil
}

func (k *KVExtensionStore) Close() error {
	if k.ownsClient && k.client != nil {
		k.client.Close()
	}
	return nil
}
