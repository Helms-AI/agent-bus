package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/state"
)

// Directory abstracts CAS storage for session registrations & identity records.
type Directory interface {
	Type() string
	Read(ctx context.Context, key string) (map[string]any, error)
	Change(ctx context.Context, key string, fn func(cur map[string]any) (next map[string]any, result any, err error)) (any, error)
	List(ctx context.Context, prefix string) (map[string]map[string]any, error)
	Close() error
}

// FileDirectory stores CAS-versioned generation JSON files using exclusive creates under `<dir>/<key>/0000000000000001.json`.
type FileDirectory struct {
	dir string
	mu  sync.Mutex
}

// NewFileDirectory constructs a filesystem-backed IdentityDirectory.
func NewFileDirectory(directory string) *FileDirectory {
	return &FileDirectory{dir: directory}
}

func (f *FileDirectory) Type() string { return "filesystem" }

func (f *FileDirectory) keyDir(key string) string {
	return filepath.Join(f.dir, key)
}

func (f *FileDirectory) latestGenerationLocked(keyDir string) (int, string, error) {
	entries, err := os.ReadDir(keyDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, "", nil
		}
		return 0, "", err
	}
	maxGen := 0
	var maxFile string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		numStr := strings.TrimSuffix(e.Name(), ".json")
		if len(numStr) != 16 {
			continue
		}
		n, err := strconv.Atoi(numStr)
		if err == nil && n > maxGen {
			maxGen = n
			maxFile = e.Name()
		}
	}
	return maxGen, maxFile, nil
}

func (f *FileDirectory) Read(_ context.Context, key string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kd := f.keyDir(key)
	_, fname, err := f.latestGenerationLocked(kd)
	if err != nil || fname == "" {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(kd, fname))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (f *FileDirectory) Change(_ context.Context, key string, fn func(cur map[string]any) (map[string]any, any, error)) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kd := f.keyDir(key)
	if err := os.MkdirAll(kd, 0o700); err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 16; attempt++ {
		maxGen, fname, err := f.latestGenerationLocked(kd)
		if err != nil {
			return nil, err
		}
		var cur map[string]any
		if fname != "" {
			if raw, rErr := os.ReadFile(filepath.Join(kd, fname)); rErr == nil {
				_ = json.Unmarshal(raw, &cur)
			}
		}
		next, result, fnErr := fn(cur)
		if fnErr != nil {
			return nil, fnErr
		}
		if next == nil {
			return result, nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return nil, err
		}
		target := filepath.Join(kd, fmt.Sprintf("%016d.json", maxGen+1))
		// Hard-link from exclusive staged temp file ensures cross-process atomic O_EXCL CAS on POSIX.
		tmp := filepath.Join(kd, fmt.Sprintf(".tmp.%d.%d", os.Getpid(), attempt))
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			return nil, err
		}
		linkErr := os.Link(tmp, target)
		_ = os.Remove(tmp)
		if linkErr != nil {
			if os.IsExist(linkErr) {
				continue
			}
			// Fallback to O_EXCL create on filesystems disallowing hardlinks
			fp, openErr := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if openErr != nil {
				if os.IsExist(openErr) {
					continue
				}
				return nil, openErr
			}
			_, wErr := fp.Write(raw)
			_ = fp.Close()
			if wErr != nil {
				return nil, wErr
			}
		}
		_ = os.Chmod(target, 0o600)
		return result, nil
	}
	return nil, errors.New("conflict", "identity directory CAS contention exhausted")
}

func (f *FileDirectory) List(ctx context.Context, prefix string) (map[string]map[string]any, error) {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]map[string]any{}, nil
		}
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			keys = append(keys, e.Name())
		}
	}
	sort.Strings(keys)
	out := make(map[string]map[string]any, len(keys))
	for _, k := range keys {
		if val, err := f.Read(ctx, k); err == nil && val != nil {
			out[k] = val
		}
	}
	return out, nil
}

func (f *FileDirectory) Close() error { return nil }

// NatsDirectory wraps state.KVRows backed by JetStream KV (`AGENT_BUS_IDENTITIES`).
type NatsDirectory struct {
	rows    state.KVRows
	release func()
	mu      sync.Mutex
}

// NewNatsDirectory wraps an existing KVRows handle.
func NewNatsDirectory(rows state.KVRows) *NatsDirectory {
	return &NatsDirectory{rows: rows}
}

