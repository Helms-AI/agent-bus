package natsutil

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func coverageBroker(t *testing.T) ClientConfig {
	t.Helper()
	broker, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(broker.Shutdown)
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("disposable broker failed to start")
	}
	return ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: "coverage-room", TimeoutMS: 1000}
}

func TestJetStreamProvisioningAndFilteredKeys(t *testing.T) {
	cfg := coverageBroker(t)
	client, err := OpenJetStream(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	ctx := t.Context()
	for range 2 {
		event, nonce, err := client.ProvisionNamespaceStreams(ctx, cfg.Namespace)
		if err != nil || event != "ABUS_coverage-room" || nonce != "ABNONCE_coverage-room" {
			t.Fatalf("provision namespace = %q, %q, %v", event, nonce, err)
		}
	}
	if _, _, err := client.ProvisionNamespaceStreams(ctx, "bad namespace"); err == nil {
		t.Fatal("invalid namespace was accepted")
	}
	if _, err := client.KV("FIXTURE_MISSING", false); err == nil {
		t.Fatal("read-only KV open provisioned a missing bucket")
	}
	if _, err := client.ObjectStore("FIXTURE_MISSING", false); err == nil {
		t.Fatal("read-only object-store open provisioned a missing bucket")
	}
	var buckets ExtensionPackageBucketNames
	for range 2 {
		buckets, err = client.ProvisionExtensionBuckets(cfg.Namespace)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{buckets.Registry, buckets.State, buckets.Leases, buckets.Checkpoint, buckets.DLQ} {
		kv, err := client.KV(name, false)
		if err != nil {
			t.Fatal(err)
		}
		status, err := kv.Status()
		if err != nil {
			t.Fatal(err)
		}
		want := time.Duration(0)
		if name == buckets.Leases {
			want = 15 * time.Second
		}
		if status.TTL() != want {
			t.Fatalf("%s TTL = %v, want %v", name, status.TTL(), want)
		}
	}
	objects, err := client.ObjectStore(buckets.Blobs, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := objects.PutString("fixture", "blob body"); err != nil {
		t.Fatal(err)
	}
	if body, err := objects.GetString("fixture"); err != nil || body != "blob body" {
		t.Fatalf("stored blob = %q (%v)", body, err)
	}

	bucket, err := client.ProvisionReactionBucket(cfg.Namespace)
	if err != nil || bucket != "ABREACT_coverage-room" {
		t.Fatalf("provision reaction bucket = %q (%v)", bucket, err)
	}
	rows, err := client.KV(bucket, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"room.a", "room.b", "other.c"} {
		if _, err := rows.Put(key, []byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"", []string{"other.c", "room.a", "room.b"}},
		{"room.", []string{"room.a", "room.b"}},
		{"unused.", nil},
	} {
		got, err := client.ListKVKeys(ctx, bucket, tc.prefix)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("keys for %q = %v (%v), want %v", tc.prefix, got, err, tc.want)
		}
	}
	if _, err := client.ListKVKeys(ctx, "FIXTURE_MISSING", ""); !buserr.HasCode(err, "network") {
		t.Fatalf("missing stream error = %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := client.ListKVKeys(canceled, bucket, ""); !buserr.HasCode(err, "network") {
		t.Fatalf("canceled stream request error = %v", err)
	}
}

func TestCredentialPoolReferenceLifecycle(t *testing.T) {
	cfg := coverageBroker(t)
	pool := NewConnectionPool()
	t.Cleanup(pool.CloseAll)
	first, releaseFirst, err := pool.Acquire(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, releaseSecond, err := pool.Acquire(t.Context(), cfg, nil)
	if err != nil || first != second || pool.ActiveConnections() != 1 {
		t.Fatalf("identical config did not reuse the broker connection: %v", err)
	}
	releaseFirst()
	if first.Conn.IsClosed() || pool.ActiveConnections() != 1 {
		t.Fatal("releasing one handle closed the other")
	}
	releaseSecond()
	if !first.Conn.IsClosed() || pool.ActiveConnections() != 0 {
		t.Fatal("last release retained the broker connection")
	}
	third, releaseThird, err := pool.Acquire(t.Context(), cfg, nil)
	if err != nil || third == first {
		t.Fatalf("released broker handle was reused: %v", err)
	}
	pool.CloseAll()
	releaseThird()
	if !third.Conn.IsClosed() || pool.ActiveConnections() != 0 {
		t.Fatal("CloseAll did not retire the outstanding handle")
	}
	var nilPool *ConnectionPool
	if nilPool.ActiveConnections() != 0 {
		t.Fatal("nil pool reports active connections")
	}

	denied := errors.New("fixture credential unavailable")
	credentialPool := NewCredentialPool(func(got ClientConfig) (string, error) {
		if !slices.Equal(got.Servers, cfg.Servers) {
			t.Fatalf("credential lookup got another endpoint: %v", got.Servers)
		}
		return "", denied
	})
	t.Cleanup(credentialPool.CloseAll)
	if client, release, err := credentialPool.Acquire(t.Context(), cfg, nil); client != nil || release != nil || !errors.Is(err, denied) {
		t.Fatalf("credential failure bypassed lookup: %v", err)
	}
	cfg.TLS = &TLSClientConfig{CAFile: filepath.Join(t.TempDir(), "missing.pem")}
	if _, err := OpenJetStream(t.Context(), cfg, nil); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("missing fixture CA error = %v", err)
	}
}

func TestNatsValidationPreservesStructuredErrors(t *testing.T) {
	for _, tc := range []struct {
		raw string
		seq uint64
		ok  bool
	}{
		{CursorFor(924), 924, true},
		{"", 0, false},
		{"not-a-sequence", 0, false},
	} {
		seq, ok := ParseCursor(tc.raw)
		if seq != tc.seq || ok != tc.ok {
			t.Errorf("ParseCursor(%q) = %d, %v", tc.raw, seq, ok)
		}
	}
	subject, err := ExtensionControlSubject("review", "worker", "status")
	if err != nil || subject != "review.ext.ctrl.worker.status" {
		t.Fatalf("control subject = %q (%v)", subject, err)
	}
	wildcard, err := ExtensionControlWildcard("review")
	if err != nil || wildcard != "review.ext.ctrl.*.*" {
		t.Fatalf("control wildcard = %q (%v)", wildcard, err)
	}
	if _, err := ExtensionControlSubject("review", "invalid.name", "status"); !buserr.HasCode(err, "usage") {
		t.Fatalf("invalid segment error = %v", err)
	}
	if _, err := ExtensionControlWildcard("bad namespace"); err == nil {
		t.Fatal("invalid control namespace was accepted")
	}
	if got := classifyNatsErr(nats.ErrAuthorization, "connect"); !buserr.HasCode(got, "nats_permissions") {
		t.Fatalf("broker authorization error lost its code: %v", got)
	}
	if err := classifyNatsErr(nil, "connect"); err != nil {
		t.Fatalf("successful broker operation produced an error: %v", err)
	}
}

func TestLateReleaseCannotCloseTheReplacementConnection(t *testing.T) {
	cfg := coverageBroker(t)
	pool := NewConnectionPool()
	t.Cleanup(pool.CloseAll)
	previous, releasePrevious, err := pool.Acquire(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	previous.Close()
	current, releaseCurrent, err := pool.Acquire(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseCurrent()
	releasePrevious()
	if current.Conn.IsClosed() || pool.ActiveConnections() != 1 {
		t.Fatal("closing an obsolete reader disconnected the active subscription")
	}
}

func TestBorrowedConnectionsStayWithTheirAuthenticatedSession(t *testing.T) {
	cfg := coverageBroker(t)
	owner := NewConnectionPool()
	t.Cleanup(owner.CloseAll)
	client, release, err := owner.Acquire(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	view := owner.BorrowConnected(nil)
	same, done, err := view.Acquire(t.Context(), cfg, nil)
	if err != nil || same != client {
		t.Fatal("did not reuse the live connection", err)
	}
	done()
	done()
	if client.Conn.IsClosed() {
		t.Fatal("duplicate cleanup disconnected the client")
	}
	other := cfg
	other.User = "different-operator"
	if _, _, err := view.Acquire(t.Context(), other, nil); err == nil {
		t.Fatal("borrowed a connection across users")
	}
	owner.CloseAll()
	if _, _, err := view.Acquire(t.Context(), cfg, nil); err == nil {
		t.Fatal("readback redialed after shutdown")
	}
	_, finish, err := owner.Acquire(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if _, _, err := view.Acquire(t.Context(), cfg, nil); err == nil {
		t.Fatal("stale readback acquired a replacement session")
	}
}

func TestBorrowRequiresCurrentGrant(t *testing.T) {
	cfg := coverageBroker(t)
	cfg.User = "paired"
	cfg.PasswordEnv = "TEST_GRANT"
	grant := func(ClientConfig) (string, error) { return "test-only", nil }
	owner := NewCredentialPool(grant)
	t.Cleanup(owner.CloseAll)
	env := map[string]string{}
	client, release, err := owner.Acquire(t.Context(), cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	current := false
	same, done, err := owner.BorrowConnected(func(c ClientConfig) (string, error) {
		current = true
		return grant(c)
	}).Acquire(t.Context(), cfg, env)
	if err != nil || same != client || !current {
		t.Fatal("did not verify current grant", err)
	}
	done()
	for _, lookup := range []CredentialLookup{
		nil,
		func(ClientConfig) (string, error) { return "", errors.New("revoked") },
		func(ClientConfig) (string, error) { return "rotated", nil },
	} {
		if _, _, err := owner.BorrowConnected(lookup).Acquire(t.Context(), cfg, env); err == nil {
			t.Fatal("borrowed without a matching current grant")
		}
	}
}
