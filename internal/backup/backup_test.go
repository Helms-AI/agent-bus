package backup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/storage"
	"github.com/Helms-AI/agent-bus/internal/storage/storagetest"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

const city = "north"

type testBus struct {
	t    *testing.T
	root string
	nc   *nats.Conn
	js   nats.JetStreamContext
	stop func()
}

func newBus(t *testing.T, removable bool) *testBus {
	t.Helper()
	b := &testBus{t: t, root: t.TempDir()}
	b.start()
	client := &natsutil.JSClient{Conn: b.nc, JS: b.js, RemovableLog: removable}
	if _, _, err := client.ProvisionNamespaceStreams(t.Context(), city); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *testBus) start() {
	b.t.Helper()
	nc, stop, err := startServer(filepath.Join(b.root, storeFolder))
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(stop)
	b.nc, b.stop = nc, stop
	if b.js, err = nc.JetStream(); err != nil {
		b.t.Fatal(err)
	}
}

func (b *testBus) event(ev *agentbusv2.BackboneEvent) uint64 {
	b.t.Helper()
	codec := wire.Detect("", []byte("{}"))
	raw, err := codec.MarshalBackboneEvent(ev)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.publish(raw)
}

func (b *testBus) publish(raw []byte) uint64 {
	b.t.Helper()
	names, _ := natsutil.Subjects(city)
	ack, err := b.js.PublishMsg(&nats.Msg{Subject: names.Events, Data: raw, Header: nats.Header{"Content-Type": {"test"}}})
	if err != nil {
		b.t.Fatal(err)
	}
	return ack.Sequence
}

func (b *testBus) room(name string) {
	b.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_CreateRoom{CreateRoom: &agentbusv2.CreateRoomEvent{
		Room: wire.RoomToProto(adapters.Room{Name: name, Owner: "lead", State: "open"})}}})
}

func (b *testBus) post(to, room, body string) uint64 {
	b.t.Helper()
	in := envelope.CreateInput{From: "lead", To: strings.TrimPrefix(to, "room:"), Marker: "PROGRESS", Subject: "Status", Body: body}
	if room != "" {
		in.Room = &room
	}
	e, err := envelope.CreateEnvelope(in)
	if err != nil {
		b.t.Fatal(err)
	}
	e.To = to
	return b.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Post{Post: &agentbusv2.PostEvent{Envelope: wire.EnvelopeToProto(e), Targets: []string{to}}}})
}

func (b *testBus) remove(seq uint64) {
	b.t.Helper()
	if err := ask(b.t.Context(), b.nc, "STREAM.MSG.DELETE.ABUS_"+city, map[string]uint64{"seq": seq}, nil); err != nil {
		b.t.Fatal(err)
	}
}

func (b *testBus) backUp(s Settings) *Result {
	b.t.Helper()
	res, err := Make(b.t.Context(), s, Source{Conn: b.nc, Namespace: city, Root: b.root})
	if err != nil {
		b.t.Fatal(err)
	}
	return res
}

// log returns every event with its position and header.
func (b *testBus) log() map[uint64]string {
	b.t.Helper()
	info, err := b.js.StreamInfo("ABUS_" + city)
	if err != nil {
		b.t.Fatal(err)
	}
	held := map[uint64]string{}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		if m, err := b.js.GetMsg("ABUS_"+city, seq); err == nil {
			held[seq] = fmt.Sprint(m.Subject, m.Header, string(m.Data))
		}
	}
	held[0] = fmt.Sprint("next ", info.State.LastSeq+1, " permanent ", info.Config.DenyDelete)
	return held
}

func restored(t *testing.T, s storage.Store, private, snapshot string) *testBus {
	t.Helper()
	into := filepath.Join(t.TempDir(), "new")
	if _, err := Restore(t.Context(), s, city, snapshot, private, into); err != nil {
		t.Fatal(err)
	}
	b := &testBus{t: t, root: into}
	b.start()
	return b
}