// OpenNatsDirectory connects to JetStream KV and opens a NatsDirectory.
func OpenNatsDirectory(ctx context.Context, cfg natsutil.ClientConfig, env map[string]string) (*NatsDirectory, error) {
	return OpenNatsDirectoryWithPool(ctx, nil, cfg, env)
}

// OpenNatsDirectoryWithPool opens a NatsDirectory sharing pool when provided.
func OpenNatsDirectoryWithPool(ctx context.Context, pool *natsutil.ConnectionPool, cfg natsutil.ClientConfig, env map[string]string) (*NatsDirectory, error) {
	var js *natsutil.JSClient
	var rel func()
	var err error
	if pool != nil {
		js, rel, err = pool.Acquire(ctx, cfg, env)
	} else {
		js, err = natsutil.OpenJetStream(ctx, cfg, env)
		if js != nil {
			rel = js.Close
		}
	}
	if err != nil {
		return nil, err
	}
	bucket := cfg.Bucket
	if bucket == "" {
		bucket = natsutil.DefaultIdentityBucket
	}
	rows, err := state.NewNatsKVRows(js, bucket, cfg.Provision)
	if err != nil {
		if rel != nil {
			rel()
		}
		return nil, errors.Wrap("identity_unavailable", "open NATS identity directory", err)
	}
	return &NatsDirectory{rows: rows, release: rel}, nil
}

func (n *NatsDirectory) Type() string { return "nats" }

func (n *NatsDirectory) Read(ctx context.Context, key string) (map[string]any, error) {
	v, err := n.rows.Value(ctx, key)
	if err != nil {
		return nil, errors.Wrap("identity_unavailable", "read identity key "+key, err)
	}
	if v == nil {
		return nil, nil
	}
	m, _ := v.(map[string]any)
	return m, nil
}

// MCP requests open independent directory handles for the same session.
// Queue only the local read-modify-write. JetStream CAS still fences other
// processes and the callback still checks the signed row and lease.
type writeLane struct {
	permit chan struct{}
	users  int
}

type writeQueue[K comparable] struct {
	mu    sync.Mutex
	lanes map[K]*writeLane
}

var sessionWrites = writeQueue[string]{lanes: make(map[string]*writeLane)}

func (q *writeQueue[K]) acquire(ctx context.Context, key K) (func(), error) {
	q.mu.Lock()
	lane := q.lanes[key]
	if lane == nil {
		lane = &writeLane{permit: make(chan struct{}, 1)}
		q.lanes[key] = lane
	}
	lane.users++
	q.mu.Unlock()

	drop := func() {
		q.mu.Lock()
		lane.users--
		if lane.users == 0 {
			delete(q.lanes, key)
		}
		q.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case lane.permit <- struct{}{}:
		release := func() {
			<-lane.permit
			drop()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}

func (n *NatsDirectory) Change(ctx context.Context, key string, fn func(cur map[string]any) (map[string]any, any, error)) (any, error) {
	if strings.HasPrefix(key, "sessions.") {
		release, err := sessionWrites.acquire(ctx, key)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	res, err := n.rows.Change(ctx, key, func(old any) (any, bool, any, error) {
		cur, _ := old.(map[string]any)
		next, res, fnErr := fn(cur)
		if fnErr != nil {
			return nil, true, nil, fnErr
		}
		if next == nil {
			return nil, true, res, nil
		}
		clean := canonical.DropUnsafeKeys(next)
		return clean, false, res, nil
	})
	if err != nil {
		if _, isBus := errors.AsBusError(err); isBus {
			return nil, err
		}
		return nil, errors.Wrap("identity_unavailable", "update identity key "+key, err)
	}
	return res, nil
}

func (n *NatsDirectory) List(ctx context.Context, prefix string) (map[string]map[string]any, error) {
	keys, err := n.rows.List(ctx, prefix)
	if err != nil {
		return nil, errors.Wrap("identity_unavailable", "list identity keys", err)
	}
	vals := state.FetchKVValues(ctx, n.rows, keys)
	out := make(map[string]map[string]any, len(vals))
	for k, v := range vals {
		if m, ok := v.(map[string]any); ok && m != nil {
			out[k] = m
		}
	}
	return out, nil
}

func (n *NatsDirectory) Close() error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	rel := n.release
	n.release = nil
	n.mu.Unlock()
	if rel != nil {
		rel()
	}
	return nil
}
