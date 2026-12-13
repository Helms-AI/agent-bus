package protocol

import (
	"context"
	stderrors "errors"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

const DefaultNatsProtocolBucket = "AGENT_BUS_PROTOCOL"

// NatsProtocolStoreOptions configures NatsProtocolStore.
type NatsProtocolStoreOptions struct {
	Client       *natsutil.JSClient
	Pool         *natsutil.ConnectionPool
	ClientConfig natsutil.ClientConfig
	Env          map[string]string
	Bucket       string
	Provision    bool
}

// NatsProtocolStore implements Store backed by a JetStream KeyValue bucket.
type NatsProtocolStore struct {
	cfg        natsutil.ClientConfig
	env        map[string]string
	bucket     string
	provision  bool
	extClient  *natsutil.JSClient
	pool       *natsutil.ConnectionPool
	ownsClient bool

	mu      sync.Mutex
	client  *natsutil.JSClient
	release func()
	kv      nats.KeyValue
}

// NewNatsProtocolStore constructs a NATS JetStream KV-backed Store.
func NewNatsProtocolStore(opts NatsProtocolStoreOptions) *NatsProtocolStore {
	bucket := strings.TrimSpace(opts.Bucket)
	if bucket == "" {
		bucket = strings.TrimSpace(opts.ClientConfig.Bucket)
	}
	if bucket == "" {
		bucket = DefaultNatsProtocolBucket
	}
	provision := opts.Provision || opts.ClientConfig.Provision
	cfg := opts.ClientConfig
	if cfg.Name == "" {
		cfg.Name = "agent-bus-protocol"
	}
	cfg.Bucket = bucket
	return &NatsProtocolStore{
		cfg:        cfg,
		env:        opts.Env,
		bucket:     bucket,
		provision:  provision,
		extClient:  opts.Client,
		pool:       opts.Pool,
		ownsClient: opts.Client == nil && opts.Pool == nil,
	}
}

func (s *NatsProtocolStore) Type() string      { return "nats" }
func (s *NatsProtocolStore) Namespace() string { return s.bucket }
func (s *NatsProtocolStore) Location() string {
	servers := s.cfg.Servers
	if len(servers) == 0 && s.extClient != nil && s.extClient.Conn != nil {
		if u := strings.TrimSpace(s.extClient.Conn.ConnectedUrl()); u != "" {
			servers = []string{u}
		}
	}
	canon := canonicalizeNatsServers(servers)
	if len(canon) == 0 {
		return "nats://" + s.bucket
	}
	return "nats:" + s.bucket + "/" + strings.Join(canon, ",")
}

func canonicalizeNatsServers(servers []string) []string {
	if len(servers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(servers))
	out := make([]string, 0, len(servers))
	for _, raw := range servers {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		norm := strings.ToLower(strings.TrimRight(trimmed, "/"))
		if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
			u.User = nil
			u.Scheme = strings.ToLower(u.Scheme)
			u.Host = strings.ToLower(u.Host)
			u.Path = strings.TrimRight(u.Path, "/")
			u.RawQuery = ""
			u.Fragment = ""
			norm = u.String()
		}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

func (s *NatsProtocolStore) wrapErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := buserr.AsBusError(err); ok {
		return err
	}
	msg := err.Error()
	if strings.TrimSpace(msg) == "" {
		msg = "NATS protocol registry is unavailable"
	}
	return buserr.New("protocol_offline", msg)
}

func (s *NatsProtocolStore) connect(ctx context.Context) (*natsutil.JSClient, nats.KeyValue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil && s.kv != nil && !s.client.Conn.IsClosed() {
		return s.client, s.kv, nil
	}
	client := s.extClient
	var rel func()
	if client == nil {
		if s.pool != nil {
			opened, releaseFn, err := s.pool.Acquire(ctx, s.cfg, s.env)
			if err != nil {
				return nil, nil, s.wrapErr(err)
			}
			client = opened
			rel = releaseFn
		} else {
			opened, err := natsutil.OpenJetStream(ctx, s.cfg, s.env)
			if err != nil {
				return nil, nil, s.wrapErr(err)
			}
			client = opened
			s.ownsClient = true
			rel = opened.Close
		}
	}
	kv, err := client.KV(s.bucket, s.provision)
	if err != nil && s.provision {
		// Handle benign race if another peer just created the bucket.
		if retryKV, retryErr := client.KV(s.bucket, false); retryErr == nil {
			kv = retryKV
			err = nil
		}
	}
	if err != nil {
		if rel != nil {
			rel()
		}
		return nil, nil, s.wrapErr(err)
	}
	s.client = client
	s.release = rel
	s.kv = kv
	return client, kv, nil
}

type kvRow struct {
	rev uint64
	val map[string]any
}

func (s *NatsProtocolStore) row(ctx context.Context, key string) (kvRow, error) {
	_, kv, err := s.connect(ctx)
	if err != nil {
		return kvRow{}, err
	}
	entry, err := kv.Get(key)
	if err != nil {
		if stderrors.Is(err, nats.ErrKeyNotFound) {
			return kvRow{rev: 0, val: nil}, nil
		}
		return kvRow{}, s.wrapErr(err)
	}
	if entry == nil || entry.Operation() == nats.KeyValueDelete || entry.Operation() == nats.KeyValuePurge {
		return kvRow{rev: 0, val: nil}, nil
	}
	valBytes := entry.Value()
	if len(valBytes) > ProtocolRecordLimit {
		return kvRow{}, buserr.New("protocol_too_large", "Registry record exceeds its size limit")
	}
	decoded, err := decodeRecord(valBytes)
	if err != nil {
		return kvRow{}, s.wrapErr(err)
	}
	return kvRow{rev: entry.Revision(), val: decoded}, nil
}

func (s *NatsProtocolStore) cas(ctx context.Context, key string, rev uint64, val map[string]any) (bool, error) {
	raw, err := serializeRecord(val)
	if err != nil {
		return false, err
	}
	_, kv, err := s.connect(ctx)
	if err != nil {
		return false, err
	}
	if rev > 0 {
		_, err = kv.Update(key, raw, rev)
	} else {
		_, err = kv.Create(key, raw)
	}
	if err == nil {
		return true, nil
	}
	// Check whether a concurrent revision change caused CAS rejection.
	cur, readErr := s.row(ctx, key)
	if readErr == nil && cur.rev != rev {
		return false, nil
	}
	if stderrors.Is(err, nats.ErrKeyExists) {
		return false, nil
	}
	return false, s.wrapErr(err)
}

// Read returns the stored JSON object for key, or nil if absent.
func (s *NatsProtocolStore) Read(ctx context.Context, key string) (map[string]any, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return nil, err
	}
	r, err := s.row(ctx, key)
	if err != nil {
		return nil, err
	}
	return r.val, nil
}

