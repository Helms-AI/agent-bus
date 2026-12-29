package host_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
)

// The host starts the same executable for authority and local CLI sessions.
// In the test binary dispatch those child calls to the real command handlers.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "host" || strings.HasPrefix(os.Getenv("AGENT_BUS_SESSION_ID"), "host-") && os.Getenv("AGENT_BUS_HOST") == "cli" && !strings.HasPrefix(os.Args[1], "-test.")) {
		os.Exit(cli.Run(context.Background(), os.Args[1:], cli.Runtime{}))
	}
	os.Exit(m.Run())
}

func TestPrivateHostActivation(t *testing.T) {
	listener, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	cfg := host.Config{Name: "example", Namespace: "sample", Room: "design", Owner: "maintainer", LocalAgents: []string{"builder"}, StateDir: "state", Listen: listener.Addr().String(), ServerName: "collaboration.example.org"}
	file := filepath.Join(t.TempDir(), "host.json")
	raw, _ := json.Marshal(cfg)
	if e = os.WriteFile(file, raw, 0600); e != nil {
		t.Fatal(e)
	}
	cfg, e = host.Load(file)
	if e != nil {
		t.Fatal(e)
	}
	args := []string{"--config", file}
	run := func(ok bool, extra ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], append(append([]string{"host"}, args...), extra...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, e := cmd.Output()
		if ok != (e == nil) {
			t.Fatalf("unexpected result for %v, code %d", extra, cmd.ProcessState.ExitCode())
		}
		if bytes.Contains(out, []byte("NATS_PASS_")) || bytes.Contains(out, []byte("PRIVATE KEY")) ||
			bytes.Contains(stderr.Bytes(), []byte("NATS_PASS_")) || bytes.Contains(stderr.Bytes(), []byte("PRIVATE KEY")) {
			t.Fatal("credential material in CLI output")
		}
		return out
	}
	run(true, "--json")
	if _, e = os.Lstat(cfg.StateDir); !os.IsNotExist(e) {
		t.Fatal("dry run created state")
	}
	if e = listener.Close(); e != nil {
		t.Fatal(e)
	}
	run(true, "--apply")
	second := host.Guest{Login: "observer", Agents: []string{"observer", "observer-cli"}}
	for _, apply := range []bool{false, true} {
		if _, err := cfg.AddGuest(t.Context(), second, apply); err == nil {
			t.Fatal("guest API started offline host")
		}
	}
	if _, err := os.Lstat(filepath.Join(cfg.StateDir, ".serving")); !os.IsNotExist(err) {
		t.Fatal("offline request started a service")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx, append(args, "--serve")) }()
	defer func() {
		cancel()
		select {
		case e := <-done:
			if e != nil {
				t.Error(e)
			}
		case <-time.After(10 * time.Second):
			t.Error("host did not shut down")
		}
	}()
	var ready struct{ Ready bool }
	limit := time.Now().Add(30 * time.Second)
	for !ready.Ready && time.Now().Before(limit) {
		if e = json.Unmarshal(run(true, "--status", "--json"), &ready); e != nil {
			t.Fatal(e)
		}
		if !ready.Ready {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !ready.Ready {
		t.Fatal("host never ready")
	}
	for _, id := range []string{"maintainer", "builder", "authority", "ops", "visitor"} {
		if _, e = cfg.Guest(id); e == nil {
			t.Fatal("unprovisioned or local account eligible for pickup")
		}
	}
	add := []string{"--login", "visitor", "--agents", "visitor-bot", "--apply"}
	run(true, add...)
	guest, e := cfg.Guest("visitor")
	if e != nil || !slices.Equal(guest.Agents, []string{"visitor", "visitor-bot"}) {
		t.Fatal("missing guest binding")
	}
	path := filepath.Join(cfg.StateDir, "broker.env")
	before, e := os.ReadFile(path)
	if e != nil || bytes.Contains(before, []byte("NATS_PASS_OPS=")) {
		t.Fatal("invalid credential scope")
	}
	if !bytes.Contains(run(true, add...), []byte(`"unchanged"`)) {
		t.Fatal("repeat changed host")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("retry rotated credentials")
	}
	preview, e := cfg.AddGuest(t.Context(), second, false)
	if e != nil || preview.State != "planned" || len(preview.Guests) != 2 {
		t.Fatal("online plan failed")
	}
	status, e := cfg.Inspect()
	if e != nil || !status.Ready || len(status.Guests) != 1 {
		t.Fatal("preview modified host state")
	}
	if _, e := cfg.Guest(second.Login); e == nil {
		t.Fatal("preview granted guest access")
	}
	approved, e := cfg.AddGuest(t.Context(), second, true)
	if e != nil || approved.State != "applied" || !approved.Ready {
		t.Fatalf("API failed to activate guest, state=%q ready=%v err=%v", approved.State, approved.Ready, e)
	}
	if status, e = cfg.Inspect(); e != nil || len(status.Guests) != 2 || !status.Ready {
		t.Fatal("guest activation not reflected in status")
	}
	if repeated, e := cfg.AddGuest(t.Context(), second, true); e != nil || repeated.State != "unchanged" {
		t.Fatal("online API not idempotent")
	}
	if _, e := cfg.AddGuest(t.Context(), host.Guest{Login: "other", Agents: []string{"other", "first,second"}}, true); e == nil {
		t.Fatal("ambiguous guest identity accepted")
	}
	run(false, "--as", "visitor", "--", "room", "list")
	run(false, "--as", "maintainer", "--", "mcp", "--agent", "visitor")
	run(false, "--as", "maintainer", "--", "invite", "join")
	run(false, "--login", "visitor", "--agents", "other", "--apply")
	data := run(true, "--as", "maintainer", "--", "invite", "status", "--room", cfg.Room, "--ids", "visitor,visitor-bot", "--json")
	if bytes.Count(data, []byte(`"invited"`)) != 2 {
		t.Fatal("remote identities were not both invited")
	}
	extend := []string{"--login", "visitor", "--add-agent", "assistant"}
	if !bytes.Contains(run(true, extend...), []byte(`"planned"`)) {
		t.Fatal("missing additive preview")
	}
	if g, err := cfg.Guest("visitor"); err != nil || !slices.Equal(g.Agents, guest.Agents) {
		t.Fatal("preview changed binding")
	}
	for _, id := range []string{"observer-cli", "maintainer", "bad,id", ""} {
		run(false, "--login", "visitor", "--add-agent", id, "--apply")
	}
	run(false, "--login", "missing", "--add-agent", "assistant", "--apply")
	run(false, "--login", "visitor", "--agents", "bot", "--add-agent", "assistant")
	ledger, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	extend = append(extend, "--apply")
	run(true, extend...)
	if !bytes.Contains(run(true, extend...), []byte(`"unchanged"`)) {
		t.Fatal("additive retry changed binding")
	}
	if current, err := os.ReadFile(path); err != nil || !bytes.Equal(ledger, current) {
		t.Fatal("adding a mailbox rotated login credentials")
	}
	data = run(true, "--as", "maintainer", "--", "invite", "status", "--room", cfg.Room, "--ids", "visitor,visitor-bot,assistant", "--json")
	if bytes.Count(data, []byte(`"invited"`)) != 3 {
		t.Fatal("missing invitation after extending paired guest")
	}
	run(true, "--as", "maintainer", "--", "send", "--to", cfg.Room, "--room", cfg.Room, "--marker", "PROGRESS", "--subject", "Check transport", "--body", "Hello", "--json")
	var messages []struct {
		Room, From, To string
		Verified       bool `json:"signature_verified"`
	}
	data = run(true, "--as", "builder", "--", "inbox", "--room", cfg.Room, "--all", "--peek", "--json")
	if err := json.Unmarshal(data, &messages); err != nil {
		t.Fatalf("invalid inbox JSON: %v", err)
	}
	for _, msg := range messages {
		if msg.Room == cfg.Room && msg.To == cfg.Room && msg.From == cfg.Owner && msg.Verified {
			return
		}
	}
	t.Error("expected a signed local delivery")
}
