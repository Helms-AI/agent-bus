package service

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

const detachedChildFixtureEnv = "AGENT_BUS_TEST_DETACHED_CHILD"

func TestDetachedStopWaitsForOwnedWorkerToExit(t *testing.T) {
	if os.Getenv(detachedChildFixtureEnv) == "1" {
		// The parent terminates this process. The fallback bounds the lifetime
		// if the parent aborts before it can reap the fixture.
		time.Sleep(time.Minute)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestDetachedStopWaitsForOwnedWorkerToExit$")
	cmd.Env = []string{detachedChildFixtureEnv + "=1"}
	setDetachedSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = cmd.Process.Kill()
			select {
			case <-wait:
			case <-time.After(5 * time.Second):
				t.Error("owned worker remained alive during cleanup")
			}
		}
	})
	root := t.TempDir()
	pid := cmd.Process.Pid
	persistFixtureDescriptor(t, root, Descriptor{PID: pid, Running: true, Healthy: true})
	if err := stopDetachedService(root); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-wait:
		reaped = true
		if err == nil {
			t.Fatal("fixture exited normally instead of being stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop returned while its owned worker still ran")
	}
	if isPIDAlive(pid) {
		t.Fatal("terminated worker is still reported as live")
	}
	if err := stopDetachedService(root); err != nil {
		t.Fatalf("repeated stop against the retired PID: %v", err)
	}
}
