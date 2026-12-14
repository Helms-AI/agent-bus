package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestServicePreflightFailsWithoutPublishingHealthyStatus(t *testing.T) {
	for _, tc := range []struct {
		name, detail, code string
		configure          func(*testing.T, *Options)
	}{
		{"unsupported wire codec", "invalid wire_codec", "usage", func(_ *testing.T, opts *Options) {
			opts.WireCodec = "invalid"
		}},
		{"invalid namespace", "namespace", "bad_config", func(_ *testing.T, opts *Options) {
			opts.Namespace = "not a namespace"
		}},
		{"no external endpoint", "requires a non-empty URL", "usage", func(_ *testing.T, opts *Options) {
			opts.ExternalNATS = " , "
		}},
		{"unreadable isolated CA", "read NATS TLS CA file", "bad_config", func(t *testing.T, opts *Options) {
			opts.ExternalNATS = "tls://127.0.0.1:1"
			opts.CAFile = filepath.Join(t.TempDir(), "absent-ca.pem")
		}},
		{"state root is a file", "", "", func(t *testing.T, opts *Options) {
			if err := os.WriteFile(opts.Root, []byte("unavailable directory"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"TLS directory is a file", "", "", func(t *testing.T, opts *Options) {
			opts.NoTLS = false
			opts.TLSDir = filepath.Join(t.TempDir(), "TLS fixture")
			if err := os.WriteFile(opts.TLSDir, []byte("unavailable directory"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"log path unavailable", "requires a non-empty URL", "usage", func(t *testing.T, opts *Options) {
			if err := os.MkdirAll(opts.Root, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opts.Root, "logs"), []byte("unavailable log directory"), 0o600); err != nil {
				t.Fatal(err)
			}
			opts.ExternalNATS = "  , "
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{
				CWD: dir, Root: filepath.Join(dir, "runtime"), Namespace: "review", NoTLS: true,
				Host: "127.0.0.1", Port: -1, Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config")},
				// The production readiness callback receives a decoded descriptor.
				OnReady: func(_ map[string]any) { t.Error("failed preflight announced readiness") },
			}
			tc.configure(t, &opts)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := Run(ctx, opts, nil)
			if err == nil || (tc.code != "" && !buserr.HasCode(err, tc.code)) ||
				(tc.detail != "" && !strings.Contains(err.Error(), tc.detail)) {
				t.Fatalf("preflight error = %v, want %q containing %q", err, tc.code, tc.detail)
			}
			if _, statErr := os.Stat(filepath.Join(opts.Root, "service.json")); statErr == nil {
				t.Fatal("preflight failure wrote a service status descriptor")
			}
		})
	}
}
