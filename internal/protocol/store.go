package protocol

import (
	"context"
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

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

const ProtocolRecordLimit = 983040 // 960 KiB

var ProtocolKeyRe = regexp.MustCompile(`^(?:(?:versions|stages|aborts)\.\d{12}(?:-\d{1,4})?|receipts\.[a-f0-9]{64}\.\d{12})$`)

// KeepFunc decides whether an existing stored receipt supersedes an incoming one.
type KeepFunc func(oldVal, nextVal map[string]any) bool

// Store abstracts immutable CAS version logs and append-generation receipt storage.
type Store interface {
	Type() string
	Namespace() string
	Location() string
	Read(ctx context.Context, key string) (map[string]any, error)
	Create(ctx context.Context, key string, val map[string]any) (bool, error)
	Receipt(ctx context.Context, key string, val map[string]any, keep KeepFunc) (map[string]any, error)
	ReceiptKeys(ctx context.Context) ([]string, error)
	Subscribe(ctx context.Context, onChange func()) (func(), error)
	Close() error
}

// ValidateProtocolKey verifies key matches the strict Store key grammar.
func ValidateProtocolKey(key string) error {
	if !ProtocolKeyRe.MatchString(key) {
		return errors.New("protocol_invalid", fmt.Sprintf("Invalid protocol store key %q", key))
	}
	return nil
}

// SeqStr formats a sequence integer into 12 zero-padded digits.
func SeqStr(n int) string {
	return fmt.Sprintf("%012d", n)
}

func serializeRecord(val map[string]any) ([]byte, error) {
	if val == nil {
		return nil, errors.New("protocol_invalid", "Protocol record cannot be nil")
	}
	raw, err := canonical.Bytes(val, true)
	if err != nil {
		raw, err = marshalNoEscapeCompact(val)
		if err != nil {
			return nil, errors.Wrap("protocol_invalid", "Cannot encode protocol record", err)
		}
	}
	if len(raw) > ProtocolRecordLimit {
		return nil, errors.New("protocol_too_large", fmt.Sprintf("Protocol record exceeds limit (%d > %d)", len(raw), ProtocolRecordLimit))
	}
	return raw, nil
}

func marshalNoEscapeCompact(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func decodeRecord(raw []byte) (map[string]any, error) {
	dec, err := canonical.DecodeRaw(raw)
	if err != nil {
		return nil, errors.Wrap("protocol_invalid", "Corrupt protocol record JSON", err)
	}
	m, ok := dec.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("protocol_invalid", "Protocol record must be a JSON object")
	}
	return normalizeYAMLNumbers(canonical.DropUnsafeKeys(m)).(map[string]any), nil
}

// MemoryStoreState shares in-memory state across multiple MemoryProtocolStore connections.
type MemoryStoreState struct {
	mu          sync.RWMutex
	records     map[string][]byte
	receipts    map[string][][]byte
	subscribers map[uint64]func()
	nextSubID   uint64
}

// NewMemoryStoreState initializes shared state for MemoryProtocolStore handles.
func NewMemoryStoreState() *MemoryStoreState {
	return &MemoryStoreState{
		records:     make(map[string][]byte),
		receipts:    make(map[string][][]byte),
		subscribers: make(map[uint64]func()),
	}
}

// MemoryProtocolStore implements Store in memory for tests and embedded wiring.
type MemoryProtocolStore struct {
	state *MemoryStoreState
	ns    string
}

// NewMemoryProtocolStore opens a handle over shared state (or fresh state if nil).
func NewMemoryProtocolStore(state *MemoryStoreState, namespace ...string) *MemoryProtocolStore {
	if state == nil {
		state = NewMemoryStoreState()
	}
	ns := "memory"
	if len(namespace) > 0 && namespace[0] != "" {
		ns = namespace[0]
	}
	return &MemoryProtocolStore{state: state, ns: ns}
}

func (m *MemoryProtocolStore) Type() string      { return "memory" }
func (m *MemoryProtocolStore) Namespace() string { return m.ns }
func (m *MemoryProtocolStore) Location() string  { return "memory://" + m.ns }

func (m *MemoryProtocolStore) Read(ctx context.Context, key string) (map[string]any, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return nil, err
	}
	m.state.mu.RLock()
	defer m.state.mu.RUnlock()
	if strings.HasPrefix(key, "receipts.") {
		gens := m.state.receipts[key]
		if len(gens) == 0 {
			return nil, nil
		}
		return decodeRecord(gens[len(gens)-1])
	}
	raw, ok := m.state.records[key]
	if !ok {
		return nil, nil
	}
	return decodeRecord(raw)
}

