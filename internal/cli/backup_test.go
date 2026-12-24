package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestBackupCommands(t *testing.T) {
	root, saved := t.TempDir(), t.TempDir()
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: filepath.Join(root, "nats-store"), NoSigs: true, NoLog: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	defer srv.Shutdown()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("NATS did not start")
	}
	env := map[string]string{"HOME": root, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": filepath.Join(root, "config.json"), "AGENT_BUS_AGENT": "lead"}
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := Run(t.Context(), append([]string{"nats"}, args...), Runtime{CWD: root, Env: env, Stdout: &out, Stderr: &out})
		return code, out.String()
	}
	write := func(name string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err == nil {
			err = os.WriteFile(filepath.Join(root, name), data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	ok := func(want string, args ...string) string {
		t.Helper()
		code, out := run(args...)
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("%v: exit %d: %s", args, code, out)
		}
		return out
	}
	refuse := func(want string, args ...string) {
		t.Helper()
		if code, out := run(args...); code == 0 || !strings.Contains(out, want) {
			t.Fatalf("%v: exit %d: %s", args, code, out)
		}
	}

	keyFile := filepath.Join(saved, "private-key")
	var key struct {
		Public string `json:"public_key"`
	}
	if err := json.Unmarshal([]byte(ok("public_key", "backup-key", keyFile, "--json")), &key); err != nil {
		t.Fatal(err)
	}
	refuse("exists already", "backup-key", keyFile)
	config := map[string]any{
		"adapters": map[string]any{"nats": map[string]any{"type": "nats", "servers": []string{srv.ClientURL()}, "namespace": "north"}},
		"storage":  map[string]any{"main": map[string]any{"provider": "local", "path": filepath.Join(root, "saved")}},
	}
	write("config.json", config)
	refuse("backup.store", "backup")
	config["backup"] = map[string]any{"store": "main", "public_key": key.Public}
	write("config.json", config)
	refuse("built-in NATS server", "backup")
	write("service.json", map[string]any{"mode": "embedded", "running": true})

	js, err := natsutil.OpenJetStream(t.Context(), natsutil.ClientConfig{Servers: []string{srv.ClientURL()}, Namespace: "north"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	if _, _, err := js.ProvisionNamespaceStreams(t.Context(), "north"); err != nil {
		t.Fatal(err)
	}
	if _, err := js.JS.Publish("north.events", []byte("an event")); err != nil {
		t.Fatal(err)
	}
	ok("No backups yet", "backups")
	ok("Saved 1 new messages from 1 addresses", "backup")
	ok("Saved 0 new messages", "backup")
	if list := ok("v1/north/bus/_snapshots/", "backups"); strings.Count(list, ".json") != 2 {
		t.Fatalf("list = %s", list)
	}
	into := filepath.Join(t.TempDir(), "new")
	refuse("needs --key", "restore", "--into", into)
	refuse("no option --snapshoot", "restore", "--key", keyFile, "--into", into, "--snapshoot", "x")
	refuse("usage:", "backup", "extra")
	ok("Restored 1 messages", "restore", "--key", keyFile, "--into", into)
	if _, err := os.Stat(filepath.Join(into, "restored-settings", "0-config.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(into, "saved")); err == nil {
		t.Fatal("a backup copied its own store")
	}
}
