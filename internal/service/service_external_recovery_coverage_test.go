package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

type externalAdapterFixture struct {
	Type      string   `json:"type"`
	Servers   []string `json:"servers"`
	Namespace string   `json:"namespace"`
	Provision bool     `json:"provision"`
}

type externalServiceFixture struct {
	Agent    string                            `json:"agent"`
	Root     string                            `json:"root"`
	Adapters map[string]externalAdapterFixture `json:"adapters"`
}

func TestExternalWorkerRecoversAfterOperatorProvisionsMissingStreams(t *testing.T) {
	broker, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(broker.Shutdown)
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("external fixture broker did not start")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "runtime")
	conf := filepath.Join(dir, "config")
	if err := os.MkdirAll(filepath.Join(conf, "agent-bus"), 0o700); err != nil {
		t.Fatal(err)
	}
	const namespace = "provision-review"
	cfg := externalServiceFixture{
		Agent: "authority", Root: root,
		Adapters: map[string]externalAdapterFixture{
			"nats": {Type: "nats", Namespace: namespace, Servers: []string{broker.ClientURL()}},
		},
	}
	if err := writeJSONAtomic(filepath.Join(conf, "agent-bus", "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, "XDG_CONFIG_HOME": conf, "XDG_STATE_HOME": filepath.Join(dir, "state")}
	options := Options{CWD: dir, Env: env, Root: root, ExternalNATS: broker.ClientURL(),
		Namespace: namespace, DrainTimeout: time.Second}
	js, err := natsutil.OpenJetStream(t.Context(), natsutil.ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: namespace}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)

	runFailed := func(code string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		var logs bytes.Buffer
		if err := Run(ctx, options, &logs); !buserr.HasCode(err, code) {
			t.Fatalf("unprovisioned external service error = %v, want %s, logs:\n%s", err, code, logs.String())
		}
		if !strings.Contains(logs.String(), "external NATS pre-provisioned") {
			t.Fatalf("external service attempted to provision without a grant:\n%s", logs.String())
		}
	}
	runFailed("identity_unavailable")
	if _, err := js.KV(natsutil.DefaultIdentityBucket, true); err != nil {
		t.Fatal(err)
	}
	runFailed("nats_unavailable")
	failed := readFixtureDescriptor(t, root)
	if failed.Running || failed.Healthy || failed.StoppedAt == "" {
		t.Fatalf("worker startup failure left a healthy status: %+v", failed)
	}

	eventStream, _, err := js.ProvisionNamespaceStreams(t.Context(), namespace)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 1)
	// OnReady receives the repository's legacy descriptor JSON projection.
	// The test validates the fields using the typed descriptor on disk.
	options.OnReady = func(_ map[string]any) { ready <- struct{}{} }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, options, nil) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("provisioned worker exited before readiness: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("provisioned worker did not start")
	}
	live := readFixtureDescriptor(t, root)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("external worker did not stop")
	}
	if !live.Healthy || live.Mode != "external" || live.NATSURL != broker.ClientURL() || live.EventStream != eventStream {
		t.Fatalf("external worker lost its recovered broker binding: %+v", live)
	}
	if info, err := js.JS.StreamInfo(eventStream); err != nil || info.Config.Name != eventStream {
		t.Fatalf("service stop shut down or removed an externally owned stream: %+v (%v)", info, err)
	}
}