func settings(t *testing.T) (map[string]Settings, string, *storagetest.Bucket) {
	t.Helper()
	private, public, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	bucket := &storagetest.Bucket{}
	srv := httptest.NewServer(bucket)
	t.Cleanup(srv.Close)
	all := map[string]Settings{}
	for name, cfg := range map[string]map[string]any{
		"local": {"provider": "local", "path": t.TempDir()},
		"s3":    {"provider": "s3", "endpoint": srv.URL, "bucket": "shared", "access_key_id_env": "ID", "access_key_env": "KEY"},
	} {
		s, err := FromConfig(map[string]any{"storage": map[string]any{"main": cfg}, "backup": map[string]any{"store": "main", "public_key": public}},
			map[string]string{"ID": storagetest.KeyID, "KEY": "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		all[name] = s
	}
	return all, private, bucket
}

func TestBackupAndRestoreAWholeBus(t *testing.T) {
	all, private, _ := settings(t)
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			b := newBus(t, true)
			if err := os.WriteFile(filepath.Join(b.root, "key.json"), []byte("a device key"), 0o600); err != nil {
				t.Fatal(err)
			}
			mail, err := b.js.CreateKeyValue(&nats.KeyValueConfig{Bucket: "MAIL", Storage: nats.FileStorage})
			if err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				if _, err := mail.PutString("read", fmt.Sprint(i)); err != nil {
					t.Fatal(err)
				}
			}
			b.room("client--ticket-1")
			b.post("client--ticket-1", "client--ticket-1", "in the room")
			gone := b.post("client--ticket-1", "client--ticket-1", "archived later")
			b.post("builder", "", "to one agent")
			b.publish([]byte("an event from a later version"))
			first := b.backUp(s)
			if !first.Full || first.NewMessages != 5 || first.Folders != 3 {
				t.Fatalf("first backup = %+v", first)
			}
			before := b.log()

			b.remove(gone)
			b.post("client--ticket-1", "client--ticket-1", strings.Repeat("a longer message ", 500))
			if _, err := mail.PutString("read", "9"); err != nil {
				t.Fatal(err)
			}
			second := b.backUp(s)
			if second.Full || second.NewMessages != 1 {
				t.Fatalf("second backup = %+v", second)
			}

			now := restored(t, s.Store, private, "")
			if want, got := b.log(), now.log(); !maps.Equal(want, got) {
				t.Fatalf("the restored log differs:\n%v\n%v", want, got)
			}
			newMail, err := now.js.KeyValue("MAIL")
			if err != nil {
				t.Fatal(err)
			}
			if e, err := newMail.Get("read"); err != nil || string(e.Value()) != "9" || e.Revision() != 4 {
				t.Fatalf("restored mailbox = %v, %v", e, err)
			}
			if data, err := os.ReadFile(filepath.Join(now.root, "key.json")); err != nil || string(data) != "a device key" {
				t.Fatalf("restored file = %q, %v", data, err)
			}
			if then := restored(t, s.Store, private, first.Snapshot).log(); !maps.Equal(before, then) {
				t.Fatalf("the older snapshot differs:\n%v\n%v", before, then)
			}
			// The restored bus is a new log, so its backups start again beside the old ones.
			if again := now.backUp(s); !again.Full || again.Log == second.Log {
				t.Fatalf("backup after a restore = %+v", again)
			}
		})
	}
}

func TestRestoreKeepsAPermanentLogPermanent(t *testing.T) {
	all, private, _ := settings(t)
	b := newBus(t, false)
	if now := restored(t, all["local"].Store, private, b.backUp(all["local"]).Snapshot); !maps.Equal(b.log(), now.log()) {
		t.Fatal("an empty log differs")
	}
	b.post("builder", "", "one")
	b.backUp(all["local"])
	now := restored(t, all["local"].Store, private, "")
	if !maps.Equal(b.log(), now.log()) || !strings.HasSuffix(now.log()[0], "permanent true") {
		t.Fatalf("restored log = %v", now.log())
	}
}

// Two buses share a name, a store, room names and message positions. Nothing may mix.
func TestTwoBusesWithTheSameNameShareAStore(t *testing.T) {
	all, private, _ := settings(t)
	s := all["local"]
	a, b := newBus(t, true), newBus(t, true)
	for _, bus := range []*testBus{a, b} {
		bus.room("lobby")
		bus.post("lobby", "lobby", "from "+bus.root)
	}
	forA, forB := a.backUp(s), b.backUp(s)
	if _, err := Restore(t.Context(), s.Store, city, "", private, filepath.Join(t.TempDir(), "new")); !errors.HasCode(err, "backup_ambiguous") {
		t.Fatalf("two logs error = %v", err)
	}
	if !maps.Equal(a.log(), restored(t, s.Store, private, forA.Snapshot).log()) || !maps.Equal(b.log(), restored(t, s.Store, private, forB.Snapshot).log()) {
		t.Fatal("the buses mixed")
	}
}

// A copied disk gives two computers the same log. From then on, each needs its own full backup.
func TestACopiedDiskDoesNotContinueTheOtherBackup(t *testing.T) {
	all, private, _ := settings(t)
	s := all["local"]
	a := newBus(t, true)
	a.post("builder", "", "shared past")
	a.stop()
	twin := &testBus{t: t, root: t.TempDir()}
	if err := os.CopyFS(twin.root, os.DirFS(a.root)); err != nil {
		t.Fatal(err)
	}
	a.start()
	twin.start()
	a.post("builder", "", "only on the first")
	twin.post("builder", "", "only on the second")
	first, second := a.backUp(s), twin.backUp(s)
	if first.Log != second.Log || !second.Full {
		t.Fatalf("backups = %+v, %+v", first, second)
	}
	if !maps.Equal(a.log(), restored(t, s.Store, private, first.Snapshot).log()) || !maps.Equal(twin.log(), restored(t, s.Store, private, second.Snapshot).log()) {
		t.Fatal("the copies mixed")
	}
}

