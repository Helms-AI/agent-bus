package protocol

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func startProtocolTestNats(t *testing.T) (string, func()) {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	return ns.ClientURL(), ns.Shutdown
}

func TestNatsProtocolStoreConformanceAndRegistry(t *testing.T) {
	url, stopBroker := startProtocolTestNats(t)
	defer stopBroker()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	bucket := "TEST_PROTOCOL_" + strings.ReplaceAll(strings.TrimPrefix(url, "nats://127.0.0.1:"), ":", "_")
	cfg := natsutil.ClientConfig{
		Servers:   []string{url},
		Bucket:    bucket,
		Provision: true,
	}
	sA := NewNatsProtocolStore(NatsProtocolStoreOptions{ClientConfig: cfg})
	defer func() { _ = sA.Close() }()
	sB := NewNatsProtocolStore(NatsProtocolStoreOptions{ClientConfig: cfg})
	defer func() { _ = sB.Close() }()

	if sA.Type() != "nats" {
		t.Fatalf("expected type nats, got %s", sA.Type())
	}

	// Invalid key & oversized value
	if _, err := sA.Read(ctx, "versions.1"); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("expected protocol_invalid, got %v", err)
	}
	big := map[string]any{"pad": strings.Repeat("x", ProtocolRecordLimit)}
	if _, err := sA.Create(ctx, "versions."+SeqStr(9), big); !buserr.HasCode(err, "protocol_too_large") {
		t.Fatalf("expected protocol_too_large, got %v", err)
	}

	// Concurrent Create CAS: exactly 1 writer wins
	const n = 6
	var wg sync.WaitGroup
	wins := make([]bool, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			st := sA
			if i%2 == 1 {
				st = sB
			}
			ok, err := st.Create(ctx, "versions."+SeqStr(2), map[string]any{"writer": i})
			if err != nil {
				t.Errorf("concurrent create error: %v", err)
			}
			wins[i] = ok
		}()
	}
	wg.Wait()
	winCount := 0
	for _, w := range wins {
		if w {
			winCount++
		}
	}
	if winCount != 1 {
		t.Fatalf("expected 1 winning Create across concurrent NatsProtocolStore handles, got %d (%v)", winCount, wins)
	}

	// Subscribe wakeup + Receipt & ReceiptKeys
	var woke atomic.Int32
	unsub, err := sB.Subscribe(ctx, func() { woke.Add(1) })
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer unsub()

	ok, err := sA.Create(ctx, "versions."+SeqStr(3), map[string]any{"seq": 3})
	if err != nil || !ok {
		t.Fatalf("Create versions.3: ok=%v err=%v", ok, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && woke.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if woke.Load() == 0 {
		t.Fatal("Subscribe did not wake on NatsProtocolStore Create")
	}

	rKey := "receipts." + strings.Repeat("a", 64) + "." + SeqStr(1)
	res1, err := sA.Receipt(ctx, rKey, map[string]any{"status": "delivered"}, func(oldVal, _ map[string]any) bool {
		return oldVal["status"] == "delivered"
	})
	if err != nil || res1["status"] != "delivered" {
		t.Fatalf("first Receipt: %v %+v", err, res1)
	}
	res2, err := sB.Receipt(ctx, rKey, map[string]any{"status": "loaded"}, func(oldVal, _ map[string]any) bool {
		return oldVal["status"] == "delivered"
	})
	if err != nil || res2["status"] != "delivered" {
		t.Fatalf("second Receipt should preserve delivered: %v %+v", err, res2)
	}
	keys, err := sA.ReceiptKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0] != rKey {
		t.Fatalf("ReceiptKeys mismatch: %v %v", err, keys)
	}

	// OpenRegistry wired via ProtoConfig registry.type="nats"
	protoRoot := t.TempDir()
	_, err = InitKeys(protoRoot, nil)
	if err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	regBucket := bucket + "_REG"
	reg, err := OpenRegistry(RegistryOptions{
		Root:       protoRoot,
		Publishers: []string{"admin"},
		ProtoConfig: map[string]any{
			"registry": map[string]any{
				"type":      "nats",
				"servers":   []string{url},
				"bucket":    regBucket,
				"provision": true,
			},
		},
	})
	if err != nil {
		t.Fatalf("OpenRegistry nats: %v", err)
	}
	defer func() { _ = reg.Store().Close() }()

	gen, err := reg.Current(ctx)
	if err != nil || gen.Sequence != 0 {
		t.Fatalf("Current genesis: %v %+v", err, gen)
	}
	b1 := BuiltinProtocol()
	b1.Title = "NATS Store Title"
	v1, err := reg.Publish(ctx, b1, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision})
	if err != nil || v1.Sequence != 1 {
		t.Fatalf("Publish v1 over NatsProtocolStore: %v %+v", err, v1)
	}
}

