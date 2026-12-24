package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestLiveCommands(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "config.json")
	if err := os.WriteFile(config, []byte(`{"routes":["local"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "AGENT_BUS_ROOT": filepath.Join(home, "state"), "AGENT_BUS_CONFIG": config}
	run := func(ctx context.Context, out io.Writer, args ...string) (int, string) {
		var errs bytes.Buffer
		return Run(ctx, args, Runtime{CWD: home, Env: env, Stdout: out, Stderr: &errs, Stdin: strings.NewReader("")}), errs.String()
	}
	issue := func(args ...string) issuedPass {
		t.Helper()
		var out bytes.Buffer
		if code, errs := run(t.Context(), &out, args...); code != ExitOK {
			t.Fatalf("%v: %d %s", args, code, errs)
		}
		var p issuedPass
		if err := json.Unmarshal(out.Bytes(), &p); err != nil || !strings.HasPrefix(p.Secret, "abl_"+p.ID) {
			t.Fatalf("%v: %v %s", args, err, out.String())
		}
		return p
	}

	for _, args := range [][]string{
		{"live"}, {"live", "dance"}, {"live", "revoke"}, {"live", "list", "extra"},
		{"live", "allow", "--agent", "codex", "--room", "ops", "--ttl", "soon"},
		{"live", "renew", "0011223344556677", "--ttl", "soon"},
		{"live", "serve", "--listen", "nowhere"},
		{"live", "serve", "--listen", "0.0.0.0:0"},
		{"live", "serve", "--tls-cert", "cert.pem"},
		{"live", "serve", "--allow-origin", "*"},
	} {
		if code, _ := run(t.Context(), io.Discard, args...); code != ExitUsage {
			t.Errorf("%v returned %d, want a usage error", args, code)
		}
	}

	first := issue("live", "allow", "--agent", "codex", "--room", "ops,design", "--json")
	second := issue("live", "renew", first.ID, "--ttl", "2h", "--json")
	if first.Secret == second.Secret || first.ID != second.ID {
		t.Fatal("renew must keep the ID and replace the secret")
	}
	var plain, list bytes.Buffer
	if code, errs := run(t.Context(), &plain, "live", "allow", "--agent", "claude", "--direct"); code != ExitOK || !strings.Contains(plain.String(), "\nabl_") {
		t.Fatalf("plain pass: %d %s %s", code, errs, plain.String())
	}
	if code, _ := run(t.Context(), &list, "live", "list"); code != ExitOK || strings.Count(list.String(), "\n") != 2 || strings.Contains(list.String(), "abl_") {
		t.Fatalf("list: %s", list.String())
	}

	ctx, cancel := context.WithCancel(t.Context())
	reader, writer := io.Pipe()
	exit := make(chan int, 1)
	go func() {
		code, _ := run(ctx, writer, "live", "serve", "--listen", "127.0.0.1:0")
		exit <- code
	}()
	line := make([]byte, 256)
	n, err := reader.Read(line)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(t.Context(), regexp.MustCompile(`ws://\S+`).FindString(string(line[:n])), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := conn.Write(t.Context(), websocket.MessageText, []byte(`{"op":"hello","pass":"`+second.Secret+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := conn.Read(t.Context()); err != nil || !strings.Contains(string(raw), `"event":"ready"`) {
		t.Fatalf("ready: %s %v", raw, err)
	}
	cancel()
	if _, _, err := conn.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("stopping closed the connection with %v", err)
	}
	select {
	case code := <-exit:
		if code != ExitOK {
			t.Fatalf("serve returned %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}

	if code, errs := run(t.Context(), io.Discard, "live", "revoke", first.ID); code != ExitOK {
		t.Fatalf("revoke: %d %s", code, errs)
	}
	if code, _ := run(t.Context(), io.Discard, "live", "revoke", first.ID); code == ExitOK {
		t.Fatal("a pass was revoked twice")
	}
}
