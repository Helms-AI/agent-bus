package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestExplicitServiceReinstallRecoversOnlyAfterNewEndpointIsHealthy(t *testing.T) {
	for _, tc := range []struct {
		action        string
		detachedFails bool
		wantedActions []string
	}{
		{"uninstall", false, []string{"stop", "uninstall", "detach"}},
		{"install", false, []string{"stop", "uninstall", "install", "detach"}},
		{"install", true, []string{"stop", "uninstall", "install", "detach"}},
	} {
		name := tc.action
		if tc.detachedFails {
			name += " and detached startup fail"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "runtime")
			config := filepath.Join(dir, "config")
			const oldEndpoint, newEndpoint = "nats://127.0.0.1:4222", "nats://127.0.0.1:15555"
			const port = 15555
			persistFixtureDescriptor(t, root, Descriptor{Mode: "embedded", Running: true, Healthy: true, NATSURL: oldEndpoint})
			state := "running"
			controlFailure := errors.New("fixture supervisor operation failed")
			detachedFailure := errors.New("fixture detached worker startup failed")
			var observed []string
			verified := false
			ops := SetupOptions{
				Mode: "service", PortExplicit: true, NonInteractive: true, HealthTimeout: 100 * time.Millisecond,
				Service: Options{CWD: dir, Root: root, Port: port, Host: "127.0.0.1", NoTLS: true,
					Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": config}},
				ReadDescriptorFn: bus.ReadServiceDescriptor,
				ProbePortFn: func(host string, candidate int) error {
					if host != "127.0.0.1" || candidate != port {
						t.Fatalf("changed requested endpoint while recovering: %s:%d", host, candidate)
					}
					return nil
				},
				ServiceStatusFn: func(Options) (string, error) { return state, nil },
				ServiceControlFn: func(_ Options, action string) error {
					observed = append(observed, action)
					switch action {
					case "stop":
						state = "stopped"
						persistFixtureDescriptor(t, root, Descriptor{Mode: "embedded", NATSURL: oldEndpoint})
					case "uninstall":
						state = "not_installed"
					}
					if action == tc.action {
						return controlFailure
					}
					return nil
				},
				StartDetachedFn: func(o Options) (int, error) {
					observed = append(observed, "detach")
					if o.Port != port || !o.NoTLS {
						t.Fatalf("detached recovery lost explicit endpoint settings: %+v", o)
					}
					cfg := filepath.Join(config, "agent-bus", "config.json")
					if _, err := os.Stat(cfg); !os.IsNotExist(err) {
						t.Fatalf("setup configured the replacement before it was healthy: %v", err)
					}
					if tc.detachedFails {
						return 0, detachedFailure
					}
					persistFixtureDescriptor(t, root, Descriptor{Mode: "embedded", PID: os.Getpid(),
						Running: true, Healthy: true, NATSURL: newEndpoint})
					return os.Getpid(), nil
				},
				StopDetachedFn: func(string) error {
					t.Error("no abandoned detached worker should need cleanup")
					return nil
				},
				VerifyBusFn: func(_ context.Context, _ Options, mode string) (string, []string, error) {
					verified = true
					if mode != "service" {
						t.Fatalf("explicit service recovery selected another mode: %q", mode)
					}
					return "fixture", []string{"nats"}, nil
				},
			}
			result, err := Setup(t.Context(), ops, nil)
			if !slices.Equal(observed, tc.wantedActions) {
				t.Fatalf("reinstall/recovery calls = %v, want %v", observed, tc.wantedActions)
			}
			if tc.detachedFails {
				if result != nil || verified || !buserr.HasCode(err, "service_setup_failed") || ReadOnboarding(root) != nil {
					t.Fatalf("failed explicit replacement reported readiness: %+v (%v), verified=%v", result, err, verified)
				}
				return
			}
			if err != nil || result == nil || !verified || !result.ServiceHealthy || result.NATSURL != newEndpoint {
				t.Fatalf("healthy detached replacement was not selected: %+v (%v)", result, err)
			}
		})
	}
}