func TestBackupsAreSealedAndCheckedBeforeARestore(t *testing.T) {
	all, private, bucket := settings(t)
	s := all["s3"]
	b := newBus(t, true)
	b.post("builder", "", "a private sentence")
	res := b.backUp(s)
	for key, data := range bucket.Objects {
		if bytes.Contains(data, []byte("private sentence")) {
			t.Fatalf("%s is readable", key)
		}
	}
	into := filepath.Join(t.TempDir(), "new")
	refuse := func(name, code, key string) {
		t.Helper()
		if _, err := Restore(t.Context(), s.Store, city, res.Snapshot, key, into); !errors.HasCode(err, code) {
			t.Errorf("%s: error = %v", name, err)
		}
		if _, err := os.Stat(into); err == nil {
			t.Errorf("%s: a refused restore wrote files", name)
		}
	}
	other, _, _ := NewKey()
	refuse("another key", "backup_invalid", other)
	refuse("no key", "bad_config", "")
	var sealed string
	for key := range bucket.Objects {
		if strings.Contains(key, storage.Messages) {
			sealed = key
		}
	}
	held := bucket.Objects[sealed]
	bucket.Objects[sealed] = append(slices.Clone(held[:len(held)-1]), held[len(held)-1]^1)
	refuse("changed file", "backup_invalid", private)
	delete(bucket.Objects, sealed)
	refuse("lost file", "backup_invalid", private)
	bucket.Objects[sealed] = held

	if err := os.MkdirAll(filepath.Join(into, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(t.Context(), s.Store, city, res.Snapshot, private, into); !errors.HasCode(err, "bad_config") {
		t.Errorf("used folder: error = %v", err)
	}
	if _, err := Restore(t.Context(), s.Store, "south", "", private, filepath.Join(into, "y")); !errors.HasCode(err, "backup_not_found") {
		t.Errorf("unknown city: error = %v", err)
	}
	if err := writeFile(into, diskFile{Path: "../out"}); !errors.HasCode(err, "backup_invalid") {
		t.Errorf("path outside the folder: error = %v", err)
	}
}

func TestAFailedBackupLeavesNoSnapshot(t *testing.T) {
	all, private, bucket := settings(t)
	s := all["s3"]
	b := newBus(t, true)
	b.post("builder", "", "one")
	bucket.Damage = true
	if _, err := Make(t.Context(), s, Source{Conn: b.nc, Namespace: city, Root: b.root}); !errors.HasCode(err, "backup_invalid") {
		t.Fatalf("damaged storage error = %v", err)
	}
	if list, err := List(t.Context(), s.Store, city); err != nil || len(list) != 0 {
		t.Fatalf("snapshots = %v, %v", list, err)
	}
	bucket.Damage = false
	b.backUp(s)
	if !maps.Equal(b.log(), restored(t, s.Store, private, "").log()) {
		t.Fatal("the next backup did not recover")
	}
	if _, err := Make(t.Context(), Settings{Store: s.Store}, Source{}); !errors.HasCode(err, "bad_config") {
		t.Fatalf("missing public key error = %v", err)
	}
	if _, err := FromConfig(map[string]any{"backup": map[string]any{"store": "none"}}, nil); !errors.HasCode(err, "bad_config") {
		t.Fatalf("unknown store error = %v", err)
	}
}

// The folder names in a store are a promise to other tools, so a change here must be deliberate.
func TestEveryEventHasOneAddress(t *testing.T) {
	b := newBus(t, true)
	b.room("client--platform--ticket-42")
	b.post("room:lobby", "lobby", "x")
	b.post("builder", "", "x")
	b.post("builder", "lobby", "only mentions the room")
	b.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Binding{Binding: &agentbusv2.BindingEvent{Endpoint: "a", Principal: "b"}}})
	want := []string{"v1/north/rooms/client/platform/ticket-42", "v1/north/rooms/lobby", "v1/north/agents/builder", "v1/north/agents/builder", "v1/north/bus"}
	for i, folder := range want {
		m, err := b.js.GetMsg("ABUS_"+city, uint64(i+1))
		if err != nil {
			t.Fatal(err)
		}
		if got := addressOf(city, m.Data); got != folder {
			t.Errorf("event %d is in %s, want %s", i+1, got, folder)
		}
	}
}

// A long log must not slow a nightly backup or a restore to a crawl.
func TestALongLog(t *testing.T) {
	all, private, _ := settings(t)
	b := newBus(t, true)
	raw, _ := json.Marshal(strings.Repeat("x", 4000))
	names, _ := natsutil.Subjects(city)
	for range 3000 {
		if _, err := b.js.PublishAsync(names.Events, raw); err != nil {
			t.Fatal(err)
		}
	}
	<-b.js.PublishAsyncComplete()
	start := time.Now()
	res := b.backUp(all["local"])
	made := time.Since(start)
	now := restored(t, all["local"].Store, private, res.Snapshot)
	t.Logf("3000 messages of 4 KB: backup %v, restore %v", made, time.Since(start)-made)
	if !maps.Equal(b.log(), now.log()) {
		t.Fatal("the restored log differs")
	}
}
