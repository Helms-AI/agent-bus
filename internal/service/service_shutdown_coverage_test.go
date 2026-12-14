package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func readFixtureDescriptor(t *testing.T, root string) Descriptor {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var desc Descriptor
	if err := json.Unmarshal(raw, &desc); err != nil {
		t.Fatal(err)
	}
	return desc
}

func TestServiceProgramStopsEmbeddedWorkerAndPersistsTerminalStatus(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runtime")
	environment := map[string]string{
		"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config"), "XDG_STATE_HOME": filepath.Join(dir, "state"),
	}
	ready := make(chan struct{}, 1)
	program := &serviceProgram{opts: Options{
		CWD: dir, Root: root, Env: environment, Host: "127.0.0.1", Port: -1,
		Namespace: "worker-shutdown", NoTLS: true, DrainTimeout: time.Second,
		// The service notification is decoded from descriptor JSON. Read its
		// strongly typed persisted counterpart after this readiness signal.
		OnReady: func(_ map[string]any) { ready <- struct{}{} },
	}}
	if err := program.Start(nil); err != nil {
		t.Fatal(err)
	}
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			program.cancel()
			select {
			case <-program.done:
			case <-time.After(5 * time.Second):
				t.Error("test worker did not drain during cleanup")
			}
		}
	})
	select {
	case <-ready:
	case err := <-program.done:
		reaped = true
		t.Fatalf("test worker exited before readiness: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("test worker did not reach readiness")
	}
	started := readFixtureDescriptor(t, root)
	if !started.Running || !started.Healthy || started.Draining || started.NATSURL == "" || started.Mode != "embedded" {
		t.Fatalf("expected ready disposable worker: %+v", started)
	}

	err := program.Stop(nil)
	reaped = true
	if err != nil {
		t.Fatal(err)
	}
	stopped := readFixtureDescriptor(t, root)
	if stopped.Running || stopped.Healthy || stopped.Draining || stopped.StoppedAt == "" ||
		stopped.StartedAt != started.StartedAt || stopped.NATSURL != started.NATSURL {
		t.Fatalf("worker shutdown did not preserve terminal status: %+v", stopped)
	}
	stopAt, stopErr := time.Parse(time.RFC3339Nano, stopped.StoppedAt)
	startAt, startErr := time.Parse(time.RFC3339Nano, stopped.StartedAt)
	if stopErr != nil || startErr != nil || stopAt.Before(startAt) || stopped.UpdatedAt != stopped.StoppedAt {
		t.Fatalf("worker timestamps are inconsistent: %+v", stopped)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if conn, err := natsutil.OpenNats(ctx, natsutil.ClientConfig{Servers: []string{stopped.NATSURL}, TimeoutMS: 300}, nil); err == nil {
		conn.Close()
		t.Fatal("embedded broker continued serving after worker stopped")
	}
}

func TestServiceProgramStopPropagatesWorkerFailureAndHandlesNeverStarted(t *testing.T) {
	var idle serviceProgram
	if err := idle.Stop(nil); err != nil {
		t.Fatalf("stopping a never-started service: %v", err)
	}
	stopped := errors.New("fixture worker failed while draining")
	done := make(chan error, 1)
	done <- stopped
	p := serviceProgram{done: done}
	if err := p.Stop(nil); !errors.Is(err, stopped) {
		t.Fatalf("worker failure lost while stopping: %v", err)
	}
}

func TestServiceProgramStopTimesOutWhenWorkerNeverResponds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		program := serviceProgram{done: make(chan error)}
		start := time.Now()
		if err := program.Stop(nil); !buserr.HasCode(err, "timeout") {
			t.Fatalf("unresponsive worker shutdown returned %v", err)
		}
		if waited := time.Since(start); waited != 15*time.Second {
			t.Fatalf("shutdown timeout = %v, want %v", waited, 15*time.Second)
		}
	})
}