func (m *MemoryProtocolStore) Create(ctx context.Context, key string, val map[string]any) (bool, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return false, err
	}
	raw, err := serializeRecord(val)
	if err != nil {
		return false, err
	}
	m.state.mu.Lock()
	if _, exists := m.state.records[key]; exists {
		m.state.mu.Unlock()
		return false, nil
	}
	m.state.records[key] = raw
	var subs []func()
	if strings.HasPrefix(key, "versions.") {
		for _, fn := range m.state.subscribers {
			subs = append(subs, fn)
		}
	}
	m.state.mu.Unlock()
	for _, fn := range subs {
		go fn()
	}
	return true, nil
}

func (m *MemoryProtocolStore) Receipt(ctx context.Context, key string, val map[string]any, keep KeepFunc) (map[string]any, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return nil, err
	}
	raw, err := serializeRecord(val)
	if err != nil {
		return nil, err
	}
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	gens := m.state.receipts[key]
	if len(gens) > 0 && keep != nil {
		prev, err := decodeRecord(gens[len(gens)-1])
		if err == nil && keep(prev, val) {
			return prev, nil
		}
	}
	m.state.receipts[key] = append(gens, raw)
	return decodeRecord(raw)
}

func (m *MemoryProtocolStore) ReceiptKeys(ctx context.Context) ([]string, error) {
	m.state.mu.RLock()
	defer m.state.mu.RUnlock()
	out := make([]string, 0, len(m.state.receipts))
	for k, gens := range m.state.receipts {
		if len(gens) > 0 {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (m *MemoryProtocolStore) Subscribe(ctx context.Context, onChange func()) (func(), error) {
	m.state.mu.Lock()
	m.state.nextSubID++
	id := m.state.nextSubID
	m.state.subscribers[id] = onChange
	m.state.mu.Unlock()
	return func() {
		m.state.mu.Lock()
		delete(m.state.subscribers, id)
		m.state.mu.Unlock()
	}, nil
}

func (m *MemoryProtocolStore) Close() error { return nil }

// FileProtocolStore stores CAS versions and append-only receipts under a directory.
type FileProtocolStore struct {
	dir    string
	shared bool
	ns     string
	mu     sync.Mutex
}

// NewFileProtocolStore constructs a filesystem-backed Store.
func NewFileProtocolStore(directory string, shared bool, namespace ...string) *FileProtocolStore {
	ns := "filesystem"
	if len(namespace) > 0 && namespace[0] != "" {
		ns = namespace[0]
	}
	return &FileProtocolStore{
		dir:    directory,
		shared: shared,
		ns:     ns,
	}
}

func (f *FileProtocolStore) dirMode() os.FileMode {
	if f.shared {
		return 0o750
	}
	return 0o700
}

func (f *FileProtocolStore) fileMode() os.FileMode {
	if f.shared {
		return 0o640
	}
	return 0o600
}

func (f *FileProtocolStore) Type() string      { return "filesystem" }
func (f *FileProtocolStore) Namespace() string { return f.ns }
func (f *FileProtocolStore) Location() string  { return f.dir }

func (f *FileProtocolStore) keyToPath(key string) (kind string, target string) {
	parts := strings.Split(key, ".")
	kind = parts[0]
	switch kind {
	case "versions", "stages", "aborts":
		return kind, filepath.Join(f.dir, kind, parts[1]+".json")
	case "receipts":
		return kind, filepath.Join(f.dir, "receipts", parts[1], parts[2])
	default:
		return "", ""
	}
}

func (f *FileProtocolStore) ensureLayout() error {
	for _, sub := range []string{"versions", "stages", "aborts", "receipts"} {
		if err := os.MkdirAll(filepath.Join(f.dir, sub), f.dirMode()); err != nil {
			return err
		}
		_ = os.Chmod(filepath.Join(f.dir, sub), f.dirMode())
	}
	return nil
}

func (f *FileProtocolStore) Read(ctx context.Context, key string) (map[string]any, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return nil, err
	}
	kind, target := f.keyToPath(key)
	if kind == "receipts" {
		entries, err := os.ReadDir(target)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && len(e.Name()) == 12 && digitsRe.MatchString(e.Name()) {
				names = append(names, e.Name())
			}
		}
		if len(names) == 0 {
			return nil, nil
		}
		sort.Strings(names)
		raw, err := os.ReadFile(filepath.Join(target, names[len(names)-1]))
		if err != nil {
			return nil, err
		}
		return decodeRecord(raw)
	}

	raw, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return decodeRecord(raw)
}

func writeFileExclusiveAtomic(target string, raw []byte, mode os.FileMode) (bool, error) {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".ab-proto-tmp-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return false, err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return false, err
	}
	linkErr := os.Link(tmpPath, target)
	cleanupTmp()
	if linkErr == nil {
		return true, nil
	}
	if os.IsExist(linkErr) {
		return false, nil
	}
	// Fallback for filesystems without hardlink support (e.g. FAT/exFAT).
	fp, openErr := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if openErr != nil {
		if os.IsExist(openErr) {
			return false, nil
		}
		return false, openErr
	}
	_, writeErr := fp.Write(raw)
	closeErr := fp.Close()
	_ = os.Chmod(target, mode)
	if writeErr != nil {
		_ = os.Remove(target)
		return false, writeErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	return true, nil
}

func (f *FileProtocolStore) Create(ctx context.Context, key string, val map[string]any) (bool, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return false, err
	}
	if strings.HasPrefix(key, "receipts.") {
		return false, errors.New("protocol_invalid", "use Receipt() for receipt keys")
	}
	raw, err := serializeRecord(val)
	if err != nil {
		return false, err
	}
	if err := f.ensureLayout(); err != nil {
		return false, err
	}
	_, target := f.keyToPath(key)

	f.mu.Lock()
	defer f.mu.Unlock()
	return writeFileExclusiveAtomic(target, raw, f.fileMode())
}

