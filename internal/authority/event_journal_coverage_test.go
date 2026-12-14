package authority

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

func TestAuthorityJournalReplaysRoomPatchesAndDeduplicatesDelivery(t *testing.T) {
	url, stop := startTestJetStreamServer(t)
	t.Cleanup(stop)
	ctx := t.Context()
	opts := Options{Client: natsutil.ClientConfig{Servers: []string{url}, Namespace: "journal-review"}}
	js, err := natsutil.OpenJetStream(ctx, opts.Client, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	open := func(provision bool) *Authority {
		t.Helper()
		a, err := New(js, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		if err := a.Setup(ctx, provision); err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := open(true)
	if a.Paths().Namespace != opts.Client.Namespace {
		t.Fatal("authority lost its configured stream namespace")
	}
	if _, err := a.publishEvent(ctx, nil); !buserr.HasCode(err, "bad_event") {
		t.Fatalf("empty journal event error = %v", err)
	}
	rec := func(event *agentbusv2.BackboneEvent) uint64 {
		t.Helper()
		sequence, err := a.publishEvent(ctx, event)
		if err != nil || sequence == 0 {
			t.Fatalf("journal append failed: %d (%v)", sequence, err)
		}
		return sequence
	}

	room, subject := "review", "Original subject"
	rec(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_CreateRoom{CreateRoom: &agentbusv2.CreateRoomEvent{
		Room: wire.RoomToProto(adapters.Room{Name: room, Owner: "owner", State: "open", Subject: &subject, Private: true,
			Refs: []string{"https://example.test/original"}}),
	}}})
	rec(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Members{Members: &agentbusv2.MembersEvent{
		Name: room,
		Changes: []*agentbusv2.MemberChange{nil, {Address: "reader", Status: "member"},
			{Address: "incomplete"}, {Status: "member"}},
	}}})
	purpose := "Keep reviewed changes"
	rec(&agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_UpdateRoom{UpdateRoom: &agentbusv2.UpdateRoomEvent{
		Name:    room,
		Changes: &agentbusv2.RoomUpdateChanges{Purpose: &purpose, ClearSubject: true, ReplaceRefs: true},
	}}})
	message, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "owner", To: room, Room: &room, Marker: "PROGRESS", Subject: "Status", Body: "Review complete",
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func() *agentbusv2.BackboneEvent {
		return &agentbusv2.BackboneEvent{Body: &agentbusv2.BackboneEvent_Post{Post: &agentbusv2.PostEvent{
			Envelope: wire.EnvelopeToProto(message), Targets: []string{"", "reader"},
		}}}
	}
	first := rec(post())
	second := rec(post())
	if second <= first {
		t.Fatalf("stream sequence failed to advance: %d, %d", first, second)
	}
	input := canonicalInputFromProtoRequest(&agentbusv2.AuthorityRPCRequest{
		Payload: &agentbusv2.AuthorityRPCRequest_ArchiveRoom{ArchiveRoom: &agentbusv2.RoomActionRequest{Room: room}},
	})
	if _, err := a.opArchive(ctx, "reader", input); !buserr.HasCode(err, "forbidden") {
		t.Fatalf("regular member archive error = %v", err)
	}
	for range 2 {
		archived, err := a.opArchive(ctx, "owner", input)
		state, typed := archived.(adapters.Room)
		if err != nil || !typed || state.State != "archived" || state.ArchivedAt == nil {
			t.Fatalf("archive did not preserve terminal room state: %+v (%v)", archived, err)
		}
	}
	replayed := open(false)
	for _, authority := range []*Authority{a, replayed} {
		got := authority.execLookup("reader", room)
		if got == nil || got.State != "archived" || got.Purpose != purpose || got.Subject != nil ||
			got.Refs == nil || len(got.Refs) != 0 || got.Address != "nats:journal-review/review" {
			t.Fatalf("replay changed patched room state: %+v", got)
		}
		members, err := authority.execMembers("reader", room)
		if err != nil || len(members) != 2 || members[0].Address != "owner" || members[1].Address != "reader" {
			t.Fatalf("partial membership appeared in the journal view: %+v (%v)", members, err)
		}
		inbox, more, _, err := authority.execHistory("reader", "reader", "inbox", "", 10, "", &room)
		if err != nil || more || len(inbox) != 1 || inbox[0].seq != first || inbox[0].envelope.ID != message.ID {
			t.Fatalf("duplicate replay changed delivery cursor: %+v (%v)", inbox, err)
		}
		if authority.execLookup("outside", room) != nil {
			t.Fatal("private room became externally visible")
		}
	}
	if a.lastSeq != second+1 || replayed.lastSeq != a.lastSeq {
		t.Fatalf("repeated archive grew the journal: live=%d replay=%d", a.lastSeq, replayed.lastSeq)
	}
}
