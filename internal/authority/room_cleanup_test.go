package authority

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/storage"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

type brokenStore struct{}

func (brokenStore) Save(context.Context, string, []byte) error {
	return buserr.New("storage_unavailable", "store is down")
}
func (brokenStore) List(context.Context, string) ([]string, error) { return nil, nil }
func (brokenStore) Read(context.Context, string) ([]byte, error)   { return nil, storage.ErrNotFound }

type cleanupFixture struct {
	t     *testing.T
	js    *natsutil.JSClient
	opts  Options
	store storage.Store
	a     *Authority
}

func newCleanupFixture(t *testing.T, removable bool) *cleanupFixture {
	t.Helper()
	url, stop := startTestJetStreamServer(t)
	t.Cleanup(stop)
	client := natsutil.ClientConfigFromMap(map[string]any{"server": url, "namespace": "cleanup", "removable_log": removable})
	js, err := natsutil.OpenJetStream(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	store, err := storage.Providers["local"](map[string]any{"path": t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &cleanupFixture{t: t, js: js, store: store, opts: Options{Client: client}}
	f.use(store)
	f.a = f.open()
	return f
}

func (f *cleanupFixture) use(s storage.Store) {
	policy := &roomarchive.Policy{Stores: map[string]storage.Store{"main": s},
		Rules: []roomarchive.Rule{{Rooms: "ticket-*", Store: "main", Keep: 24 * time.Hour}}}
	f.opts.RoomArchive = policy
	if f.a != nil {
		f.a.opts.RoomArchive = policy
	}
}

func (f *cleanupFixture) open() *Authority {
	f.t.Helper()
	a, err := New(f.js, f.opts)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(a.Close)
	if err := a.Setup(f.t.Context(), true); err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *cleanupFixture) event(ev *agentbusv2.BackboneEvent) uint64 {
	f.t.Helper()
	seq, err := f.a.publishEvent(f.t.Context(), ev)
	if err != nil {
		f.t.Fatal(err)
	}
	return seq
}

func (f *cleanupFixture) room(name string) {
	f.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_CreateRoom{CreateRoom: &agentbusv2.CreateRoomEvent{
		Room: wire.RoomToProto(adapters.Room{Name: name, Owner: "lead", State: "open"})}}})
	f.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Members{Members: &agentbusv2.MembersEvent{
		Name: name, Changes: []*agentbusv2.MemberChange{{Address: "builder", Status: "member"}}}}})
}

func (f *cleanupFixture) post(from, to, target, room, body string) (*envelope.Envelope, uint64) {
	f.t.Helper()
	e, err := envelope.CreateEnvelope(envelope.CreateInput{From: from, To: to, Room: &room, Marker: "PROGRESS", Subject: "Status", Body: body})
	if err != nil {
		f.t.Fatal(err)
	}
	return e, f.repeat(e, target)
}

func (f *cleanupFixture) repeat(e *envelope.Envelope, target string) uint64 {
	return f.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Post{Post: &agentbusv2.PostEvent{
		Envelope: wire.EnvelopeToProto(e), Targets: []string{target}}}})
}

func (f *cleanupFixture) inbox(a *Authority, room string) int {
	f.t.Helper()
	rows, _, _, err := a.execHistory("builder", "builder", "inbox", "", 100, "", &room)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(rows)
}

func (f *cleanupFixture) inLog(seq uint64) bool {
	f.t.Helper()
	req := fmt.Appendf(nil, `{"seq":%d}`, seq)
	msg, err := f.js.Conn.RequestWithContext(f.t.Context(), "$JS.API.STREAM.MSG.GET."+f.a.paths.Stream, req)
	if err != nil {
		f.t.Fatal(err)
	}
	var res struct {
		Message *struct{} `json:"message"`
	}
	if err := json.Unmarshal(msg.Data, &res); err != nil {
		f.t.Fatal(err)
	}
	return res.Message != nil
}

func (f *cleanupFixture) close(name string) {
	f.t.Helper()
	if _, err := f.a.execArchive(f.t.Context(), "lead", name); err != nil {
		f.t.Fatal(err)
	}
}

func TestCleanRoomsArchivesThenRemovesOnlyClosedRoomsThatAreDue(t *testing.T) {
	f := newCleanupFixture(t, true)
	for _, name := range []string{"ticket-1", "ticket-2", "lobby"} {
		f.room(name)
	}
	first, firstSeq := f.post("lead", "ticket-1", "builder", "ticket-1", "Start with the card")
	repeatSeq := f.repeat(first, "builder")
	f.post("builder", "ticket-1", "lead", "ticket-1", "Done")
	_, directSeq := f.post("lead", "builder", "builder", "ticket-1", "Between us")
	_, openSeq := f.post("lead", "ticket-2", "builder", "ticket-2", "Still open")
	_, lobbySeq := f.post("lead", "lobby", "builder", "lobby", "Hello")
	f.close("ticket-1")
	f.close("lobby")

	if err := f.a.CleanRooms(t.Context(), time.Now()); err != nil || !f.inLog(firstSeq) {
		t.Fatalf("a room left before its time was up (%v)", err)
	}
	later := time.Now().Add(48 * time.Hour)
	for range 2 {
		if err := f.a.CleanRooms(t.Context(), later); err != nil {
			t.Fatal(err)
		}
	}
	for seq, want := range map[uint64]bool{firstSeq: false, repeatSeq: false, directSeq: true, openSeq: true, lobbySeq: true} {
		if got := f.inLog(seq); got != want {
			t.Errorf("message %d in the log = %v, want %v", seq, got, want)
		}
	}
	rec, err := roomarchive.Load(t.Context(), f.store, "cleanup", "ticket-1", "")
	if err != nil || len(rec.Messages) != 2 || rec.Messages[0].Envelope.Body != "Start with the card" || len(rec.Members) != 2 {
		t.Fatalf("archive = %+v, %v", rec, err)
	}
	for name, a := range map[string]*Authority{"running": f.a, "restarted": f.open()} {
		if got := f.inbox(a, "ticket-1"); got != 1 {
			t.Errorf("%s: ticket-1 shows %d messages, want only the direct one", name, got)
		}
		if f.inbox(a, "ticket-2") != 1 || f.inbox(a, "lobby") != 1 {
			t.Errorf("%s: another room lost a message", name)
		}
		if rm := a.execLookup("lead", "ticket-1"); rm == nil || rm.State != "archived" {
			t.Errorf("%s: the closed room lost its record: %+v", name, rm)
		}
	}
	if _, seq := f.post("lead", "ticket-2", "builder", "ticket-2", "More"); seq <= lobbySeq {
		t.Fatalf("message positions went back: %d", seq)
	}
}

