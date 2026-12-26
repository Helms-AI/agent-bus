package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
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

func TestRoomHistoryArchivedFlagFetchesViaAuthority(t *testing.T) {
	broker, stop := startEmbeddedTestNats(t)
	t.Cleanup(stop)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ns := "cliarch"
	cc := natsutil.ClientConfig{Servers: []string{broker}, Namespace: ns, Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cc, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()

	kept := t.TempDir()
	store, err := storage.Providers["local"](map[string]any{"path": kept}, nil)
	if err != nil {
		t.Fatal(err)
	}
	room := "ticket-42"
	m1, err := envelope.CreateEnvelope(envelope.CreateInput{From: "lead", To: room, Room: &room, Marker: "PROGRESS", Subject: "First", Body: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := envelope.CreateEnvelope(envelope.CreateInput{From: "lead", To: room, Room: &room, Marker: "PROGRESS", Subject: "Second", Body: "Beta"})
	if err != nil {
		t.Fatal(err)
	}
	if err := roomarchive.Keep(ctx, store, roomarchive.Record{
		Namespace: ns,
		Log:       "log-1",
		Room:      adapters.Room{Name: room, Owner: "lead", State: "archived"},
		Members:   []adapters.RoomMember{{Address: "lead", Status: "member"}},
		Messages:  []roomarchive.Message{{Seq: 9, Envelope: m1}, {Seq: 12, Envelope: m2}},
	}); err != nil {
		t.Fatal(err)
	}

	ready := make(chan struct{}, 1)
	auth, err := authority.New(js, authority.Options{
		Client:    cc,
		Provision: true,
		RoomArchive: &roomarchive.Policy{
			Stores: map[string]storage.Store{"main": store},
			Rules:  []roomarchive.Rule{{Rooms: "ticket-*", Store: "main", Keep: 24 * time.Hour}},
		},
		OnReady: func() {
			select {
			case ready <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	go func() { _ = auth.Serve(ctx) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authority not ready")
	}

	// Client config has NO storage credentials and NO rooms.archive configuration.
	clientRoot := t.TempDir()
	cfgBytes, err := json.Marshal(map[string]any{
		"agent":    "lead",
		"routes":   []string{"nats"},
		"adapters": map[string]any{"nats": map[string]any{"type": "nats", "servers": []string{broker}, "namespace": ns}},
		"identity": map[string]any{"mode": "off"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(clientRoot, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		env := map[string]string{
			"HOME":             clientRoot,
			"AGENT_BUS_ROOT":   clientRoot,
			"AGENT_BUS_CONFIG": cfgPath,
			"AGENT_BUS_AGENT":  "lead",
		}
		code := Run(ctx, append([]string{"room", "history"}, args...), Runtime{CWD: clientRoot, Env: env, Stdout: &out, Stderr: &out})
		return code, out.String()
	}

	// Fetch all archived messages through the authority.
	code, out := run(room, "--archived", "--json")
	if code != 0 {
		t.Fatalf("room history --archived exit %d: %s", code, out)
	}
	var page adapters.RoomHistoryPage
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatalf("decode page: %v\nraw: %s", err, out)
	}
	if len(page.Rows) != 2 || page.Rows[0].Seq != 9 || page.Rows[1].Seq != 12 || page.HasMore {
		t.Fatalf("unexpected page: %+v", page)
	}

	// Fetch paginated with --log and --limit.
	code, out = run(room, "--archived", "--log", "log-1", "--limit", "1", "--json")
	if code != 0 {
		t.Fatalf("room history --archived --log --limit exit %d: %s", code, out)
	}
	var p1 adapters.RoomHistoryPage
	if err := json.Unmarshal([]byte(out), &p1); err != nil {
		t.Fatalf("decode p1: %v\nraw: %s", err, out)
	}
	if len(p1.Rows) != 1 || p1.Rows[0].Seq != 12 || !p1.HasMore {
		t.Fatalf("unexpected p1: %+v", p1)
	}

	// --log without --archived must fail with usage error.
	if code, out := run(room, "--log", "log-1"); code == 0 || !strings.Contains(out, "--log requires --archived") {
		t.Fatalf("--log without --archived: exit %d: %s", code, out)
	}
}
