package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

type provisionedBackendFixture struct {
	Type      string   `json:"type"`
	Servers   []string `json:"servers,omitempty"`
	Namespace string   `json:"namespace,omitempty"`
	Bucket    string   `json:"bucket,omitempty"`
	Provision bool     `json:"provision"`
}

type provisionedIdentityFixture struct {
	Directory provisionedBackendFixture `json:"directory"`
}

type provisionedProtocolFixture struct {
	Registry provisionedBackendFixture `json:"registry"`
}

type scopedProvisionFixture struct {
	Agent    string                               `json:"agent"`
	Adapters map[string]provisionedBackendFixture `json:"adapters"`
	Identity provisionedIdentityFixture           `json:"identity"`
	Protocol provisionedProtocolFixture           `json:"protocol"`
}

func newServiceProvisionBroker(t *testing.T, jetStream bool) *server.Server {
	t.Helper()
	broker, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: jetStream, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(broker.Shutdown)
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("disposable service broker failed to start")
	}
	return broker
}

func TestServiceProvisionsConfiguredDirectoryAndProtocolBuckets(t *testing.T) {
	broker := newServiceProvisionBroker(t, true)
	dir := t.TempDir()
	conf, root := filepath.Join(dir, "config"), filepath.Join(dir, "runtime")
	const namespace = "provision-scope"
	base := provisionedBackendFixture{Type: "nats", Servers: []string{broker.ClientURL()}, Namespace: namespace, Provision: true}
	directory, registry := base, base
	directory.Bucket, registry.Bucket = "FIXTURE_DIRECTORY", "FIXTURE_REGISTRY"
	cfg := scopedProvisionFixture{
		Agent: "fixture", Adapters: map[string]provisionedBackendFixture{"nats": base},
		Identity: provisionedIdentityFixture{Directory: directory}, Protocol: provisionedProtocolFixture{Registry: registry},
	}
	if err := writeJSONAtomic(filepath.Join(conf, "agent-bus", "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{CWD: dir, Root: root, Namespace: namespace, ExternalNATS: broker.ClientURL(),
			Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": conf}}, nil)
	}()
	reaped := false
	t.Cleanup(func() {
		if reaped {
			return
		}
		cancel()
		select {
		case <-done:
		case <-time.After(7 * time.Second):
			t.Error("provisioned worker did not drain")
		}
	})
	desc, healthy := waitForHealthyDescriptor(ctx, root, 7*time.Second, 10*time.Millisecond, bus.ReadServiceDescriptor)
	if !healthy || desc["event_stream"] != "ABUS_"+namespace || desc["nonce_stream"] != "ABNONCE_"+namespace {
		t.Fatalf("worker did not report configured namespace resources: %+v", desc)
	}

	js, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: namespace}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	for _, name := range []string{directory.Bucket, registry.Bucket} {
		bucket, err := js.KV(name, false)
		if err != nil || bucket.Bucket() != name {
			t.Fatalf("service did not provision configured bucket %s: %v", name, err)
		}
	}
	cancel()
	select {
	case err := <-done:
		reaped = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("provisioned worker did not stop")
	}
}

func TestServiceRejectsExternalBrokerWithoutJetStreamBeforeReadiness(t *testing.T) {
	broker := newServiceProvisionBroker(t, false)
	dir := t.TempDir()
	root := filepath.Join(dir, "runtime")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	err := Run(ctx, Options{CWD: dir, Root: root, Namespace: "core-only", ExternalNATS: broker.ClientURL(),
		Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config")},
		// Readiness maps a typed descriptor through legacy JSON. Any notification
		// in this failure case is observable and should fail the test.
		OnReady: func(_ map[string]any) { t.Error("core-only broker reported JetStream readiness") },
	}, nil)
	if !buserr.HasCode(err, "network") || !strings.Contains(err.Error(), "ensure JetStream stream") {
		t.Fatalf("startup hid missing JetStream API: %v", err)
	}
	if desc := bus.ReadServiceDescriptor(root); desc["running"] == true || desc["healthy"] == true {
		t.Fatalf("preflight failure left a healthy status: %+v", desc)
	}
}