func TestCleanRoomsRemovesNothingWithoutAGoodCopy(t *testing.T) {
	f := newCleanupFixture(t, true)
	f.room("ticket-1")
	_, seq := f.post("lead", "ticket-1", "builder", "ticket-1", "Keep me")
	f.close("ticket-1")
	f.use(brokenStore{})
	later := time.Now().Add(48 * time.Hour)
	if err := f.a.CleanRooms(t.Context(), later); !buserr.HasCode(err, "archive_failed") || !strings.Contains(err.Error(), "store is down") {
		t.Fatalf("error = %v", err)
	}
	if !f.inLog(seq) || f.inbox(f.a, "ticket-1") != 1 {
		t.Fatal("a message left without a copy")
	}
	f.use(f.store)
	if err := f.a.CleanRooms(t.Context(), later); err != nil || f.inLog(seq) {
		t.Fatalf("the next run did not finish the work: %v", err)
	}
}

func TestCleanRoomsContinuesAfterAnInterruption(t *testing.T) {
	f := newCleanupFixture(t, true)
	f.room("ticket-1")
	f.post("lead", "ticket-1", "builder", "ticket-1", "One")
	_, second := f.post("lead", "ticket-1", "builder", "ticket-1", "Two")
	f.close("ticket-1")
	log, err := f.a.logAllowsRemoval(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rec := roomarchive.Record{Namespace: "cleanup", Log: log, Room: *f.a.execLookup("lead", "ticket-1")}
	for _, r := range f.a.outboxes["lead"] {
		rec.Messages = append(rec.Messages, roomarchive.Message{Seq: r.seq, Envelope: r.envelope})
	}
	if err := roomarchive.Keep(t.Context(), f.store, rec); err != nil {
		t.Fatal(err)
	}
	if err := f.a.removeFromLog(t.Context(), rec.Messages[0].Seq); err != nil {
		t.Fatal(err)
	}
	if err := f.a.removeFromLog(t.Context(), rec.Messages[0].Seq); err == nil {
		t.Fatal("removing a missing message must report an error")
	}
	f.a = f.open()
	if err := f.a.CleanRooms(t.Context(), time.Now().Add(48*time.Hour)); err != nil || f.inLog(second) {
		t.Fatalf("the rest stayed: %v", err)
	}
	if got, err := roomarchive.Load(t.Context(), f.store, "cleanup", "ticket-1", ""); err != nil || len(got.Messages) != 2 {
		t.Fatalf("the archive lost a message: %+v, %v", got, err)
	}
}

func TestCleanRoomsReportsAPermanentLog(t *testing.T) {
	f := newCleanupFixture(t, false)
	f.room("ticket-1")
	_, seq := f.post("lead", "ticket-1", "builder", "ticket-1", "Forever")
	f.close("ticket-1")
	if err := f.a.CleanRooms(t.Context(), time.Now().Add(48*time.Hour)); !buserr.HasCode(err, "log_permanent") || !f.inLog(seq) {
		t.Fatalf("error = %v", err)
	}
	if _, err := roomarchive.Load(t.Context(), f.store, "cleanup", "ticket-1", ""); !buserr.HasCode(err, "archive_not_found") {
		t.Fatalf("a permanent log must not start an archive: %v", err)
	}
}

func TestServeCleansRoomsAtStart(t *testing.T) {
	f := newCleanupFixture(t, true)
	f.room("ticket-1")
	_, seq := f.post("lead", "ticket-1", "builder", "ticket-1", "Old work")
	f.event(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_ArchiveRoom{ArchiveRoom: &agentbusv2.ArchiveRoomEvent{
		Name: "ticket-1", At: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)}}})
	logged := make(chan string, 4)
	f.opts.Logf = func(format string, args ...any) { logged <- fmt.Sprintf(format, args...) }
	a, err := New(f.js, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	select {
	case line := <-logged:
		if !strings.Contains(line, "archived room ticket-1 and removed 1 messages") {
			t.Fatalf("log = %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the authority did not clean the room")
	}
	cancel()
	if err := <-done; err != nil || f.inLog(seq) {
		t.Fatalf("Serve = %v", err)
	}
}
