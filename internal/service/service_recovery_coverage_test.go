package service

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func persistFixtureDescriptor(t *testing.T, root string, desc Descriptor) {
	t.Helper()
	if err := writeJSONAtomic(filepath.Join(root, "service.json"), desc, 0o600); err != nil {
		t.Fatal(err)
	}
}

func persistFixtureServiceLog(t *testing.T, root, contents string) {
	t.Helper()
	logPath := filepath.Join(root, "logs", "service.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestServiceStatusReconcilesDescriptorAndOSObservation(t *testing.T) {
	for _, tc := range []struct {
		name, osStatus, want, detail string
		desc                         Descriptor
		log                          string
		stale, crash                 bool
	}{
		{name: "healthy", osStatus: "stopped", want: "healthy",
			desc: Descriptor{PID: os.Getpid(), Running: true, Healthy: true}},
		{name: "draining", osStatus: "running", want: "draining",
			desc: Descriptor{PID: os.Getpid(), Running: true, Healthy: true, Draining: true}},
		{name: "watchdog sees stale process", osStatus: "stopped", want: "unhealthy", detail: "is not alive",
			desc: Descriptor{PID: math.MaxInt32, Running: true, Healthy: true}, stale: true},
		{name: "reported running but stuck", osStatus: "running", want: "unhealthy", detail: "existing diagnostic",
			desc: Descriptor{PID: os.Getpid(), Running: true, LastError: "existing diagnostic"}, crash: true,
			log: "later error must not replace recorded diagnostic\n"},
		{name: "crash log fallback", osStatus: "running", want: "unhealthy", detail: "latest failure",
			log: "info: bootstrap\nERROR: latest failure\ninfo: shutdown\n", crash: true},
		{name: "stale process under watchdog", osStatus: "running", want: "unhealthy", detail: "is not alive",
			desc: Descriptor{PID: math.MaxInt32, Running: true, Healthy: true}, crash: true, stale: true},
		{name: "live without healthy registration", want: "unhealthy",
			desc: Descriptor{PID: os.Getpid(), Running: true}},
		{name: "stopped", osStatus: "stopped", want: "stopped"},
		{name: "uninstalled", osStatus: "not_installed", want: "not_installed"},
		{name: "no supervisor", want: "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			persistFixtureDescriptor(t, root, tc.desc)
			if tc.log != "" {
				persistFixtureServiceLog(t, root, tc.log)
			}
			got := inspectServiceStatus(Options{Root: root}, controlHooks{
				readDescriptorFn: bus.ReadServiceDescriptor,
				statusFn: func(Options) (string, error) {
					if tc.osStatus == "" {
						return "", errors.New("fixture supervisor unavailable")
					}
					return tc.osStatus, nil
				},
			})
			if got["effective_status"] != tc.want || (got["crash_loop_suspected"] == true) != tc.crash ||
				(got["stale_pid"] != nil) != tc.stale {
				t.Fatalf("unexpected effective service status: %+v; want %q", got, tc.want)
			}
			if tc.stale && (got["running"] != false || got["healthy"] != false || got["stale_pid"] != math.MaxInt32) {
				t.Fatalf("stale descriptor remained running: %+v", got)
			}
			if tc.detail != "" {
				detail, _ := got["last_error"].(string)
				if !strings.Contains(detail, tc.detail) {
					t.Fatalf("diagnostic = %q, want substring %q", detail, tc.detail)
				}
			}
		})
	}
}

