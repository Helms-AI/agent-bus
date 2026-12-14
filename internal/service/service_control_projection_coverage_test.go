package service

import (
	"errors"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/bus"
)

func TestServiceControlProjectsAuthoritativeOSStatusAndPreservesPID(t *testing.T) {
	root := t.TempDir()
	persistFixtureDescriptor(t, root, Descriptor{PID: os.Getpid(), Running: true, Healthy: true})
	for _, tc := range []struct {
		action, osStatus, want string
		statusErr              error
		runningPID             bool
	}{
		{"install", "", "installed", nil, true},
		{"install", "running", "running", nil, true},
		{"install", "not_installed", "installed", nil, true},
		{"install", "unsupported", "installed", nil, true},
		{"uninstall", "running", "uninstalled", nil, false},
		{"start", "unsupported", "running", nil, true},
		{"start", "stopped", "stopped", nil, true},
		{"stop", "running", "stopped", nil, false},
		{"restart", "", "running", errors.New("fixture status unavailable"), true},
	} {
		t.Run(tc.action+"/"+tc.osStatus, func(t *testing.T) {
			out, err := runServiceControl(Options{Root: root}, tc.action, controlHooks{
				readDescriptorFn: bus.ReadServiceDescriptor,
				controlFn: func(o Options, action string) (string, error) {
					if o.Root != root || action != tc.action {
						t.Fatalf("control sent wrong operation %q for %q", action, o.Root)
					}
					return "fixture OS supervisor", nil
				},
				statusFn: func(Options) (string, error) { return tc.osStatus, tc.statusErr },
			})
			pid := 0
			if tc.runningPID {
				pid = os.Getpid()
			}
			if err != nil || out["ok"] != true || out["mode"] != "os_service" || out["status"] != tc.want ||
				out["pid"] != pid || out["action"] != tc.action {
				t.Fatalf("OS control projection = %+v (%v), want status %s and PID %d", out, err, tc.want, pid)
			}
		})
	}
	root = t.TempDir()
	persistFixtureDescriptor(t, root, Descriptor{PID: math.MaxInt32, Running: false})
	if err := stopDetachedService(root); err != nil {
		t.Fatalf("stop attempted to terminate a stale detached process: %v", err)
	}
	if err := stopDetachedService(t.TempDir()); err != nil {
		t.Fatalf("stop without a descriptor was not idempotent: %v", err)
	}
}

func TestServiceSupervisorCommandRetainsRecoverableStartupFlags(t *testing.T) {
	opts := Options{
		Profile: "review", Root: t.TempDir(), Namespace: "review", ExternalNATS: "nats://127.0.0.1:4521",
		Host: "127.0.0.1", Port: 4521, CAFile: "fixture-ca.pem", TokenEnv: "FIXTURE_TOKEN",
		UserEnv: "FIXTURE_USER", PasswordEnv: "FIXTURE_LOGIN_VALUE", CredsFile: "fixture.creds",
		NoTLS: true, WireCodec: "json-v1", WriteProfile: true,
	}
	cfg := serviceConfig(opts)
	want := []string{
		"service", "run", "--profile", opts.Profile, "--root", opts.Root, "--namespace", opts.Namespace,
		"--external-nats", opts.ExternalNATS, "--host", opts.Host, "--port", "4521", "--ca-file", opts.CAFile,
		"--token-env", opts.TokenEnv, "--user-env", opts.UserEnv, "--password-env", opts.PasswordEnv,
		"--creds-file", opts.CredsFile, "--no-tls", "--wire-codec", opts.WireCodec, "--write-profile",
	}
	if !slices.Equal(cfg.Arguments, want) || cfg.Name != "com.agentbus.runtime.review" || cfg.Option["UserService"] != true {
		t.Fatalf("worker restart command lost config: %+v", cfg)
	}
	if plain := serviceConfig(Options{}); !slices.Equal(plain.Arguments, []string{"service", "run"}) ||
		plain.Name != "com.agentbus.runtime" {
		t.Fatalf("default worker restart unexpectedly added flags: %+v", plain)
	}
}
