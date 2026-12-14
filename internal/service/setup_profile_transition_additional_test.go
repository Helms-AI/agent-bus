package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type profileTransitionFixture struct {
	Agent     string                    `json:"agent"`
	Routes    []string                  `json:"routes"`
	Adapters  map[string]profileBackend `json:"adapters"`
	Directory *profileBackend           `json:"directory,omitempty"`
	Mailbox   profileBackend            `json:"mailbox"`
	Protocol  *profileProtocol          `json:"protocol,omitempty"`
}
type profileBackend struct {
	Type    string   `json:"type"`
	Servers []string `json:"servers,omitempty"`
	Path    string   `json:"path,omitempty"`
}
type profileProtocol struct {
	Registry *profileBackend `json:"registry,omitempty"`
	Store    *profileBackend `json:"store,omitempty"`
}

func TestSetupPreservesCustomRouteAndOnlyRecordsVerifiedOnboarding(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "config")
	cfg := filepath.Join(conf, "agent-bus", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	custom := []byte(`{"agent":"fixture","routes":["custom","local"],"adapters":{"custom":{"type":"fake"},"local":{"type":"local"}}}`)
	if err := os.WriteFile(cfg, custom, 0o600); err != nil {
		t.Fatal(err)
	}
	offline := errors.New("fixture adapter unreachable")
	verified := false
	opts := SetupOptions{
		Mode: "auto", NonInteractive: true,
		Service:          Options{CWD: root, Root: filepath.Join(root, "runtime"), Env: map[string]string{"HOME": root, "XDG_CONFIG_HOME": conf}},
		ReadDescriptorFn: bus.ReadServiceDescriptor,
		ServiceStatusFn: func(Options) (string, error) {
			t.Error("preserved route queried OS service state")
			return "", offline
		},
		ProbePortFn: func(string, int) error {
			t.Error("preserved route probed an embedded broker port")
			return offline
		},
		VerifyBusFn: func(_ context.Context, _ Options, mode string) (string, []string, error) {
			if mode != "preserved" {
				t.Fatalf("configured custom transport was not preserved: %q", mode)
			}
			if !verified {
				return "", nil, offline
			}
			return "fixture", []string{"custom", "local"}, nil
		},
	}
	if result, err := Setup(t.Context(), opts, nil); result != nil || !buserr.HasCode(err, "setup_verify_failed") ||
		!strings.Contains(err.Error(), offline.Error()) {
		t.Fatalf("unverified existing route reported ready: %+v (%v)", result, err)
	}
	if ReadOnboarding(opts.Service.Root) != nil {
		t.Fatal("failed verification wrote an onboarding success record")
	}
	verified = true
	result, err := Setup(t.Context(), opts, nil)
	if err != nil || result == nil || !result.Connected || result.Mode != "preserved" || result.ConfigPath != cfg ||
		!slices.Equal(result.Routes, []string{"custom", "local"}) {
		t.Fatalf("retry changed the configured routes: %+v (%v)", result, err)
	}
	after, err := os.ReadFile(cfg)
	if err != nil || !bytes.Equal(after, custom) {
		t.Fatalf("preserved setup rewrote user configuration: %s (%v)", after, err)
	}
	if rec := ReadOnboarding(opts.Service.Root); rec == nil || rec.Mode != "preserved" || rec.ConfigPath != cfg {
		t.Fatalf("verified mode was not saved: %+v", rec)
	}
}

func TestWriteLocalProfileDropsBrokerStorageAndPreservesIndependentConfiguration(t *testing.T) {
	for _, keepStore := range []bool{false, true} {
		dir := t.TempDir()
		config := filepath.Join(dir, "config")
		opts := Options{CWD: dir, Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": config},
			Root: filepath.Join(dir, "runtime"), Agent: "ignored", WireCodec: "json-v1"}
		target := filepath.Join(config, "agent-bus", "config.json")
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		remote := profileBackend{Type: "nats", Servers: []string{"tls://broker.example.test:4222"}}
		protoStore := remote
		if keepStore {
			protoStore = profileBackend{Type: "file", Path: "fixture-rules"}
		}
		initial := profileTransitionFixture{Agent: "existing", Routes: []string{"nats"},
			Adapters:  map[string]profileBackend{"nats": remote, "audit": {Type: "fake"}},
			Directory: &remote, Mailbox: remote, Protocol: &profileProtocol{Registry: &remote, Store: &protoStore}}
		if err := writeJSONAtomic(target, initial, 0o600); err != nil {
			t.Fatal(err)
		}
		path, err := WriteLocalProfile(opts)
		if err != nil || path != target {
			t.Fatalf("local transition path = %q (%v)", path, err)
		}
		raw, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		var got profileTransitionFixture
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Agent != initial.Agent || !slices.Equal(got.Routes, []string{"local"}) || got.Mailbox.Type != "filesystem" ||
			got.Directory != nil || got.Adapters["nats"].Type != "" || got.Adapters["local"].Type != "local" ||
			got.Adapters["audit"].Type != "fake" || bytes.Contains(raw, []byte("broker.example.test")) {
			t.Fatalf("mode switch leaked broker routing or discarded independent config: %s", raw)
		}
		if keepStore && (got.Protocol == nil || got.Protocol.Registry != nil || got.Protocol.Store == nil ||
			got.Protocol.Store.Type != "file" || got.Protocol.Store.Path != "fixture-rules") {
			t.Fatalf("mode switch discarded independent protocol storage: %s", raw)
		}
		if !keepStore && got.Protocol != nil {
			t.Fatalf("empty broker-only protocol section survived: %s", raw)
		}
	}
}

func TestSetupTLSArtifactFailureAvoidsStartingAnUnsecuredWorker(t *testing.T) {
	for _, mode := range []string{"auto", "service"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "runtime")
			tlsPath := filepath.Join(dir, "blocked-tls")
			if err := os.WriteFile(tlsPath, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
			verified := false
			opts := SetupOptions{
				Mode: mode, NonInteractive: true,
				Service: Options{CWD: dir, Root: root, TLSDir: tlsPath, Env: map[string]string{
					"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config"),
				}},
				ReadDescriptorFn: bus.ReadServiceDescriptor,
				ProbePortFn:      func(string, int) error { return nil },
				ServiceStatusFn:  func(Options) (string, error) { return "not_installed", nil },
				ServiceControlFn: func(Options, string) error {
					t.Fatal("TLS provisioning failure reached OS service control")
					return nil
				},
				StartDetachedFn: func(Options) (int, error) {
					t.Fatal("TLS provisioning failure attempted to start a worker")
					return 0, nil
				},
				VerifyBusFn: func(_ context.Context, _ Options, mode string) (string, []string, error) {
					verified = true
					if mode != "local" {
						t.Fatalf("TLS failure switched to an unsecured network worker: %s", mode)
					}
					return "fixture", []string{"local"}, nil
				},
			}
			got, err := Setup(t.Context(), opts, nil)
			if mode == "service" {
				if err == nil || verified || got != nil || ReadOnboarding(root) != nil {
					t.Fatalf("explicit TLS setup failure reported ready: %+v (%v)", got, err)
				}
				return
			}
			if err != nil || got == nil || !verified || got.Mode != "local" || !strings.Contains(got.FallbackReason, "TLS provisioning failed") {
				t.Fatalf("automatic setup did not choose offline fallback: %+v (%v)", got, err)
			}
		})
	}
}