func TestDetachedStartupWatchdogPreservesPersistedFailureAndRejectsOldDescriptor(t *testing.T) {
	for _, tc := range []struct {
		name, code, detail string
		pid                int
		desc               Descriptor
		log                string
	}{
		{name: "starts", pid: os.Getpid(), desc: Descriptor{PID: os.Getpid(), Running: true, Healthy: true}},
		{name: "exited with detail", pid: math.MaxInt32, code: "service_start_failed", detail: "fixture bind failure",
			desc: Descriptor{PID: math.MaxInt32, LastError: "fixture bind failure"}},
		{name: "exited after log", pid: math.MaxInt32, code: "service_start_failed", detail: "heartbeat stopped",
			log: "booting\nheartbeat stopped\n "},
		{name: "exited without detail", pid: math.MaxInt32, code: "service_start_failed", detail: "exited during startup"},
		{name: "live timeout with detail", pid: os.Getpid(), code: "service_unhealthy", detail: "fixture pending health",
			desc: Descriptor{PID: os.Getpid(), Running: true}, log: "warning: fixture pending health\n"},
		{name: "live timeout with no detail", pid: os.Getpid(), code: "service_unhealthy", detail: "did not become healthy",
			desc: Descriptor{PID: math.MaxInt32, Running: true, Healthy: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			persistFixtureDescriptor(t, root, tc.desc)
			if tc.log != "" {
				persistFixtureServiceLog(t, root, tc.log)
			}
			desc, err := waitDetachedStarted(root, tc.pid, bus.ReadServiceDescriptor, time.Millisecond)
			if tc.code == "" {
				if err != nil || descriptorPID(desc) != tc.pid || !isDescriptorHealthy(desc) {
					t.Fatalf("ready descriptor rejected: %+v (%v)", desc, err)
				}
				return
			}
			if !buserr.HasCode(err, tc.code) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("watchdog error = %v, want %s with %q; descriptor %+v", err, tc.code, tc.detail, desc)
			}
		})
	}
}

func TestServiceControlRecoveryPreservesTransportAndWorkerErrors(t *testing.T) {
	root := t.TempDir()
	persistFixtureDescriptor(t, root, Descriptor{Mode: "external", NATSURL: "nats://127.0.0.1:4521",
		TLS: false, Namespace: "fixture-service", WireCodec: "json-v1"})
	systemUnavailable := errors.New("fixture supervisor unavailable")
	workerUnavailable := errors.New("fixture worker unavailable")
	options := Options{Root: root}
	stops, starts := 0, 0
	hooks := controlHooks{
		readDescriptorFn: bus.ReadServiceDescriptor,
		statusFn:         func(Options) (string, error) { return "unsupported", nil },
		controlFn:        func(Options, string) (string, error) { return "fixture", systemUnavailable },
		stopDetachedFn: func(path string) error {
			if path != root {
				t.Fatalf("stop used wrong root: %q", path)
			}
			stops++
			if stops == 1 {
				return workerUnavailable
			}
			return nil
		},
		startDetachedFn: func(o Options) (int, error) {
			starts++
			if o.ExternalNATS != "nats://127.0.0.1:4521" || o.Port != 4521 || !o.NoTLS ||
				o.Namespace != "fixture-service" || o.WireCodec != "json-v1" {
				t.Fatalf("restart discarded persisted transport settings: %+v", o)
			}
			persistFixtureDescriptor(t, root, Descriptor{PID: os.Getpid(), Running: true, Healthy: true})
			return os.Getpid(), nil
		},
	}
	if _, err := runServiceControl(options, "stop", hooks); !errors.Is(err, workerUnavailable) {
		t.Fatalf("stop failure was hidden: %v", err)
	}
	restarted, err := runServiceControl(options, "restart", hooks)
	if err != nil || restarted["status"] != "running" || restarted["mode"] != "detached" ||
		restarted["pid"] != os.Getpid() || starts != 1 || stops != 2 {
		t.Fatalf("controlled restart result = %+v, stops=%d starts=%d (%v)", restarted, stops, starts, err)
	}
	hooks.startDetachedFn = func(Options) (int, error) { return 0, workerUnavailable }
	for _, op := range []string{"start", "restart", "install", "uninstall"} {
		if _, err := runServiceControl(options, op, hooks); !errors.Is(err, systemUnavailable) {
			t.Fatalf("%s dropped supervisor failure: %v", op, err)
		}
	}
	if _, err := runServiceControl(options, "bad action", hooks); !buserr.HasCode(err, "usage") {
		t.Fatalf("bad service operation error = %v", err)
	}
}
