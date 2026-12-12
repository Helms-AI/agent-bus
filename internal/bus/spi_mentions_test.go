package bus

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
	"github.com/ryanhelms/agent-bus/internal/state"
)

type roomPeer struct {
	*MultiContractSPIHandler
	address string
}

func joinSPIConversation(t *testing.T, room string, h *MultiContractSPIHandler, owner bool) roomPeer {
	t.Helper()
	bc, err := h.openContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if owner {
		private := false
		_, err = bc.Router.Rooms.Create(t.Context(), adapters.CreateRoomInput{Name: room}, &private)
	} else {
		_, err = bc.Router.Rooms.Join(t.Context(), room)
	}
	if err != nil {
		t.Fatal(err)
	}
	return roomPeer{h, bc.Router.Self}
}

func (p roomPeer) summary(t *testing.T, countsOnly bool) string {
	t.Helper()
	bc, err := p.openContext(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	return strings.Join(bc.attentionSummary(t.Context(), countsOnly), "\n")
}

func (p roomPeer) read(t *testing.T, params spi.MessagingInboxParams) spi.MessagingInboxResult {
	t.Helper()
	return messageCall[spi.MessagingInboxResult](t, p.MultiContractSPIHandler, "inbox", params)
}

func (p roomPeer) post(t *testing.T, op string, params spi.MessagingSendParams) spi.MessagingSendResult {
	t.Helper()
	res := messageCall[spi.MessagingSendResult](t, p.MultiContractSPIHandler, op, params)
	if !res.Delivered || res.MessageID == nil {
		t.Fatalf("%s receipt: %+v", op, res)
	}
	return res
}

func (p roomPeer) outstanding(t *testing.T) []spi.AgentMessage {
	t.Helper()
	return messageCall[spi.MessagingOutstandingResult](t, p.MultiContractSPIHandler, "outstanding", spi.MessagingOutstandingParams{}).Requests
}

func (p roomPeer) status(t *testing.T) spi.MessagingStatusResult {
	t.Helper()
	return messageCall[spi.MessagingStatusResult](t, p.MultiContractSPIHandler, "status", spi.MessagingStatusParams{})
}

func TestSPIOperatorMentionRequiresBoundParticipant(t *testing.T) {
	for _, transport := range []string{"local", "jetstream"} {
		t.Run(transport, func(t *testing.T) {
			peer := conversationPeerFactory(t, transport == "jetstream")
			room := "messaging"
			sender := joinSPIConversation(t, room, peer("alpha"), true)
			agent := peer("beta")
			agent.opts.Env["AGENT_BUS_OPERATOR_HANDLE"] = "casey"
			agent.opts.Env["AGENT_BUS_OPERATOR_NAME"] = "Casey"
			attributed := joinSPIConversation(t, room, agent, false)
			opts := agent.opts
			opts.Env = maps.Clone(opts.Env)
			opts.Env["AGENT_BUS_ACTOR_KIND"] = "operator"
			opts.Env["AGENT_BUS_SESSION_ID"] = "session-operator"
			human := NewMultiContractSPIHandler(opts)
			before := messageCall[spi.MessagingStatusResult](t, human, "status", spi.MessagingStatusParams{})
			if before.Endpoint != "" || before.ActorKind != "" {
				t.Fatalf("unregistered operator claimed a mailbox: %+v", before)
			}
			operator := joinSPIConversation(t, room, human, false)
			if got := attributed.status(t); !got.Connected || got.ActorKind != spi.MessagingAgent || got.Endpoint != attributed.address {
				t.Fatalf("agent attribution conferred operator role: %+v", got)
			}
			if got := operator.status(t); !got.Connected || got.ActorKind != spi.MessagingOperator || got.Endpoint != operator.address {
				t.Fatalf("operator status: %+v", got)
			}
			post := spi.MessagingSendParams{To: room, Room: &room, Body: "@casey FYI. The checkpoints are verified."}
			delivered := sender.post(t, "send", post)
			personal := spi.MessagingInboxParams{MentionedOnly: true}
			if got := operator.read(t, personal); len(got.Messages) != 1 || got.Messages[0].ID != *delivered.MessageID || got.Messages[0].Body != post.Body || !slices.Equal(got.Messages[0].Mentions, []string{operator.address}) {
				t.Fatalf("incomplete operator notice: %+v", got)
			}
			if got := attributed.read(t, personal); len(got.Messages) != 0 {
				t.Fatalf("human mention sent to attributed agent: %+v", got)
			}
			opts.Env["AGENT_BUS_VIEWING_ROOM"] = room
			bc, err := human.openContext(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			_ = bc.Close()
			delete(opts.Env, "AGENT_BUS_VIEWING_ROOM")
			if got := operator.status(t); got.ActorKind != "" {
				t.Fatalf("viewer offered personal notifications: %+v", got)
			}
			if got := messageRequest(t, human, "inbox", personal); got.OK || got.Error.Code != spi.ErrPermissionDenied {
				t.Fatalf("viewer read earlier personal notice: %+v", got)
			}
		})
	}
}

func TestSPIDirectedRoomReplyAndCursors(t *testing.T) {
	for _, transport := range []string{"local", "jetstream"} {
		t.Run(transport, func(t *testing.T) {
			peer := conversationPeerFactory(t, transport == "jetstream")
			room := "messaging"
			alpha := joinSPIConversation(t, room, peer("alpha"), true)
			beta := joinSPIConversation(t, room, peer("beta"), false)
			gamma := joinSPIConversation(t, room, peer("gamma"), false)
			note := alpha.post(t, "send", spi.MessagingSendParams{
				To: room, Room: &room, Body: "The checkpoints are ready.", Mentions: []string{"gamma"},
			})
			if !slices.Equal(note.Mentions, []string{gamma.address}) || len(note.Responders) != 0 || len(alpha.outstanding(t)) != 0 {
				t.Fatalf("plain mention produced a request: %+v", note)
			}
			filter := spi.MessagingInboxParams{MentionedOnly: true, Limit: 1}
			if got := beta.read(t, filter); len(got.Messages) != 0 {
				t.Fatalf("room context became personal attention: %+v", got)
			}
			ask := spi.MessagingSendParams{
				To: room, Room: &room, Body: "Verify the checkpoints and reply here.", Refs: []string{"doc:checkpoints"},
				SubmissionID: "checks.1", ConversationID: "checks", Mentions: []string{"@gamma"}, Responders: []string{"beta"},
			}
			request := alpha.post(t, "ask", ask)
			retry := alpha.post(t, "ask", ask)
			wantMentions := []string{beta.address, gamma.address}
			slices.Sort(wantMentions)
			if *retry.MessageID != *request.MessageID || !slices.Equal(request.Mentions, wantMentions) ||
				!slices.Equal(request.Responders, []string{beta.address}) {
				t.Fatalf("incorrect attention on request or retry: %+v %+v", request, retry)
			}
			changed := ask
			changed.Responders = []string{"gamma"}
			if res := messageRequest(t, alpha.MultiContractSPIHandler, "ask", changed); res.OK || res.Error.Code != spi.ErrInvalidParams {
				t.Fatalf("accepted different responders for same submission: %+v", res)
			}
			page := beta.read(t, filter)
			if len(page.Messages) != 1 || page.NextCursor == "" {
				t.Fatalf("missing alert: %+v", page)
			}
			q := page.Messages[0]
			if q.ID != *request.MessageID || q.To != room || q.Needs != "answer" || !slices.Equal(q.Mentions, wantMentions) ||
				!slices.Equal(q.Responders, request.Responders) || !slices.Equal(q.Refs, ask.Refs) {
				t.Fatalf("signed reference projection: %+v", q)
			}
			filter.Cursor = page.NextCursor
			beta.MultiContractSPIHandler = NewMultiContractSPIHandler(beta.opts)
			if resumed := beta.read(t, filter); len(resumed.Messages) != 0 || resumed.NextCursor != filter.Cursor {
				t.Fatalf("duplicate after reconnect: %+v", resumed)
			}
			full := beta.read(t, spi.MessagingInboxParams{})
			if !slices.ContainsFunc(full.Messages, func(m spi.AgentMessage) bool { return m.ID == *note.MessageID }) {
				t.Fatal("personal cursor consumed ordinary room context")
			}
			for _, invalid := range []spi.MessagingInboxParams{{Cursor: filter.Cursor}, {MentionedOnly: true, Cursor: full.NextCursor}} {
				if res := messageRequest(t, beta.MultiContractSPIHandler, "inbox", invalid); res.OK || res.Error.Code != spi.ErrInvalidParams {
					t.Fatalf("cursor crossed filters: %+v", res)
				}
			}
			if s := beta.summary(t, false); !strings.Contains(s, "questions=1") || !strings.Contains(s, "Answer requested by "+alpha.address) {
				t.Fatalf("missing personal question: %s", s)
			}
			if s := gamma.summary(t, false); !strings.Contains(s, "questions=0") || !strings.Contains(s, "mentions=2") || strings.Contains(s, "Answer requested by") {
				t.Fatalf("FYI recipient treated as responder: %s", s)
			}
			if s := gamma.summary(t, true); !strings.Contains(s, "mentions=2") || strings.Contains(s, q.ID) || strings.Contains(s, alpha.address) {
				t.Fatalf("counts preference leaked identifiers: %s", s)
			}
			other := gamma.post(t, "reply", spi.MessagingSendParams{ReplyTo: q.ID, Body: "I have an answer too."})
			// Beta can read and dismiss the room conversation independently.
			messageCall[spi.MessagingAckResult](t, beta.MultiContractSPIHandler, "ack", spi.MessagingAckParams{MessageID: *other.MessageID})
			if got := alpha.outstanding(t); len(got) != 1 || !slices.Equal(got[0].Awaiting, request.Responders) {
				t.Fatalf("FYI recipient closed the question: %+v", got)
			}
			if s := alpha.summary(t, false); !strings.Contains(s, "Waiting on "+beta.address) || !strings.Contains(s, "answers=0") {
				t.Fatalf("wrong waiting status: %s", s)
			}
			answer := beta.post(t, "reply", spi.MessagingSendParams{
				ReplyTo: q.ID, Body: "Verified. Can you confirm receipt?", Responders: []string{alpha.address},
			})
			if !slices.Equal(answer.Mentions, []string{alpha.address}) || !slices.Equal(answer.Responders, answer.Mentions) || len(alpha.outstanding(t)) != 0 {
				t.Fatalf("wrong nested request: %+v", answer)
			}
			if got := beta.outstanding(t); len(got) != 1 || got[0].ReplyTo != q.ID || got[0].ConversationID != "checks" || !slices.Equal(got[0].Awaiting, answer.Responders) {
				t.Fatalf("incorrect follow-up metadata: %+v", got)
			}
			alpha.post(t, "reply", spi.MessagingSendParams{ReplyTo: *answer.MessageID, Body: "Received.", Mentions: []string{beta.address}})
			for _, countsOnly := range []bool{false, true} {
				if s := beta.summary(t, countsOnly); !strings.Contains(s, "answers=1, mentions=1") {
					t.Fatalf("mentioned reply missing from counts: %s", s)
				}
			}
			if got := beta.outstanding(t); len(got) != 0 {
				t.Fatalf("follow-up still pending: %+v", got)
			}
		})
	}
}

func TestSPIDirectReplyRetainsRoomPrivacy(t *testing.T) {
	for _, transport := range []string{"local", "jetstream"} {
		t.Run(transport, func(t *testing.T) {
			peer := conversationPeerFactory(t, transport == "jetstream")
			room := "messaging"
			alpha := joinSPIConversation(t, room, peer("alpha"), true)
			beta := joinSPIConversation(t, room, peer("beta"), false)
			gamma := joinSPIConversation(t, room, peer("gamma"), false)
			q := alpha.post(t, "ask", spi.MessagingSendParams{To: beta.address, Room: &room, Body: "Can you confirm privately?"})
			for _, invalid := range []spi.MessagingSendParams{
				{To: room, ReplyTo: *q.MessageID, Room: &room, Body: "Please read this."},
				{To: alpha.address, ReplyTo: *q.MessageID, Room: &room, Body: "Please read this.", Mentions: []string{gamma.address}},
			} {
				if got := messageRequest(t, beta.MultiContractSPIHandler, "reply", invalid); got.OK || got.Error.Code != spi.ErrInvalidParams {
					t.Fatalf("broadened direct reply: %+v", got)
				}
			}
			recipient := alpha.address
			if transport == "local" {
				// Local peers share a trusted device and may use the verified principal.
				recipient = "alpha"
			}
			answer := beta.post(t, "reply", spi.MessagingSendParams{To: recipient, Room: &room, ReplyTo: *q.MessageID, Body: "Confirmed."})
			inbox := alpha.read(t, spi.MessagingInboxParams{})
			if !slices.ContainsFunc(inbox.Messages, func(m spi.AgentMessage) bool {
				return m.ID == *answer.MessageID && m.ReplyTo == *q.MessageID && m.To == alpha.address && m.Room != nil && *m.Room == room
			}) || len(alpha.outstanding(t)) != 0 {
				t.Fatalf("missing private reply or pending: %+v", inbox)
			}
			bystander := gamma.read(t, spi.MessagingInboxParams{})
			if slices.ContainsFunc(bystander.Messages, func(m spi.AgentMessage) bool {
				return m.ID == *answer.MessageID || m.ID == *q.MessageID
			}) {
				t.Fatal("direct conversation leaked to the room")
			}
		})
	}
}

func TestSPIMentionQuietHoursKeepUrgentCheckpointIndependent(t *testing.T) {
	a, b := conversationPeers(t, false)
	room := "quiet"
	alpha := joinSPIConversation(t, room, a, true)
	beta := joinSPIConversation(t, room, b, false)
	otherDay := int(time.Now().UTC().Add(48*time.Hour).Weekday()+6)%7 + 1
	registry := filepath.Join(b.opts.CWD, "registry.json")
	data := fmt.Sprintf(`{"agents":{"%s":{"may_send":"*"},"%s":{"may_send":"*","hours":{"days":[%d],"tz":"UTC"}}}}`, alpha.address, beta.address, otherDay)
	if err := os.WriteFile(registry, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	post := spi.MessagingSendParams{To: room, Room: &room, Body: "Please check the new note.", Mentions: []string{beta.address}}
	held := alpha.post(t, "send", post)
	blocked := "BLOCKED"
	post.Marker = &blocked
	urgent := alpha.post(t, "send", post)
	filter := spi.MessagingInboxParams{MentionedOnly: true, Limit: 1}
	first := beta.read(t, filter)
	if len(first.Messages) != 1 || first.Messages[0].ID != *urgent.MessageID {
		t.Fatalf("held mention leaked or blocked an urgent alert: %+v", first)
	}
	filter.Cursor = first.NextCursor
	if quiet := beta.read(t, filter); len(quiet.Messages) != 0 {
		t.Fatalf("quiet hours did not suppress alerts: %+v", quiet)
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	next := beta.read(t, filter)
	if len(next.Messages) != 1 || next.Messages[0].ID != *held.MessageID {
		t.Fatalf("held mention lost: %+v", next)
	}
	filter.Cursor = next.NextCursor
	if got := beta.read(t, filter); len(got.Messages) > 0 {
		t.Fatalf("duplicate urgent alert on release: %+v", got)
	}
}

func TestSPIRejectsInjectedAttentionReference(t *testing.T) {
	alpha, _ := conversationPeers(t, false)
	ref := envelope.Attention{Mentions: []string{"beta"}}.Reference()
	if got := messageRequest(t, alpha, "send", spi.MessagingSendParams{To: "beta", Body: "Hello.", Refs: []string{ref}}); got.OK || got.Error.Code != spi.ErrInvalidParams {
		t.Fatalf("accepted forged attention metadata: %+v", got)
	}
}

type interruptedAnnouncements struct {
	state.Store
	attempts int
}

func (s *interruptedAnnouncements) MarkAnnounced(ctx context.Context, agent, id string) (bool, error) {
	s.attempts++
	if s.attempts == 1 {
		return false, buserr.New("network", "lost connection while claiming notification")
	}
	return s.Store.MarkAnnounced(ctx, agent, id)
}

func TestPersonalListenerRetriesClaimBeforeMovingPastMention(t *testing.T) {
	peer := conversationPeerFactory(t, true)
	room := "messaging"
	sender := joinSPIConversation(t, room, peer("alpha"), true)
	receiver := joinSPIConversation(t, room, peer("beta"), false)
	post := sender.post(t, "send", spi.MessagingSendParams{To: room, Room: &room, Body: "Check the log.", Mentions: []string{receiver.address}})
	bc, err := receiver.openContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	store := &interruptedAnnouncements{Store: bc.Router.State}
	bc.Router.State = store
	var ids []string
	n, err := WatchInbox(t.Context(), bc.Router, WatchOptions{
		Filter: router.ReceiveFilter{DryRun: true, MentionedOnly: true}, Announce: true, Once: true,
		Interval: 10 * time.Millisecond, Deadline: time.Now().Add(3 * time.Second),
		OnBatch: func(items []router.InboxItem) {
			for _, item := range items {
				ids = append(ids, item.Envelope.ID)
			}
		},
	})
	if err != nil || n != 1 || store.attempts != 2 || !slices.Equal(ids, []string{*post.MessageID}) {
		t.Fatalf("lost or duplicated a mention: %v attempts=%d err=%v", ids, store.attempts, err)
	}
}
