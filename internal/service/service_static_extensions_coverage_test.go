package service

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
)

type wiretapStartupFixture struct {
	Type    string `json:"type"`
	Path    string `json:"path"`
	Format  string `json:"format"`
	Enabled bool   `json:"enabled"`
}

type staticWorkerFixture struct {
	Agent      string                           `json:"agent"`
	Extensions map[string]wiretapStartupFixture `json:"extensions"`
}

func TestStaticWorkerIsolatesInvalidAndUnstartableSinks(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	root := filepath.Join(dir, "runtime")
	healthyPath := filepath.Join(dir, "healthy", "audit.ndjson")
	blockedParent := filepath.Join(dir, "occupied-path")
	if err := os.WriteFile(blockedParent, []byte("fixture file"), 0o600); err != nil {
		t.Fatal(err)
	}
	document := staticWorkerFixture{Agent: "fixture", Extensions: map[string]wiretapStartupFixture{
		"healthy": {Type: "wiretap", Enabled: true, Format: "json", Path: healthyPath},
		"invalid": {Type: "wiretap", Enabled: true, Format: "invalid", Path: filepath.Join(dir, "invalid.ndjson")},
		"blocked": {Type: "wiretap", Enabled: true, Format: "json", Path: filepath.Join(blockedParent, "audit.ndjson")},
	}}
	if err := writeJSONAtomic(filepath.Join(config, "agent-bus", "config.json"), document, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{CWD: dir, Root: root, Host: "127.0.0.1", Port: -1, NoTLS: true,
			Namespace: "static-review", DrainTimeout: time.Second,
			Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": config},
		}, nil)
	}()
	reaped := false
	t.Cleanup(func() {
		if reaped {
			return
		}
		cancel()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Error("static worker did not stop during cleanup")
		}
	})
	if _, healthy := waitForHealthyDescriptor(ctx, root, 8*time.Second, 10*time.Millisecond, bus.ReadServiceDescriptor); !healthy {
		t.Fatal("static worker did not reach readiness")
	}
	desc := readFixtureDescriptor(t, root)
	if !slices.Equal(desc.LoadedExtensions, []string{"healthy"}) ||
		desc.FailedExtensions["invalid"] == "" || desc.FailedExtensions["blocked"] == "" {
		t.Fatalf("static worker did not isolate failures: loaded=%v failed=%v", desc.LoadedExtensions, desc.FailedExtensions)
	}
	if info, err := os.Stat(filepath.Dir(healthyPath)); err != nil || !info.IsDir() {
		t.Fatalf("healthy sink never prepared its output directory: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		reaped = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("static worker did not stop")
	}
}
