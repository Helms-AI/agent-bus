package router

import (
	"context"
	"errors"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type chatTransport struct {
	*adapters.FakeAdapter
	transport      string
	room           adapters.Room
	members        []adapters.RoomMember
	posts          []adapters.InboundMessage
	lookups, lists int
	offline        bool
}

func (ad *chatTransport) Type() string { return ad.transport }
func (ad *chatTransport) History(context.Context, adapters.HistoryFilter) ([]adapters.InboundMessage, error) {
	return ad.posts, nil
}
func (ad *chatTransport) VisibleRoom(context.Context, string) (*adapters.Room, error) {
	ad.lookups++
	if ad.offline {
		return nil, errors.New("room unavailable")
	}
	return &ad.room, nil
}
func (ad *chatTransport) Members(context.Context, string) ([]adapters.RoomMember, error) {
	ad.lists++
	return ad.members, nil
}

type chatFixture struct {
	reader                  *Router
	sender, peer            *identity.Session
	transport               *chatTransport
	directory               *chatDirectory
	grant, agents, registry map[string]any
}

type chatDirectory struct {
	identity.Directory
	source  string
	watched string
	offline bool
	reads   int
}

func (dir *chatDirectory) Type() string { return dir.source }

func (dir *chatDirectory) Read(ctx context.Context, key string) (map[string]any, error) {
	if key == dir.watched {
		dir.reads++
		if dir.offline {
			return nil, errors.New("directory unavailable")
		}
	}
	return dir.Directory.Read(ctx, key)
}

func newChatFixture(t *testing.T) *chatFixture {
	t.Helper()
	dir := &chatDirectory{Directory: identity.NewFileDirectory(t.TempDir()), source: "nats"}
	agents := map[string]any{
		"reader": map[string]any{"may_send": "*"},
		"peer":   map[string]any{"may_send": []string{"HANDOFF"}},
	}
	registry := map[string]any{"agents": agents}
	join := func(name string) *identity.Session {
		t.Helper()
		root := t.TempDir()
		session, err := identity.EnsureIdentity(t.Context(), identity.EnsureOptions{
			Root: root, CWD: root, Principal: name, Host: "codex", Session: name + "-session",
			CollisionPolicy: "name", Directory: dir, Registry: registry,
		})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	sender, peer := join("visitor"), join("peer")
	grant := map[string]any{"receiver": "reader", "room": "studio", "device": sender.Device}
	registry["signed_room_chat"] = map[string]any{"visitor": grant}
	ad := &chatTransport{
		FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "nats", Agent: "reader"}),
		transport:   "nats", room: adapters.Room{Name: "studio", Private: true, State: "open"},
		members: []adapters.RoomMember{{Address: "reader", Status: "member"}, {Address: "visitor", Status: "member"}},
	}
	reader := New(Options{
		Self: "reader", Identity: join("reader"), State: state.NewFileState(t.TempDir()),
		Routes: []string{"nats"}, Adapters: map[string]adapters.Adapter{"nats": ad},
		RawConfig: map[string]any{"registry": registry},
	})
	dir.watched = "sessions." + sender.ID
	return &chatFixture{reader: reader, sender: sender, peer: peer, transport: ad, directory: dir, grant: grant, agents: agents, registry: registry}
}

