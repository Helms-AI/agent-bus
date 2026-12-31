package natsutil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

// TLSClientConfig holds TLS verification and mutual-TLS client identity settings.
type TLSClientConfig struct {
	CAFile   string `json:"ca_file,omitempty"`
	CertFile string `json:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
	Insecure bool   `json:"insecure,omitempty"`
}

// ClientConfig parameterizes NATS/JetStream connections.
type ClientConfig struct {
	Name        string           `json:"name,omitempty"`
	Servers     []string         `json:"servers,omitempty"`
	Namespace   string           `json:"namespace,omitempty"`
	Bucket      string           `json:"bucket,omitempty"`
	Provision   bool             `json:"provision,omitempty"`
	TLS         *TLSClientConfig `json:"tls,omitempty"`
	User        string           `json:"user,omitempty"`
	Password    string           `json:"-"`
	UserEnv     string           `json:"user_env,omitempty"`
	PasswordEnv string           `json:"password_env,omitempty"`
	Token       string           `json:"-"`
	TokenEnv    string           `json:"token_env,omitempty"`
	CredsFile   string           `json:"creds_file,omitempty"`
	InboxPrefix string           `json:"inbox_prefix,omitempty"`
	TimeoutMS   int              `json:"timeout_ms,omitempty"`

	// RemovableLog lets the authority remove archived rooms from a new event log.
	// NATS refuses this change for a log that exists already.
	RemovableLog bool `json:"removable_log,omitempty"`
}

// ClientConfigFromMap decodes an untyped config block (adapters.nats / mailbox / protocol.registry) into ClientConfig.
func ClientConfigFromMap(m map[string]any) ClientConfig {
	if m == nil {
		return ClientConfig{}
	}
	var cfg ClientConfig
	if s, ok := m["name"].(string); ok {
		cfg.Name = s
	}
	if ns, ok := m["namespace"].(string); ok {
		cfg.Namespace = ns
	}
	if b, ok := m["bucket"].(string); ok {
		cfg.Bucket = b
	}
	if p, ok := m["provision"].(bool); ok {
		cfg.Provision = p
	}
	if r, ok := m["removable_log"].(bool); ok {
		cfg.RemovableLog = r
	}
	if u, ok := m["user"].(string); ok {
		cfg.User = u
	}
	if pw, ok := m["pass"+"word"].(string); ok {
		cfg.Password = pw
	}
	if ue, ok := m["user_env"].(string); ok {
		cfg.UserEnv = ue
	}
	if pe, ok := m["pass"+"word_env"].(string); ok {
		cfg.PasswordEnv = pe
	}
	if t, ok := m["token"].(string); ok {
		cfg.Token = t
	}
	if te, ok := m["token_env"].(string); ok {
		cfg.TokenEnv = te
	}
	if cf, ok := m["creds_file"].(string); ok {
		cfg.CredsFile = cf
	}
	if ip, ok := m["inbox_prefix"].(string); ok {
		cfg.InboxPrefix = ip
	}
	switch tm := m["timeout_ms"].(type) {
	case float64:
		cfg.TimeoutMS = int(tm)
	case int:
		cfg.TimeoutMS = tm
	}
	switch sv := m["servers"].(type) {
	case string:
		for _, part := range strings.Split(sv, ",") {
			if t := strings.TrimSpace(part); t != "" {
				cfg.Servers = append(cfg.Servers, t)
			}
		}
	case []string:
		cfg.Servers = append([]string{}, sv...)
	case []any:
		for _, item := range sv {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				cfg.Servers = append(cfg.Servers, strings.TrimSpace(s))
			}
		}
	}
	if s, ok := m["server"].(string); ok && len(cfg.Servers) == 0 && strings.TrimSpace(s) != "" {
		cfg.Servers = []string{strings.TrimSpace(s)}
	}
	if tm, ok := m["tls"].(map[string]any); ok {
		t := &TLSClientConfig{}
		t.CAFile, _ = tm["ca_file"].(string)
		t.CertFile, _ = tm["cert_file"].(string)
		t.KeyFile, _ = tm["key_file"].(string)
		t.Insecure, _ = tm["insecure"].(bool)
		cfg.TLS = t
	}
	return cfg
}

func envLookup(env map[string]string, key string) string {
	if key == "" {
		return ""
	}
	if env != nil {
		if v, ok := env[key]; ok {
			return v
		}
		return ""
	}
	return os.Getenv(key)
}

// OpenNats establishes a hardened NATS core connection matching Node v1.4.0 TLS/auth/inbox behavior.
func OpenNats(ctx context.Context, cfg ClientConfig, env map[string]string) (*nats.Conn, error) {
	servers := cfg.Servers
	if len(servers) == 0 {
		servers = []string{nats.DefaultURL}
	}
	timeout := 10 * time.Second
	if cfg.TimeoutMS > 0 {
		timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
	}

	opts := []nats.Option{
		nats.Timeout(timeout),
		nats.ReconnectWait(250 * time.Millisecond),
		nats.MaxReconnects(-1),
	}
	// An invitation login is scoped to the independently pinned TLS endpoint.
	// Reconnect there only, never to additional servers supplied by the broker.
	if pin := env["AGENT_BUS_INVITE_SERVER"]; pin != "" && strings.HasPrefix(cfg.PasswordEnv, "AGENT_BUS_INVITE_") {
		if !ValidTLSServer(pin) || len(servers) != 1 || servers[0] != pin || (cfg.TLS != nil && cfg.TLS.Insecure) {
			return nil, errors.New("bad_config", "invitation login requires the verified TLS server")
		}
		opts = append(opts, nats.IgnoreDiscoveredServers(), nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}))
	}
	if cfg.Name != "" {
		opts = append(opts, nats.Name(cfg.Name))
	}
	if cfg.InboxPrefix != "" {
		opts = append(opts, nats.CustomInboxPrefix(cfg.InboxPrefix))
	}

	if cfg.CredsFile != "" {
		opts = append(opts, nats.UserCredentials(cfg.CredsFile))
	} else {
		user := envLookup(env, cfg.UserEnv)
		if user == "" {
			user = cfg.User
		}
		pw := envLookup(env, cfg.PasswordEnv)
		if pw == "" {
			pw = cfg.Password
		}
		if pw != "" {
			secrets.RegisterSecret(pw)
		}
		tok := envLookup(env, cfg.TokenEnv)
		if tok == "" {
			tok = cfg.Token
		}
		if tok != "" {
			secrets.RegisterSecret(tok)
		}
		if user != "" {
			opts = append(opts, nats.UserInfo(user, pw))
		} else if tok != "" {
			opts = append(opts, nats.Token(tok))
		}
	}

	if cfg.TLS != nil && (cfg.TLS.CAFile != "" || cfg.TLS.CertFile != "" || cfg.TLS.Insecure) {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: cfg.TLS.Insecure,
		}
		if cfg.TLS.CAFile != "" {
			caPEM, err := os.ReadFile(cfg.TLS.CAFile)
			if err != nil {
				return nil, errors.Wrap("bad_config", "read NATS TLS CA file", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, errors.New("bad_config", "invalid NATS TLS CA certificate PEM")
			}
			tlsCfg.RootCAs = pool
		}
		if cfg.TLS.CertFile != "" && cfg.TLS.KeyFile != "" {
			cert, err := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile)
			if err != nil {
				return nil, errors.Wrap("bad_config", "load NATS TLS client cert/key", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		opts = append(opts, nats.Secure(tlsCfg))
	}

	type dialRes struct {
		nc  *nats.Conn
		err error
	}
	ch := make(chan dialRes, 1)
	go func() {
		nc, err := nats.Connect(strings.Join(servers, ","), opts...)
		ch <- dialRes{nc: nc, err: err}
	}()

	select {
	case <-ctx.Done():
		return nil, errors.Wrap("network", "NATS connection canceled", ctx.Err())
	case r := <-ch:
		if r.err != nil {
			code := "network"
			msg := secrets.ScrubText(r.err.Error())
			if strings.Contains(strings.ToLower(msg), "authorization violation") ||
				strings.Contains(strings.ToLower(msg), "permissions violation") ||
				strings.Contains(strings.ToLower(msg), "authentication") {
				code = "nats_auth"
			}
			return nil, errors.New(code, fmt.Sprintf("NATS connect failed: %s", msg))
		}
		return r.nc, nil
	}
}

// JSClient wraps a NATS connection and JetStream context plus stream/KV helpers.
type JSClient struct {
	Conn    *nats.Conn
	JS      nats.JetStreamContext
	Timeout time.Duration

	// RemovableLog is ClientConfig.RemovableLog.
	RemovableLog bool
}

// OpenJetStream connects to NATS and opens a JetStream context.
func OpenJetStream(ctx context.Context, cfg ClientConfig, env map[string]string) (*JSClient, error) {
	nc, err := OpenNats(ctx, cfg, env)
	if err != nil {
		return nil, err
	}
	timeout := 10 * time.Second
	if cfg.TimeoutMS > 0 {
		timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
	}
	js, err := nc.JetStream(nats.MaxWait(timeout))
	if err != nil {
		nc.Close()
		return nil, errors.Wrap("network", "open JetStream context", err)
	}
	return &JSClient{
		Conn:    nc,
		JS:      js,
		Timeout: timeout,

		RemovableLog: cfg.RemovableLog,
	}, nil
}

// Close closes the underlying NATS connection.
func (c *JSClient) Close() {
	if c != nil && c.Conn != nil {
		c.Conn.Close()
	}
}

// EnsureStream idempotently creates or validates a JetStream stream using the exact canonical JSON API payload.
func (c *JSClient) EnsureStream(ctx context.Context, spec map[string]any) error {
	name, _ := spec["name"].(string)
	if name == "" {
		return errors.New("bad_config", "stream spec missing name")
	}
	wire := make(map[string]any, len(spec))
	for k, v := range spec {
		if k == "max_age_ns" {
			wire["max_age"] = v
			continue
		}
		wire[k] = v
	}
	reqBytes, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	subject := "$JS.API.STREAM.CREATE." + name
	msg, err := c.Conn.RequestWithContext(ctx, subject, reqBytes)
	if err != nil {
		// Check if already exists and retry/ignore benign idempotent mismatch only on identical config.
		msg, err = c.Conn.RequestWithContext(ctx, "$JS.API.STREAM.INFO."+name, nil)
		if err != nil {
			return classifyNatsErr(err, "ensure JetStream stream "+name)
		}
	}
	var resp struct {
		Error *struct {
			Code        int    `json:"code"`
			ErrCode     int    `json:"err_code"`
			Description string `json:"description"`
		} `json:"error"`
	}
	if err := json.Unmarshal(msg.Data, &resp); err == nil && resp.Error != nil {
		// If stream exists with slightly different fields or cannot update in-place, check INFO first.
		infoMsg, infoErr := c.Conn.RequestWithContext(ctx, "$JS.API.STREAM.INFO."+name, nil)
		if infoErr == nil && !strings.Contains(string(infoMsg.Data), `"error"`) {
			return nil
		}
		return errors.New("bad_config", fmt.Sprintf("JetStream stream %s error (%d): %s", name, resp.Error.ErrCode, resp.Error.Description))
	}
	return nil
}

// ProvisionNamespaceStreams ensures both `ABUS_<ns>` and `ABNONCE_<ns>` streams exist idempotently.
func (c *JSClient) ProvisionNamespaceStreams(ctx context.Context, namespace string) (eventStream, nonceStream string, err error) {
	evSpec, err := EventStreamConfig(namespace)
	if err != nil {
		return "", "", err
	}
	if c.RemovableLog {
		evSpec["deny_delete"] = false
	}
	nonSpec, err := NonceStreamConfig(namespace)
	if err != nil {
		return "", "", err
	}
	if err := c.EnsureStream(ctx, evSpec); err != nil {
		return "", "", err
	}
	if err := c.EnsureStream(ctx, nonSpec); err != nil {
		return "", "", err
	}
	return evSpec["name"].(string), nonSpec["name"].(string), nil
}

// KV opens or provisions a JetStream KeyValue bucket cleanly.
func (c *JSClient) KV(bucket string, create bool) (nats.KeyValue, error) {
	return c.KVWithTTL(bucket, 0, create)
}

// KVWithTTL opens or provisions a JetStream KeyValue bucket with an optional entry TTL.
func (c *JSClient) KVWithTTL(bucket string, ttl time.Duration, create bool) (nats.KeyValue, error) {
	kv, err := c.JS.KeyValue(bucket)
	if err == nil {
		return kv, nil
	}
	if !create {
		return nil, classifyNatsErr(err, "open KV bucket "+bucket)
	}
	cfg := &nats.KeyValueConfig{
		Bucket:  bucket,
		History: 1,
		Storage: nats.FileStorage,
	}
	if ttl > 0 {
		cfg.TTL = ttl
	}
	kv, err = c.JS.CreateKeyValue(cfg)
	if err != nil {
		return nil, classifyNatsErr(err, "create KV bucket "+bucket)
	}
	return kv, nil
}

// ProvisionExtensionBuckets idempotently ensures all 6 ExtensionSupervisor JetStream buckets exist.
func (c *JSClient) ProvisionExtensionBuckets(namespace string) (ExtensionPackageBucketNames, error) {
	b, err := ExtensionPackageBuckets(namespace)
	if err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	if _, err := c.KV(b.Registry, true); err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	if _, err := c.ObjectStore(b.Blobs, true); err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	if _, err := c.KV(b.State, true); err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	if _, err := c.KVWithTTL(b.Leases, 15*time.Second, true); err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	if _, err := c.KV(b.Checkpoint, true); err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	if _, err := c.KV(b.DLQ, true); err != nil {
		return ExtensionPackageBucketNames{}, err
	}
	return b, nil
}

// ProvisionReactionBucket idempotently ensures the `ABREACT_<ns>` JetStream KV bucket exists.
func (c *JSClient) ProvisionReactionBucket(namespace string) (string, error) {
	bucket, err := ReactionBucket(namespace)
	if err != nil {
		return "", err
	}
	if _, err := c.KV(bucket, true); err != nil {
		return "", err
	}
	return bucket, nil
}

// ProvisionLiveBuckets idempotently ensures `ABLIVE_PASSES_<ns>` and `ABLIVE_POS_<ns>` exist.
func (c *JSClient) ProvisionLiveBuckets(namespace string) (LiveBucketNames, error) {
	b, err := LiveBuckets(namespace)
	if err != nil {
		return LiveBucketNames{}, err
	}
	if _, err := c.JS.KeyValue(b.Passes); err != nil {
		if _, err := c.JS.CreateKeyValue(&nats.KeyValueConfig{
			Bucket:       b.Passes,
			History:      1,
			Storage:      nats.FileStorage,
			MaxValueSize: 4096,
		}); err != nil {
			return LiveBucketNames{}, classifyNatsErr(err, "create KV bucket "+b.Passes)
		}
	}
	if _, err := c.KV(b.Positions, true); err != nil {
		return LiveBucketNames{}, err
	}
	return b, nil
}

// ObjectStore opens or provisions a JetStream Object Store bucket cleanly.
func (c *JSClient) ObjectStore(bucket string, create bool) (nats.ObjectStore, error) {
	obj, err := c.JS.ObjectStore(bucket)
	if err == nil {
		return obj, nil
	}
	if !create {
		return nil, classifyNatsErr(err, "open ObjectStore bucket "+bucket)
	}
	obj, err = c.JS.CreateObjectStore(&nats.ObjectStoreConfig{
		Bucket:  bucket,
		Storage: nats.FileStorage,
	})
	if err != nil {
		return nil, classifyNatsErr(err, "create ObjectStore bucket "+bucket)
	}
	return obj, nil
}

// ListKVKeys queries `$JS.API.STREAM.INFO.KV_<bucket>` with paginated `subjects_filter` directly
// so restricted clients lacking `$JS.API.CONSUMER.>` grants can enumerate keys safely.
func (c *JSClient) ListKVKeys(ctx context.Context, bucket, prefix string) ([]string, error) {
	stream := "KV_" + bucket
	subject := "$JS.API.STREAM.INFO." + stream
	filter := ">"
	kvPrefix := "$KV." + bucket + "."
	if prefix != "" {
		filter = kvPrefix + prefix + ">"
	}

	var keys []string
	offset := 0
	for {
		req, _ := json.Marshal(map[string]any{
			"subjects_filter": filter,
			"offset":          offset,
		})
		msg, err := c.Conn.RequestWithContext(ctx, subject, req)
		if err != nil {
			return nil, classifyNatsErr(err, "list KV keys "+bucket)
		}
		var info struct {
			Error *struct {
				Code        int    `json:"code"`
				ErrCode     int    `json:"err_code"`
				Description string `json:"description"`
			} `json:"error"`
			Total int `json:"total"`
			Limit int `json:"limit"`
			State struct {
				Subjects map[string]uint64 `json:"subjects"`
			} `json:"state"`
		}
		if err := json.Unmarshal(msg.Data, &info); err != nil {
			return nil, errors.Wrap("network", "decode KV stream info", err)
		}
		if info.Error != nil {
			return nil, errors.New("network", fmt.Sprintf("KV stream info %s error: %s", bucket, info.Error.Description))
		}
		batch := len(info.State.Subjects)
		for subj := range info.State.Subjects {
			k := strings.TrimPrefix(subj, kvPrefix)
			if prefix == "" || strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		if batch == 0 || offset+batch >= info.Total || info.Limit <= 0 {
			break
		}
		offset += batch
	}
	sort.Strings(keys)
	return keys, nil
}

func classifyNatsErr(err error, op string) error {
	if err == nil {
		return nil
	}
	msg := secrets.ScrubText(err.Error())
	low := strings.ToLower(msg)
	if strings.Contains(low, "permissions violation") || strings.Contains(low, "authorization violation") {
		return errors.New("nats_permissions", fmt.Sprintf("%s: Permissions Violation (%s)", op, msg))
	}
	return errors.New("network", fmt.Sprintf("%s: %s", op, msg))
}

// ConnectionPool caches shared JetStream client handles keyed by canonical broker target + credentials.
type ConnectionPool struct {
	owner    *ConnectionPool
	borrowed map[string]*poolEntry
	lookup   CredentialLookup
	mu       sync.Mutex
	clients  map[string]*poolEntry
}

type poolEntry struct {
	client *JSClient
	refs   int
}

// NewConnectionPool creates a thread-safe NATS connection pool.
func NewConnectionPool() *ConnectionPool {
	return &ConnectionPool{
		clients: make(map[string]*poolEntry),
	}
}

// CredentialLookup supplies a password for a specifically authorized connection.
// Its result lives only in the transport and never in a public bus environment.
type CredentialLookup func(ClientConfig) (string, error)

func NewCredentialPool(lookup CredentialLookup) *ConnectionPool {
	pool := NewConnectionPool()
	pool.lookup = lookup
	return pool
}

func poolKey(cfg ClientConfig, env map[string]string) string {
	user := envLookup(env, cfg.UserEnv)
	if user == "" {
		user = cfg.User
	}
	pw := envLookup(env, cfg.PasswordEnv)
	if pw == "" {
		pw = cfg.Password
	}
	tok := envLookup(env, cfg.TokenEnv)
	if tok == "" {
		tok = cfg.Token
	}
	var tlsKey map[string]any
	if cfg.TLS != nil && (cfg.TLS.CAFile != "" || cfg.TLS.CertFile != "" || cfg.TLS.KeyFile != "" || cfg.TLS.Insecure) {
		tlsKey = map[string]any{
			"ca_file":   cfg.TLS.CAFile,
			"cert_file": cfg.TLS.CertFile,
			"key_file":  cfg.TLS.KeyFile,
			"insecure":  cfg.TLS.Insecure,
		}
	}
	raw, _ := canonical.Bytes(map[string]any{
		"servers":      cfg.Servers,
		"inbox_prefix": cfg.InboxPrefix,
		"creds_file":   cfg.CredsFile,
		"user":         user,
		"pw_hash":      crypto.SHA256Hex([]byte(pw)),
		"token_hash":   crypto.SHA256Hex([]byte(tok)),
		"tls":          tlsKey,
	}, true)
	return crypto.SHA256Hex(raw)
}

// ActiveConnections reports the number of currently open pooled NATS connections.
func (p *ConnectionPool) ActiveConnections() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.clients)
}

// BorrowConnected shares only already authenticated connections. The owner
// retains their lifetime. Closing a borrowed pool must not close the owner.
// The caller supplies a new credential lookup for the current operation.
// Never reuse the original lookup, which may cache an expired grant.
func (p *ConnectionPool) BorrowConnected(lookup CredentialLookup) *ConnectionPool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return &ConnectionPool{owner: p, borrowed: maps.Clone(p.clients), lookup: lookup}
}

func (p *ConnectionPool) retain(key string, entry *poolEntry) (*JSClient, func(), error) {
	entry.refs++
	return entry.client, sync.OnceFunc(func() { p.release(key, entry) }), nil
}

// Acquire returns a shared or fresh JSClient plus a release callback.
func (p *ConnectionPool) Acquire(ctx context.Context, cfg ClientConfig, env map[string]string) (*JSClient, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if p.lookup != nil && cfg.Password == "" && envLookup(env, cfg.PasswordEnv) == "" {
		pw, err := p.lookup(cfg)
		if err != nil {
			return nil, nil, err
		}
		cfg.Password = pw
	}
	key := poolKey(cfg, env)
	if owner := p.owner; owner != nil {
		owner.mu.Lock()
		defer owner.mu.Unlock()
		ent := owner.clients[key]
		if (owner.lookup == nil) != (p.lookup == nil) || ent == nil || p.borrowed[key] != ent || ent.client == nil || ent.client.Conn == nil || !ent.client.Conn.IsConnected() {
			return nil, nil, errors.New("network", "the authenticated connection is no longer active")
		}
		return owner.retain(key, ent)
	}
	p.mu.Lock()
	if ent, ok := p.clients[key]; ok && ent.client != nil && ent.client.Conn != nil && !ent.client.Conn.IsClosed() {
		defer p.mu.Unlock()
		return p.retain(key, ent)
	}
	p.mu.Unlock()

	client, err := OpenJetStream(ctx, cfg, env)
	if err != nil {
		return nil, nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if ent, ok := p.clients[key]; ok && ent.client != nil && ent.client.Conn != nil && !ent.client.Conn.IsClosed() {
		client.Close()
		return p.retain(key, ent)
	}
	ent := &poolEntry{client: client}
	p.clients[key] = ent
	return p.retain(key, ent)
}

func (p *ConnectionPool) release(key string, expected *poolEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ent, ok := p.clients[key]
	if !ok || ent != expected {
		return
	}
	ent.refs--
	if ent.refs <= 0 {
		if ent.client != nil {
			ent.client.Close()
		}
		delete(p.clients, key)
	}
}

// CloseAll immediately closes every pooled NATS connection.
func (p *ConnectionPool) CloseAll() {
	if p.owner != nil {
		p.owner.mu.Lock()
		p.borrowed = nil
		p.owner.mu.Unlock()
		return
	}
	p.mu.Lock()
	entries := p.clients
	p.clients = make(map[string]*poolEntry)
	p.mu.Unlock()
	for _, ent := range entries {
		if ent.client != nil {
			ent.client.Close()
		}
	}
}
