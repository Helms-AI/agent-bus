package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/cli"
)

func TestForegroundServiceCLIReportsReadyAndThenStopped(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runtime")
	config := filepath.Join(dir, "explicit.json")
	if err := os.WriteFile(config, []byte(`{"adapters":{"nats":{"type":"nats","namespace":"cli-review"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config"), "XDG_STATE_HOME": filepath.Join(dir, "state")}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var stdout, stderr bytes.Buffer
	result := make(chan int, 1)
	reaped := false
	t.Cleanup(func() {
		cancel()
		if !reaped {
			select {
			case <-result:
			case <-time.After(8 * time.Second):
				t.Error("foreground worker did not exit during cleanup")
			}
		}
	})
	go func() {
		result <- cli.Run(ctx, []string{"service", "run", "--foreground", "--config", config, "--root", root, "--port=-1", "--no-tls"},
			cli.Runtime{CWD: dir, Env: env, Stdout: &stdout, Stderr: &stderr, ServiceHandler: CLIHandler})
	}()
	desc, found := waitForHealthyDescriptor(t.Context(), root, 8*time.Second, 10*time.Millisecond, bus.ReadServiceDescriptor)
	if !found {
		cancel()
		select {
		case code := <-result:
			reaped = true
			t.Fatalf("foreground service never became healthy, code=%d: %s", code, stderr.String())
		case <-time.After(5 * time.Second):
			t.Fatal("foreground service never became healthy and did not terminate")
		}
	}
	if desc["namespace"] != "cli-review" || desc["mode"] != "embedded" || desc["tls"] != false {
		t.Fatalf("foreground service ignored config override or command flags: %+v", desc)
	}

	checkStatus := func() (int, Descriptor, string) {
		t.Helper()
		var out, diagnostics bytes.Buffer
		code := cli.Run(t.Context(), []string{"service", "status", "--root", root, "--json", "--healthy"},
			cli.Runtime{CWD: dir, Env: env, Stdout: &out, Stderr: &diagnostics, ServiceHandler: CLIHandler})
		var status Descriptor
		if err := json.Unmarshal(out.Bytes(), &status); err != nil {
			t.Fatalf("status omitted structured output: %v (%s, %s)", err, out.String(), diagnostics.String())
		}
		return code, status, diagnostics.String()
	}
	code, status, diagnostics := checkStatus()
	if code != cli.ExitOK || !status.Running || !status.Healthy || status.Draining {
		t.Fatalf("health gate rejected running foreground worker: code=%d %+v (%s)", code, status, diagnostics)
	}
	cancel()
	select {
	case code := <-result:
		reaped = true
		if code != cli.ExitOK || !strings.Contains(stderr.String(), "embedded NATS server stopped") {
			t.Fatalf("foreground cancellation returned code=%d: %s", code, stderr.String())
		}
	case <-time.After(8 * time.Second):
		t.Fatal("foreground worker did not exit after cancellation")
	}
	code, status, diagnostics = checkStatus()
	if code == cli.ExitOK || status.Running || status.Healthy || status.StoppedAt == "" ||
		!strings.Contains(diagnostics, "service not healthy") {
		t.Fatalf("status accepted a retired foreground worker: code=%d %+v (%s)", code, status, diagnostics)
	}
}

func TestForegroundServiceCLIPropagatesPreflightErrors(t *testing.T) {
	dir := t.TempDir()
	var out, diagnostics bytes.Buffer
	code := cli.Run(t.Context(), []string{"service", "run", "--foreground", "--wire-codec", "unsupported", "--root", dir},
		cli.Runtime{CWD: dir, Env: map[string]string{"HOME": dir}, Stdout: &out, Stderr: &diagnostics, ServiceHandler: CLIHandler})
	if code == cli.ExitOK || !strings.Contains(diagnostics.String(), "invalid wire_codec") {
		t.Fatalf("foreground runner hid the preflight error: code=%d %s", code, diagnostics.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "service.json")); !os.IsNotExist(err) {
		t.Fatalf("invalid configuration left a runtime descriptor: %v", err)
	}
}
