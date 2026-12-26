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
	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/live"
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
		{"live", "serve", "--proxy-user-header", "X-Forwarded-User"},
		{"live", "serve", "--behind-proxy", "--proxy-user-header", "X-Forwarded-User"},
		{"live", "serve", "--behind-proxy", "--trust-proxy-cidr", "not-a-cidr"},
		{"live", "allow", "--agent", "codex", "--room", "ops", "--role", "superadmin"},
		{"live", "allow", "--agent", "codex", "--room", "ops", "--role", "operator", "--ttl", "48h"},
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
	if code, _ := run(t.Context(), io.Discard, "live", "list", "--store", "invalid"); code != ExitUsage {
		t.Fatalf("invalid --store returned %d, want usage error", code)
	}
	if code, _ := run(t.Context(), io.Discard, "live", "migrate", "--to", "invalid"); code != ExitUsage {
		t.Fatalf("invalid live migrate --to returned %d, want usage error", code)
	}

	// Scoped roles and Rule 2 --proxy-subject round-trip cleanly through allow and list.
	opIssued := issue("live", "allow", "--agent", "casey", "--role", "operator", "--room", "ops", "--proxy-subject", "casey@example.com", "--ttl", "12h", "--json")
	if opIssued.Role != live.PassRoleOperator || opIssued.ProxySubject != "casey@example.com" {
		t.Fatalf("unexpected operator pass: %+v", opIssued.Pass)
	}
	viewerIssued := issue("live", "allow", "--agent", "obs", "--role", "viewer", "--room", "ops", "--ttl", "72h", "--json")
	if viewerIssued.Role != live.PassRoleViewer {
		t.Fatalf("unexpected viewer pass: %+v", viewerIssued.Pass)
	}
	var roleList bytes.Buffer
	if code, errs := run(t.Context(), &roleList, "live", "list"); code != ExitOK {
		t.Fatalf("live list roles: %d %s", code, errs)
	}
	if !strings.Contains(roleList.String(), "role=operator") || !strings.Contains(roleList.String(), "proxy_subject=casey@example.com") || !strings.Contains(roleList.String(), "role=viewer") {
		t.Fatalf("expected role and proxy_subject in plain list output, got:\n%s", roleList.String())
	}
}

func TestLiveStoreAutoAndMigrateToNats(t *testing.T) {
	ns, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}

	home := t.TempDir()
	root := filepath.Join(home, "state")
	cfgMap := map[string]any{
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{ns.ClientURL()},
				"namespace": "livemig",
				"provision": true,
			},
		},
	}
	rawCfg, _ := json.Marshal(cfgMap)
	cfgPath := filepath.Join(home, "config.json")
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": cfgPath}
	run := func(out io.Writer, args ...string) (int, string) {
		var errs bytes.Buffer
		return Run(t.Context(), args, Runtime{CWD: home, Env: env, Stdout: out, Stderr: &errs, Stdin: strings.NewReader("")}), errs.String()
	}

	// 1. Create a local pass and local journal entry explicitly using --store local.
	var localOut bytes.Buffer
	if code, errs := run(&localOut, "live", "allow", "--store", "local", "--agent", "codex", "--room", "ops", "--json"); code != ExitOK {
		t.Fatalf("local allow: %d %s", code, errs)
	}
	var localPass issuedPass
	if err := json.Unmarshal(localOut.Bytes(), &localPass); err != nil {
		t.Fatalf("unmarshal local pass: %v", err)
	}
	fj, err := live.OpenFileJournal(root, localPass.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fj.RecordBatch(t.Context(), []string{"m-1", "m-2"}); err != nil {
		t.Fatal(err)
	}
	_ = fj.Close()

	// 2. Migrate local passes & journals to NATS KV.
	var migOut bytes.Buffer
	if code, errs := run(&migOut, "live", "migrate", "--to", "nats", "--json"); code != ExitOK {
		t.Fatalf("live migrate: %d %s", code, errs)
	}
	var migRes live.MigrateResult
	if err := json.Unmarshal(migOut.Bytes(), &migRes); err != nil {
		t.Fatalf("unmarshal migrate result: %v (%s)", err, migOut.String())
	}
	if migRes.PassesMigrated != 1 || migRes.JournalsMigrated != 1 {
		t.Fatalf("unexpected migrate result: %+v", migRes)
	}

	// 3. Re-running migrate is idempotent (skips already migrated entries).
	var migOut2 bytes.Buffer
	if code, errs := run(&migOut2, "live", "migrate", "--to", "nats", "--json"); code != ExitOK {
		t.Fatalf("live migrate 2: %d %s", code, errs)
	}
	var migRes2 live.MigrateResult
	if err := json.Unmarshal(migOut2.Bytes(), &migRes2); err != nil {
		t.Fatal(err)
	}
	if migRes2.PassesMigrated != 0 || migRes2.PassesSkipped != 1 || migRes2.JournalsSkipped != 1 {
		t.Fatalf("expected idempotent skip on 2nd migrate: %+v", migRes2)
	}

	// 4. Default --store auto on routes:["nats"] lists the migrated pass from NATS KV.
	var listOut bytes.Buffer
	if code, errs := run(&listOut, "live", "list", "--json"); code != ExitOK {
		t.Fatalf("live list auto: %d %s", code, errs)
	}
	var passes []live.Pass
	if err := json.Unmarshal(listOut.Bytes(), &passes); err != nil {
		t.Fatal(err)
	}
	if len(passes) != 1 || passes[0].ID != localPass.ID {
		t.Fatalf("expected migrated pass in NATS KV list, got %+v", passes)
	}
}
