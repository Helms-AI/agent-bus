package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/spi"
)

type cancelOnDelivery struct {
	stop context.CancelCauseFunc
}

func (sink cancelOnDelivery) Write(data []byte) (int, error) {
	sink.stop(errors.New("listener stopped"))
	return len(data), nil
}

func TestSPIRecognizesProfileOnlyAndDefaultInstallations(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "agent-bus")
	if err := os.MkdirAll(filepath.Join(cfg, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(spi.TypedWireRequest[spi.MessagingStatusParams]{
		SPI: spi.SPIVersion, ID: "status", Contract: spi.ContractAgentMessaging, Op: "status",
	})
	if err != nil {
		t.Fatal(err)
	}
	status := func(profile string, flags ...string) spi.MessagingStatusResult {
		t.Helper()
		env := map[string]string{"HOME": home, "AGENT_BUS_PROFILE": profile}
		code, raw, stderr := runCLITest(t, home, env, string(request), append(flags, "spi", "exec")...)
		var response spi.WireResponse[spi.MessagingStatusResult]
		if code != ExitOK || json.Unmarshal([]byte(raw), &response) != nil || !response.OK {
			t.Fatalf("status failed: %s %s", stderr, raw)
		}
		return response.Result
	}
	install := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`{"isolated":true,"agent":"alpha","routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	install(filepath.Join(cfg, "profiles", "team.json"))
	if status("").Connected || !status("team").Connected || !status("missing", "--profile", "team").Connected {
		t.Fatal("profile-only setup did not resolve the selected identity")
	}
	install(filepath.Join(cfg, "config.json"))
	if !status("").Connected || status("team", "--profile", "missing").Connected {
		t.Fatal("default setup hid a missing profile or failed to resolve HOME")
	}
}

func TestSPIEventsAreMetadataOnlyAndRecoverable(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config.json")
	if err := os.WriteFile(config, []byte(`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	session := func(agent string) map[string]string {
		return map[string]string{"HOME": root, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": config, "AGENT_BUS_AGENT": agent, "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": agent}
	}
	call := func(agent string, args ...string) string {
		t.Helper()
		code, out, err := runCLITest(t, root, session(agent), "", args...)
		if code != ExitOK {
			t.Fatalf("%s: %s %s", agent, out, err)
		}
		return out
	}
	call("beta", "inbox", "--peek", "--json")
	call("alpha", "send", "--to", "beta", "--marker", "QUESTION", "--subject", "Subject privacy", "--body", "Please confirm the version.", "--json")
	raw := call("beta", "spi", "watch-events", "--timeout", "1", "--limit", "1")
	var event receivedEvent
	if err := json.Unmarshal([]byte(raw), &event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "message.received" || event.ID == "" || event.Data.ID != event.ID || event.Data.From == "" || strings.Contains(raw, "Please confirm") || strings.Contains(raw, "privacy") {
		t.Fatalf("bad event %s", raw)
	}
	if out := call("beta", "inbox", "--peek", "--json"); !strings.Contains(out, event.ID) {
		t.Fatal("watch consumed message")
	}
	for _, args := range [][]string{{"watch", "--timeout", "2"}, {"spi", "watch-events", "--timeout", "2"}} {
		ctx, cancel := context.WithCancelCause(t.Context())
		code := Run(ctx, args, Runtime{CWD: root, Env: session("beta"), Stdout: cancelOnDelivery{cancel}, Stderr: io.Discard})
		stopped := ctx.Err() == context.Canceled
		cancel(nil)
		if !stopped || code != ExitOK {
			t.Fatalf("listener did not stop cleanly on cancellation: %v, code %d", args, code)
		}
	}
}
