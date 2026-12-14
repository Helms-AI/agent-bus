package router

import (
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

func TestLatestPageMergesTailsWithoutReorderingEachTransport(t *testing.T) {
	makeItem := func(route, id, timestamp string) InboxItem {
		return InboxItem{Adapter: route, Cursor: id, Envelope: &envelope.Envelope{ID: id, TS: timestamp}}
	}
	items := []InboxItem{
		makeItem("local", "a", "2026-01-01T08:00:10Z"),
		makeItem("local", "b", "2026-01-01T08:00:05Z"),
		makeItem("nats", "c", "2026-01-01T08:00:03Z"),
		makeItem("nats", "d", "2026-01-01T08:00:05Z"),
		makeItem("other", "e", "2026-01-01T08:00:01Z"),
	}
	for _, test := range []struct {
		start, end, limit int
		want              []string
	}{
		{0, 0, 2, nil},
		{0, 2, 1, []string{"b"}},
		{0, 5, 3, []string{"a", "b", "d"}},
		{0, 5, 9, []string{"e", "c", "a", "b", "d"}},
	} {
		page := latestPage(items[test.start:test.end], test.limit)
		var got []string
		for _, item := range page {
			got = append(got, item.Cursor)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("page %+v: got %v, want %v", test, got, test.want)
		}
	}
	page := latestPage(items[:2], 1)
	page[0].Cursor = "mutated"
	if items[1].Cursor != "b" {
		t.Fatal("page aliases original transport items")
	}
	if !(ChronologicalInboxStrategy{}).PreservesTransportOrder() || (PriorityInboxStrategy{}).PreservesTransportOrder() {
		t.Fatal("inbox strategy order capability is inconsistent")
	}
}

func TestMatchesReplyScopesOrdinaryAndDirectedRequests(t *testing.T) {
	room, otherRoom, requestID := "room", "other", "request"
	direct := envelope.Envelope{ID: requestID, From: "alpha", To: "beta", Thread: "topic", Needs: "answer"}
	broadcast := direct
	broadcast.To, broadcast.Room = room, &room
	directed := broadcast
	directed.Refs = []string{(envelope.Attention{Mentions: []string{"beta"}, Responders: []string{"beta"}}).Reference()}
	ownerOf := func(address string) string { return strings.SplitN(address, ".", 2)[0] }
	reply := envelope.Envelope{From: "beta", To: "alpha", Thread: "topic", Marker: "ANSWER", ReplyTo: &requestID}
	roomReply := reply
	roomReply.To, roomReply.Room = room, &room
	wrongRoom := roomReply
	wrongRoom.To, wrongRoom.Room = otherRoom, &otherRoom
	alternate := reply
	alternate.From = "beta.session"
	directedAlternate := roomReply
	directedAlternate.From = alternate.From
	wrongThread := reply
	wrongThread.Thread = "different"
	noReference := reply
	noReference.ReplyTo = nil
	wrongID := reply
	id := "unrelated"
	wrongID.ReplyTo = &id
	ack := roomReply
	ack.Marker = "ACK"
	echo := reply
	echo.From = "alpha"
	wrongRecipient := reply
	wrongRecipient.To = "gamma"
	for _, test := range []struct {
		name           string
		sent           SentMessage
		reply          *envelope.Envelope
		verified, want bool
	}{
		{"missing question", SentMessage{}, &reply, false, false},
		{"missing answer", SentMessage{Envelope: &direct}, nil, false, false},
		{"direct", SentMessage{Envelope: &direct}, &reply, false, true},
		{"message from requester", SentMessage{Envelope: &direct}, &echo, false, false},
		{"missing reference", SentMessage{Envelope: &direct}, &noReference, false, false},
		{"wrong reference", SentMessage{Envelope: &direct}, &wrongID, false, false},
		{"wrong thread", SentMessage{Envelope: &direct}, &wrongThread, false, false},
		{"wrong recipient", SentMessage{Envelope: &direct}, &wrongRecipient, true, false},
		{"broadcast cannot answer direct", SentMessage{Envelope: &direct}, &roomReply, true, false},
		{"other mailbox without resolution", SentMessage{Envelope: &direct}, &alternate, false, false},
		{"same principal answers direct", SentMessage{Envelope: &direct, ownerOf: ownerOf}, &alternate, false, true},
		{"legacy broadcast", SentMessage{Envelope: &broadcast}, &roomReply, false, true},
		{"unrelated room", SentMessage{Envelope: &broadcast}, &wrongRoom, true, false},
		{"outbox recipients", SentMessage{Envelope: &broadcast, Recipients: []string{"beta"}}, &reply, false, true},
		{"nonrecipient", SentMessage{Envelope: &broadcast, Recipients: []string{"gamma"}}, &reply, false, false},
		{"named responder", SentMessage{Envelope: &directed}, &roomReply, true, true},
		{"unsigned response", SentMessage{Envelope: &directed}, &roomReply, false, false},
		{"private response", SentMessage{Envelope: &directed}, &reply, true, false},
		{"named responder requires exact address", SentMessage{Envelope: &directed, ownerOf: ownerOf}, &directedAlternate, true, false},
		{"named responder requires answer", SentMessage{Envelope: &directed}, &ack, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.sent.MatchesReply(InboxItem{Envelope: test.reply, SignatureVerified: test.verified}); got != test.want {
				t.Fatalf("MatchesReply = %v, want %v", got, test.want)
			}
		})
	}
}