// Create atomically stores val only if key does not exist yet.
func (s *NatsProtocolStore) Create(ctx context.Context, key string, val map[string]any) (bool, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return false, err
	}
	return s.cas(ctx, key, 0, val)
}

// Receipt writes an updated receipt generation unless keep(oldVal, val) returns true.
func (s *NatsProtocolStore) Receipt(ctx context.Context, key string, val map[string]any, keep KeepFunc) (map[string]any, error) {
	if err := ValidateProtocolKey(key); err != nil {
		return nil, err
	}
	if _, err := serializeRecord(val); err != nil {
		return nil, err
	}
	for i := 0; i < 20; i++ {
		old, err := s.row(ctx, key)
		if err != nil {
			return nil, err
		}
		if old.val != nil && keep != nil && keep(old.val, val) {
			return old.val, nil
		}
		ok, err := s.cas(ctx, key, old.rev, val)
		if err != nil {
			return nil, err
		}
		if ok {
			raw, err := serializeRecord(val)
			if err != nil {
				return nil, err
			}
			return decodeRecord(raw)
		}
	}
	return nil, buserr.New("protocol_busy", "Protocol receipt changed concurrently")
}

// ReceiptKeys enumerates all valid receipt keys present in the JetStream KV bucket.
func (s *NatsProtocolStore) ReceiptKeys(ctx context.Context) ([]string, error) {
	client, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := client.ListKVKeys(ctx, s.bucket, "receipts.")
	if err != nil {
		return nil, s.wrapErr(err)
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if ProtocolKeyRe.MatchString(k) && strings.HasPrefix(k, "receipts.") {
			out = append(out, k)
		}
	}
	return out, nil
}

// Subscribe listens for `$KV.<bucket>.versions.*` updates and invokes onChange as a wakeup hint.
func (s *NatsProtocolStore) Subscribe(ctx context.Context, onChange func()) (func(), error) {
	client, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	sub, err := client.Conn.Subscribe("$KV."+s.bucket+".versions.*", func(_ *nats.Msg) {
		if onChange != nil {
			onChange()
		}
	})
	if err != nil {
		return nil, s.wrapErr(err)
	}
	if err := client.Conn.FlushTimeout(client.Timeout); err != nil {
		_ = sub.Unsubscribe()
		return nil, s.wrapErr(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = sub.Unsubscribe()
		})
	}, nil
}

// Close releases the underlying JetStream connection if owned or pooled by this store.
func (s *NatsProtocolStore) Close() error {
	s.mu.Lock()
	client := s.client
	rel := s.release
	owns := s.ownsClient
	s.client = nil
	s.release = nil
	s.kv = nil
	s.mu.Unlock()
	if rel != nil {
		rel()
	} else if owns && client != nil {
		client.Close()
	}
	return nil
}

func createProtocolStoreFromConfig(root string, protoCfg map[string]any, env map[string]string, pool *natsutil.ConnectionPool) (Store, error) {
	var regCfg map[string]any
	if protoCfg != nil {
		regCfg, _ = protoCfg["registry"].(map[string]any)
	}
	storeType := "filesystem"
	if regCfg != nil {
		if t, ok := regCfg["type"].(string); ok && strings.TrimSpace(t) != "" {
			storeType = strings.TrimSpace(t)
		}
	}
	switch storeType {
	case "filesystem":
		regDir := filepath.Join(root, "protocol-registry")
		shared := false
		if regCfg != nil {
			if d, ok := regCfg["directory"].(string); ok && d != "" {
				regDir = d
				shared = true
			}
		}
		return NewFileProtocolStore(regDir, shared), nil
	case "nats":
		if regCfg == nil {
			return nil, buserr.New("bad_config", "protocol.registry configuration required for nats store")
		}
		clientCfg := natsutil.ClientConfigFromMap(regCfg)
		return NewNatsProtocolStore(NatsProtocolStoreOptions{
			Pool:         pool,
			ClientConfig: clientCfg,
			Env:          env,
			Bucket:       clientCfg.Bucket,
			Provision:    clientCfg.Provision,
		}), nil
	case "memory":
		ns := "memory"
		if regCfg != nil {
			if b, ok := regCfg["namespace"].(string); ok && b != "" {
				ns = b
			}
		}
		return NewMemoryProtocolStore(nil, ns), nil
	default:
		return nil, buserr.New("bad_config", "unknown protocol registry type "+storeType)
	}
}
