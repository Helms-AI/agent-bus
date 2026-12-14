package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestSetupUnhealthyUpgradePreservesConfigOrFallsBackByMode(t *testing.T) {
	for _, mode := range []string{"service", "auto"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "runtime")
			configDir := filepath.Join(dir, "config", "agent-bus")
			if err := os.MkdirAll(configDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := filepath.Join(configDir, "config.json")
			original := []byte(`{"agent":"fixture","routes":["local"],"adapters":{"local":{"type":"local"}}}`)
			if err := os.WriteFile(cfg, original, 0o600); err != nil {
				t.Fatal(err)
			}
			const startupFailure = "fixture runtime failed readiness"
			persistFixtureDescriptor(t, root, Descriptor{Mode: "embedded", LastError: startupFailure})
			state := "running"
			var actions []string
			verified := false
			opts := SetupOptions{
				Mode: mode, NonInteractive: true, HealthTimeout: time.Millisecond, PollInterval: time.Millisecond,
				Service: Options{CWD: dir, Root: root, NoTLS: true, Namespace: "rehab-fixture",
					Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Dir(configDir)}},
				ReadDescriptorFn: bus.ReadServiceDescriptor,
				ProbePortFn:      func(string, int) error { return nil },
				ServiceStatusFn:  func(Options) (string, error) { return state, nil },
				ServiceControlFn: func(o Options, action string) error {
					if o.Root != root {
						t.Fatalf("setup targeted the wrong runtime root: %s", o.Root)
					}
					actions = append(actions, action)
					switch action {
					case "restart":
						state = "running"
					case "stop":
						state = "stopped"
					case "uninstall":
						state = "not_installed"
					}
					return nil
				},
				StartDetachedFn: func(Options) (int, error) {
					t.Fatal("running OS supervisor should not use detached fallback before the health check")
					return 0, nil
				},
				StopDetachedFn: func(string) error {
					t.Error("fixture did not start a detached worker")
					return nil
				},
				VerifyBusFn: func(_ context.Context, _ Options, effective string) (string, []string, error) {
					verified = true
					if effective != "local" {
						t.Fatalf("verification targeted unhealthy backend %q", effective)
					}
					return "fixture", []string{"local"}, nil
				},
			}
			result, err := Setup(t.Context(), opts, nil)
			if !slices.Equal(actions, []string{"restart", "stop", "uninstall"}) {
				t.Fatalf("unhealthy service cleanup actions = %v", actions)
			}
			if mode == "service" {
				if result != nil || !buserr.HasCode(err, "service_unhealthy") || !strings.Contains(err.Error(), startupFailure) || verified {
					t.Fatalf("explicit unhealthy service result = %+v (%v), verified %v", result, err, verified)
				}
				after, err := os.ReadFile(cfg)
				if err != nil || !bytes.Equal(after, original) {
					t.Fatalf("failed upgrade modified the trusted config: %q (%v)", after, err)
				}
				if rec := ReadOnboarding(root); rec != nil {
					t.Fatalf("failed upgrade marked onboarding complete: %+v", rec)
				}
				return
			}
			if err != nil || result == nil || result.Mode != "local" || !result.Ready ||
				result.ServiceHealthy || !verified || !strings.Contains(result.FallbackReason, startupFailure) {
				t.Fatalf("automatic setup did not verify local recovery: %+v (%v)", result, err)
			}
			if rec := ReadOnboarding(root); rec == nil || rec.Mode != "local" ||
				!strings.Contains(rec.FallbackReason, startupFailure) {
				t.Fatalf("local recovery was not persisted: %+v", rec)
			}
		})
	}
}

func TestEmbeddedPortRecoveryNeverReplacesAnExplicitChoice(t *testing.T) {
	busy := errors.New("fixture port occupied")
	for _, tc := range []struct {
		name                       string
		explicit                   bool
		requested, preferred, free int
		wantPort, wantConflict     int
		wantError                  string
	}{
		{"explicit default", true, 0, 0, 4222, 4222, 0, ""},
		{"explicit adjacent suggestion", true, 14222, 0, 14223, 0, 14222, "--port 14223"},
		{"explicit scans to first open", true, 14222, 0, 14225, 0, 14222, "--port 14225"},
		{"automatic reuses prior listener", false, 0, 15100, 15100, 15100, 0, ""},
		{"automatic fallback", false, 0, 4222, 14224, 14224, 4222, ""},
		{"none available", false, 0, 0, 0, 0, 4222, "all candidate ports are in use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probed []int
			port, conflict, err := selectEmbeddedPort("", tc.requested, tc.explicit, tc.preferred, func(host string, port int) error {
				if host != "127.0.0.1" || slices.Contains(probed, port) {
					t.Fatalf("duplicated or non-loopback port probe: %s:%d after %v", host, port, probed)
				}
				probed = append(probed, port)
				if port == tc.free {
					return nil
				}
				return busy
			})
			if port != tc.wantPort || conflict != tc.wantConflict || len(probed) == 0 {
				t.Fatalf("port selection = (%d,%d,%v), probes %v", port, conflict, err, probed)
			}
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !buserr.HasCode(err, "port_in_use") || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("port conflict diagnostic = %v, want %q", err, tc.wantError)
			}
		})
	}
}
