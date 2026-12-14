//go:build unix

package gateway

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalTailnetDiscoveryFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tailscale")
	t.Setenv("PATH", dir)
	endpoint := tailnet{}
	ctx := t.Context()
	if _, err := endpoint.status(ctx); err == nil || !strings.Contains(err.Error(), "install Tailscale") {
		t.Fatalf("missing local executable: %v", err)
	}
	for _, tc := range []struct {
		name, command string
	}{
		{"nonzero exit", "exit 17"},
		{"malformed JSON", "printf 'unparseable'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.command+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if got, err := endpoint.lookup(ctx, netip.MustParseAddr("192.0.2.12")); got.Node.StableID != "" || !errors.Is(err, denied) {
				t.Fatalf("invalid lookup became a usable identity: %v", err)
			}
			if got, err := endpoint.status(ctx); got.BackendState != "" || !errors.Is(err, denied) {
				t.Fatalf("invalid status became a usable network: %v", err)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := endpoint.status(cancelled); !errors.Is(err, denied) {
		t.Fatalf("cancelled lookup started discovery: %v", err)
	}
}