func TestNatsProtocolAnchorScopedPerBrokerWhilePreservingAntiRewind(t *testing.T) {
	urlA, stopA := startProtocolTestNats(t)
	defer stopA()
	urlB, stopB := startProtocolTestNats(t)
	defer stopB()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Share the SAME state root, SAME publisher keys, and SAME default bucket name across two distinct brokers
	// (e.g. local embedded NATS followed by `agent-bus setup --external-nats <team-broker>`).
	sharedRoot := t.TempDir()
	if _, err := InitKeys(sharedRoot, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}

	openReg := func(servers []string) *Registry {
		t.Helper()
		r, err := OpenRegistry(RegistryOptions{
			Root:       sharedRoot,
			Publishers: []string{"admin"},
			ProtoConfig: map[string]any{
				"registry": map[string]any{
					"type":      "nats",
					"servers":   servers,
					"bucket":    DefaultNatsProtocolBucket,
					"provision": true,
				},
			},
		})
		if err != nil {
			t.Fatalf("OpenRegistry(%v): %v", servers, err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}

	// 1. Publish seq=1 on Broker A -> writes anti-rewind anchor for Broker A.
	regA := openReg([]string{urlA})
	genA, err := regA.Current(ctx)
	if err != nil || genA.Sequence != 0 {
		t.Fatalf("Broker A genesis: %v %+v", err, genA)
	}
	b1 := BuiltinProtocol()
	b1.Title = "Broker A Spec"
	if _, err := regA.Publish(ctx, b1, PublishOptions{Actor: "admin", ExpectedRevision: genA.Revision}); err != nil {
		t.Fatalf("Broker A publish: %v", err)
	}

	// 2. Switching to Broker B (fresh genesis seq=0, same bucket & root) must NOT falsely trip protocol_rewind.
	regB := openReg([]string{urlB})
	genB, err := regB.Current(ctx)
	if err != nil {
		t.Fatalf("Broker B Current should succeed without false protocol_rewind from Broker A, got: %v", err)
	}
	if genB.Sequence != 0 {
		t.Fatalf("expected Broker B genesis seq=0, got %d", genB.Sequence)
	}

	// 3. Reordering server list or normalizing URL casing must produce identical Location() so anti-rewind stays intact.
	s1 := NewNatsProtocolStore(NatsProtocolStoreOptions{
		ClientConfig: natsutil.ClientConfig{
			Servers: []string{"TLS://B.Example.Test:4222/", "tls://a.example.test:4222"},
			Bucket:  DefaultNatsProtocolBucket,
		},
	})
	s2 := NewNatsProtocolStore(NatsProtocolStoreOptions{
		ClientConfig: natsutil.ClientConfig{
			Servers: []string{"tls://a.example.test:4222", "tls://b.example.test:4222"},
			Bucket:  DefaultNatsProtocolBucket,
		},
	})
	if s1.Location() != s2.Location() {
		t.Fatalf("expected canonicalized server list locations to match: %q vs %q", s1.Location(), s2.Location())
	}

	// 4. Anti-rewind on Broker A itself MUST STILL fire if Broker A's bucket is wiped back to seq=0.
	jsA, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{urlA}}, nil)
	if err != nil {
		t.Fatalf("OpenJetStream(A): %v", err)
	}
	defer jsA.Close()
	if err := jsA.JS.DeleteKeyValue(DefaultNatsProtocolBucket); err != nil {
		t.Fatalf("DeleteKeyValue(A): %v", err)
	}
	regARewound := openReg([]string{urlA})
	if _, err := regARewound.Current(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("expected protocol_rewind when same Broker A is wiped back to seq=0, got %v", err)
	}
}
