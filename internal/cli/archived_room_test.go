package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/storage"
)

func TestArchivedRoomCommandReadsTheConfiguredStore(t *testing.T) {
	root, kept := t.TempDir(), t.TempDir()
	config, err := json.Marshal(map[string]any{
		"agent":    "lead",
		"adapters": map[string]any{"nats": map[string]any{"type": "nats", "servers": []string{"nats://127.0.0.1:1"}, "namespace": "city"}},
		"storage":  map[string]any{"main": map[string]any{"provider": "local", "path": kept}},
		"rooms": map[string]any{"archive": map[string]any{
			"rules": []any{map[string]any{"rooms": "ticket-*", "store": "main", "keep_days": 7}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Providers["local"](map[string]any{"path": kept}, nil)
	if err != nil {
		t.Fatal(err)
	}
	room := "ticket-42"
	message, err := envelope.CreateEnvelope(envelope.CreateInput{From: "lead", To: room, Room: &room, Marker: "PROGRESS", Subject: "Card ready", Body: "Two\nlines"})
	if err != nil {
		t.Fatal(err)
	}
	if err := roomarchive.Keep(t.Context(), store, roomarchive.Record{Namespace: "city", Log: "log-1", Room: adapters.Room{Name: room},
		Messages: []roomarchive.Message{{Seq: 9, Envelope: message}}}); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		env := map[string]string{"HOME": root, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": filepath.Join(root, "config.json"), "AGENT_BUS_AGENT": "lead"}
		code := Run(context.Background(), append([]string{"nats", "archived-room"}, args...), Runtime{CWD: root, Env: env, Stdout: &out, Stderr: &out})
		return code, out.String()
	}
	if code, out := run(room); code != 0 || !strings.Contains(out, "ticket-42: 1 messages") || !strings.Contains(out, "lead PROGRESS: Card ready\n  Two\n  lines") {
		t.Fatalf("exit %d: %s", code, out)
	}
	for want, args := range map[string][]string{"no archive exists": {"ticket-7"}, "no rooms.archive rule": {"lobby"}, "usage:": {}} {
		if code, out := run(args...); code == 0 || !strings.Contains(out, want) {
			t.Errorf("%v: exit %d: %s", args, code, out)
		}
	}
}