func (f *FileProtocolStore) Receipt(ctx context.Context, key string, val map[string]any, keep KeepFunc) (map[string]any, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(key, "receipts.") {
		return nil, errors.New("protocol_invalid", "Receipt() requires a receipts.* key")
	}
	raw, err := serializeRecord(val)
	if err != nil {
		return nil, err
	}
	_, targetDir := f.keyToPath(key)
	if err := os.MkdirAll(targetDir, f.dirMode()); err != nil {
		return nil, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	for attempt := 0; attempt < 16; attempt++ {
		entries, err := os.ReadDir(targetDir)
		if err != nil {
			return nil, err
		}
		var maxGen int
		var lastFile string
		for _, e := range entries {
			if !e.IsDir() && len(e.Name()) == 12 && digitsRe.MatchString(e.Name()) {
				n, _ := strconv.Atoi(e.Name())
				if n > maxGen {
					maxGen = n
					lastFile = e.Name()
				}
			}
		}
		if maxGen > 0 && keep != nil {
			oldRaw, errRead := os.ReadFile(filepath.Join(targetDir, lastFile))
			if errRead == nil {
				if oldVal, errDec := decodeRecord(oldRaw); errDec == nil && keep(oldVal, val) {
					return oldVal, nil
				}
			}
		}
		nextGenName := SeqStr(maxGen + 1)
		genPath := filepath.Join(targetDir, nextGenName)
		created, wErr := writeFileExclusiveAtomic(genPath, raw, f.fileMode())
		if wErr != nil {
			return nil, wErr
		}
		if !created {
			continue
		}
		return decodeRecord(raw)
	}
	return nil, errors.New("protocol_conflict", "receipt write contention exhausted")
}

func (f *FileProtocolStore) ReceiptKeys(ctx context.Context) ([]string, error) {
	root := filepath.Join(f.dir, "receipts")
	hashes, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}
	var out []string
	for _, h := range hashes {
		if !h.IsDir() || len(h.Name()) != 64 {
			continue
		}
		seqs, err := os.ReadDir(filepath.Join(root, h.Name()))
		if err != nil {
			continue
		}
		for _, s := range seqs {
			if !s.IsDir() || len(s.Name()) != 12 {
				continue
			}
			gens, err := os.ReadDir(filepath.Join(root, h.Name(), s.Name()))
			if err != nil {
				continue
			}
			for _, g := range gens {
				if !g.IsDir() && len(g.Name()) == 12 {
					out = append(out, fmt.Sprintf("receipts.%s.%s", h.Name(), s.Name()))
					break
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f *FileProtocolStore) Subscribe(ctx context.Context, onChange func()) (func(), error) {
	versionsDir := filepath.Join(f.dir, "versions")
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	var once sync.Once
	lastCount := -1

	countVersions := func() int {
		entries, err := os.ReadDir(versionsDir)
		if err != nil {
			return 0
		}
		cnt := 0
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				cnt++
			}
		}
		return cnt
	}
	lastCount = countVersions()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				cur := countVersions()
				if cur != lastCount {
					lastCount = cur
					if onChange != nil {
						onChange()
					}
				}
			}
		}
	}()

	return func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}, nil
}

func (f *FileProtocolStore) Close() error { return nil }