func (f *chatFixture) post(t *testing.T, id string, edit func(*envelope.Envelope)) *envelope.Envelope {
	t.Helper()
	room := "studio"
	e, err := envelope.CreateEnvelope(envelope.CreateInput{ID: id, From: "visitor", To: room, Room: &room,
		Marker: "PROGRESS", Subject: "Chat", Body: "Hello everyone", Needs: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(e)
	}
	sender := f.sender
	if e.From == "peer" {
		sender = f.peer
	}
	e, err = sender.SignEnvelope(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := envelope.Validate(e); err != nil {
		t.Fatalf("%s fixture: %v", id, err)
	}
	f.transport.posts = append(f.transport.posts, adapters.InboundMessage{Envelope: e, Cursor: id})
	return e
}

func (f *chatFixture) receive(t *testing.T) *ReceiveResult {
	t.Helper()
	result, err := f.reader.Receive(t.Context(), ReceiveFilter{DryRun: true, IncludeHandled: true, Chronological: true})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSignedRoomChatAdmitsOnlySignedBroadcasts(t *testing.T) {
	f := newChatFixture(t)
	chat := f.post(t, "one", nil)
	f.post(t, "two", func(e *envelope.Envelope) { e.Marker = "NOTE" })
	f.post(t, "three", func(e *envelope.Envelope) { e.From = "peer"; e.To = "reader"; e.Room = nil; e.Marker = "HANDOFF" })
	f.post(t, "four", func(e *envelope.Envelope) { e.From = "peer" })
	// An opt-in chat grant must never enroll the sender for other operations.
	if f.reader.Identity.VerifyEnvelope(chat) || f.reader.maySend("visitor", "PROGRESS") {
		t.Fatal("ordinary trust was broadened")
	}
	got := f.receive(t)
	if len(got.Messages) != 3 || len(got.Rejected) != 1 || got.Rejected[0].ID != "four" {
		t.Fatalf("expected two signed room notes and one ordinary permitted handoff, got %+v", got)
	}
	for _, msg := range got.Messages {
		if !msg.SignatureVerified {
			t.Fatalf("unverified message %s", msg.Envelope.ID)
		}
	}
	if f.transport.lists != 1 || f.transport.lookups != 1 || f.directory.reads != 1 {
		t.Fatalf("expected one roster, room and directory read per page, got %d, %d and %d", f.transport.lists, f.transport.lookups, f.directory.reads)
	}
	f.directory.offline = true
	if got := f.receive(t); len(got.Messages) != 1 || got.Messages[0].Envelope.From != "peer" {
		t.Fatalf("reused stale directory trust: %+v", got)
	}
	f.directory.offline = false
	f.grant["device"] = f.peer.Device
	if got := f.receive(t); len(got.Messages) != 1 || got.Messages[0].Envelope.From != "peer" {
		t.Fatalf("reused stale pin: %+v", got)
	}
	f.grant["device"] = f.sender.Device
	f.transport.members[1].Status = "left"
	if got := f.receive(t); len(got.Messages) != 1 || got.Messages[0].Envelope.From != "peer" {
		t.Fatalf("departure did not revoke guest: %+v", got)
	}
	f.transport.members[1].Status = "member"
	delete(f.registry, "signed_room_chat")
	if got := f.receive(t); len(got.Messages) != 1 || got.Messages[0].Envelope.From != "peer" {
		t.Fatalf("ordinary closed registry admitted a guest: %+v", got)
	}
}

func TestSignedRoomChatDeniesNonChatTraffic(t *testing.T) {
	f := newChatFixture(t)
	f.post(t, "direct", func(e *envelope.Envelope) { e.To = "reader"; e.Room = nil })
	f.post(t, "context", func(e *envelope.Envelope) { e.To = "reader" })
	f.post(t, "elsewhere", func(e *envelope.Envelope) { *e.Room = "elsewhere"; e.To = *e.Room })
	f.post(t, "handoff", func(e *envelope.Envelope) { e.Marker = "HANDOFF" })
	f.post(t, "control", func(e *envelope.Envelope) { e.Marker = "INVITE" })
	f.post(t, "enroll", func(e *envelope.Envelope) { e.Marker = "ENROLL-APPROVED" })
	f.post(t, "needs", func(e *envelope.Envelope) { e.Needs = "answer" })
	f.post(t, "ref", func(e *envelope.Envelope) { e.Refs = []string{"urn:task:change"} })
	f.post(t, "thread", func(e *envelope.Envelope) { e.Thread = "task-thread" })
	f.post(t, "reply", func(e *envelope.Envelope) { id := "parent"; e.ReplyTo = &id })
	f.post(t, "ttl", func(e *envelope.Envelope) { ttl := 60.0; e.TTL = &ttl })
	f.post(t, "alias", func(e *envelope.Envelope) { e.From = f.sender.Address })
	f.post(t, "machine", func(e *envelope.Envelope) { e.Body = "visitor: PROGRESS key=PROJ-1 state=running" })
	f.post(t, "unsigned", nil).SessionAuth = nil
	f.post(t, "unsigned-control", func(e *envelope.Envelope) { e.Marker = "JOIN" }).SessionAuth = nil
	f.post(t, "tampered", nil).Body = "Changed"
	got := f.receive(t)
	if len(got.Messages) != 0 || len(got.Rejected) != len(f.transport.posts) {
		t.Fatalf("accepted out-of-scope traffic: %+v", got)
	}
}

func TestSignedRoomChatRejectsAlternateMailbox(t *testing.T) {
	f := newChatFixture(t)
	root := t.TempDir()
	alias, err := identity.EnsureIdentity(t.Context(), identity.EnsureOptions{
		Root: root, CWD: root, Principal: "visitor", Host: "codex", Session: "alternate",
		CollisionPolicy: "separate", Directory: f.directory,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.sender = alias
	f.grant["device"] = alias.Device
	f.post(t, "bad-policy", nil)
	f.post(t, "alias", func(e *envelope.Envelope) { e.From = alias.Address; e.Marker = "JOIN" })
	f.post(t, "claimed-person", func(e *envelope.Envelope) { e.From = alias.Address; e.Marker = "JOIN" })
	f.transport.posts[2].Kind = "person"
	f.post(t, "unsigned-alias", func(e *envelope.Envelope) { e.From = alias.Address; e.Marker = "JOIN" }).SessionAuth = nil
	if got := f.receive(t); len(got.Messages) != 0 || len(got.Rejected) != 4 {
		t.Fatalf("trusted alternate mailbox: %+v", got)
	}
}

func TestSignedRoomChatFailsClosed(t *testing.T) {
	for name, change := range map[string]func(*chatFixture){
		"no verification":    func(f *chatFixture) { f.reader.Identity = nil },
		"wrong device":       func(f *chatFixture) { f.grant["device"] = f.peer.Device },
		"missing pin":        func(f *chatFixture) { delete(f.grant, "device") },
		"unknown key":        func(f *chatFixture) { f.grant["extra"] = true },
		"wrong reader":       func(f *chatFixture) { f.grant["receiver"] = "other" },
		"empty registry":     func(f *chatFixture) { f.registry["agents"] = map[string]any{} },
		"malformed registry": func(f *chatFixture) { f.registry["agents"] = true },
		"conflicting grant":  func(f *chatFixture) { f.agents["visitor"] = map[string]any{"may_send": "*"} },
		"wrong transport":    func(f *chatFixture) { f.transport.transport = "local" },
		"offline directory":  func(f *chatFixture) { f.directory.source = "filesystem" },
		"archived room":      func(f *chatFixture) { f.transport.room.State = "archived" },
		"public room":        func(f *chatFixture) { f.transport.room.Private = false },
		"other room":         func(f *chatFixture) { f.transport.room.Name = "other" },
		"reader left":        func(f *chatFixture) { f.transport.members[0].Status = "left" },
		"invited only":       func(f *chatFixture) { f.transport.members[1].Status = "invited" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newChatFixture(t)
			f.post(t, "attempt", nil)
			change(f)
			if got := f.receive(t); len(got.Messages) != 0 || len(got.Rejected) != 1 {
				t.Fatalf("invalid grant admitted a post: %+v", got)
			}
		})
	}
}

func TestSignedRoomChatTemporaryFailureIsRetryable(t *testing.T) {
	f := newChatFixture(t)
	f.post(t, "retry", nil)
	f.transport.offline = true
	result, err := f.reader.Receive(t.Context(), ReceiveFilter{})
	if err != nil || len(result.Messages) != 0 {
		t.Fatalf("offline admission: %+v, %v", result, err)
	}
	f.transport.offline = false
	if got := f.receive(t); len(got.Messages) != 1 {
		t.Fatalf("temporary failure hid chat after recovery: %+v", got)
	}
}
