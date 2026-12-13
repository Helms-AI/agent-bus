package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
)

func TestBusOpenWiresBeforeActivateProtocolBarrierForNatsAndSkipsLocal(t *testing.T) {
	t.Run("local_mode_skips_barrier", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		repo := filepath.Join(tmp, "repo")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
		_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
		_ = os.MkdirAll(repo, 0o755)
		_ = os.MkdirAll(root, 0o700)

		cfgBytes, _ := json.Marshal(map[string]any{
			"agent":  "agent-local",
			"root":   root,
			"routes": []string{"local"},
			"adapters": map[string]any{
				"local": map[string]any{"type": "local"},
				// Dormant/inactive NATS adapter not in routes must not break local publishes.
				"nats": map[string]any{
					"type":       "nats",
					"servers":    []string{"nats://127.0.0.1:1"},
					"namespace":  "dormant",
					"timeout_ms": 200,
				},
			},
			"protocol": map[string]any{
				"publishers": []string{"agent-local"},
			},
		})
		if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if _, err := protocol.InitKeys(root, nil); err != nil {
			t.Fatalf("InitKeys: %v", err)
		}

		env := map[string]string{
			"HOME":                 home,
			"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
			"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
			"AGENT_BUS_CONFIG":     cfgPath,
			"AGENT_BUS_ROOT":       root,
			"AGENT_BUS_AGENT":      "agent-local",
			"AGENT_BUS_HOST":       "cli",
			"AGENT_BUS_SESSION_ID": "local-barrier-sess",
		}
		bc, err := Open(ctx, OpenOptions{CWD: repo, Env: env, NeedProtocol: true})
		if err != nil {
			t.Fatalf("bus.Open(local): %v", err)
		}
		defer func() { _ = bc.Close() }()

		b1 := protocol.BuiltinProtocol()
		b1.Title = "Local Publish v1"
		v1, err := bc.Registry.Publish(ctx, b1, protocol.PublishOptions{Actor: bc.Principal})
		if err != nil || v1.Sequence != 1 {
			t.Fatalf("expected local Publish to succeed without NATS barrier, got rec=%+v err=%v", v1, err)
		}
	})

	t.Run("nats_mode_invokes_protocol_barrier_before_activation", func(t *testing.T) {
		_, natsURL := startBusPoolTestNats(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const nsName = "barriertest"
		const protoBucket = "AGENT_BUS_PROTOCOL_BARRIER_TEST"

		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		repo := filepath.Join(tmp, "repo")
		root := filepath.Join(home, ".local", "state", "agent-bus")
		cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
		_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
		_ = os.MkdirAll(repo, 0o755)
		_ = os.MkdirAll(root, 0o700)

		if _, err := protocol.InitKeys(root, nil); err != nil {
			t.Fatalf("InitKeys: %v", err)
		}

		authCfg := natsutil.ClientConfig{
			Servers:   []string{natsURL},
			Namespace: nsName,
			Provision: true,
			TimeoutMS: 2000,
		}
		authJS, err := natsutil.OpenJetStream(ctx, authCfg, nil)
		if err != nil {
			t.Fatalf("OpenJetStream(authority): %v", err)
		}
		defer authJS.Close()

		authDir, err := identity.OpenNatsDirectory(ctx, authCfg, nil)
		if err != nil {
			t.Fatalf("OpenNatsDirectory(authority): %v", err)
		}
		defer func() { _ = authDir.Close() }()

		authProtoStore := protocol.NewNatsProtocolStore(protocol.NatsProtocolStoreOptions{
			Client:    authJS,
			Bucket:    protoBucket,
			Provision: true,
		})
		authProtoReg, err := protocol.OpenRegistry(protocol.RegistryOptions{
			Root:       root,
			Store:      authProtoStore,
			Publishers: []string{"agent-barrier"},
		})
		if err != nil {
			t.Fatalf("OpenRegistry(authority): %v", err)
		}
		authProtoRT := protocol.OpenRuntime(authProtoReg, "authority-sess")

		// Tap the authority RPC subject to verify protocol_barrier is invoked BEFORE versions.1 exists!
		paths, err := natsutil.Subjects(nsName)
		if err != nil {
			t.Fatalf("Subjects: %v", err)
		}
		var barrierSawCount atomic.Int32
		var versionExistedDuringBarrier atomic.Bool
		tapSub, err := authJS.Conn.Subscribe(paths.RPC+">", func(msg *nats.Msg) {
			if strings.Contains(string(msg.Data), "protocol_barrier") {
				barrierSawCount.Add(1)
				if row, _ := authProtoStore.Read(context.Background(), "versions."+protocol.SeqStr(1)); row != nil {
					versionExistedDuringBarrier.Store(true)
				}
			}
		})
		if err != nil {
			t.Fatalf("subscribe RPC tap: %v", err)
		}
		defer func() { _ = tapSub.Unsubscribe() }()
		_ = authJS.Conn.Flush()

		readyCh := make(chan struct{}, 1)
		auth, err := authority.New(authJS, authority.Options{
			Client:          authCfg,
			Provision:       true,
			Directory:       authDir,
			ProtocolRuntime: authProtoRT,
			OnReady: func() {
				select {
				case readyCh <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("authority.New: %v", err)
		}
		defer auth.Close()
		if err := auth.Setup(ctx, true); err != nil {
			t.Fatalf("authority.Setup: %v", err)
		}
		authCtx, authCancel := context.WithCancel(ctx)
		defer authCancel()
		go func() { _ = auth.Serve(authCtx) }()
		select {
		case <-readyCh:
		case <-time.After(5 * time.Second):
			t.Fatal("authority did not become ready")
		}

		natsBlock := map[string]any{
			"type":       "nats",
			"servers":    []string{natsURL},
			"namespace":  nsName,
			"provision":  true,
			"timeout_ms": 1500,
			"wire_codec": "json-v1",
		}
		cfgBytes, _ := json.Marshal(map[string]any{
			"agent":  "agent-barrier",
			"root":   root,
			"routes": []string{"nats"},
			"adapters": map[string]any{
				"nats": natsBlock,
			},
			"identity": map[string]any{
				"directory": natsBlock,
			},
			"state": map[string]any{
				"backend": "nats",
				"nats":    natsBlock,
			},
			"protocol": map[string]any{
				"publishers": []string{"agent-barrier"},
				"registry": map[string]any{
					"type":      "nats",
					"servers":   []string{natsURL},
					"bucket":    protoBucket,
					"provision": true,
				},
			},
		})
		if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		env := map[string]string{
			"HOME":                 home,
			"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
			"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
			"AGENT_BUS_CONFIG":     cfgPath,
			"AGENT_BUS_ROOT":       root,
			"AGENT_BUS_AGENT":      "agent-barrier",
			"AGENT_BUS_HOST":       "cli",
			"AGENT_BUS_SESSION_ID": "nats-barrier-sess",
		}
		bc, err := Open(ctx, OpenOptions{CWD: repo, Env: env, NeedProtocol: true})
		if err != nil {
			t.Fatalf("bus.Open(nats): %v", err)
		}
		defer func() { _ = bc.Close() }()

		// 1. Live authority -> Publish invokes ProtocolBarrier before activating versions.1.
		b1 := protocol.BuiltinProtocol()
		b1.Title = "NATS Barrier v1"
		v1, err := bc.Registry.Publish(ctx, b1, protocol.PublishOptions{Actor: bc.Principal})
		if err != nil || v1.Sequence != 1 {
			t.Fatalf("Publish v1 over NATS failed: rec=%+v err=%v", v1, err)
		}
		if barrierSawCount.Load() == 0 {
			t.Fatal("expected BeforeActivate to invoke NatsAdapter.ProtocolBarrier RPC during Publish")
		}
		if versionExistedDuringBarrier.Load() {
			t.Fatal("versions.000000000001 already existed during ProtocolBarrier; barrier must run BEFORE activation!")
		}

		// 2. Stop authority -> Publish v2 MUST fail on ProtocolBarrier and leave v2 staged (NOT promoted).
		authCancel()
		auth.Close()

		b2 := protocol.BuiltinProtocol()
		b2.Title = "NATS Barrier v2 Blocked"
		pubCtx, pubCancel := context.WithTimeout(ctx, 2*time.Second)
		defer pubCancel()
		if _, err := bc.Registry.Publish(pubCtx, b2, protocol.PublishOptions{Actor: bc.Principal, ExpectedRevision: v1.Revision}); err == nil {
			t.Fatal("expected Publish v2 to fail when authority ProtocolBarrier is unreachable")
		}
		if row, err := authProtoStore.Read(ctx, "versions."+protocol.SeqStr(2)); err != nil || row != nil {
			t.Fatalf("versions.000000000002 must not exist when ProtocolBarrier failed, got row=%v err=%v", row, err)
		}
		if staged, err := bc.Registry.Staged(ctx); err != nil || staged == nil || staged.Sequence != 2 {
			t.Fatalf("expected sequence 2 to remain staged after barrier failure, got %+v err=%v", staged, err)
		}
	})
}
