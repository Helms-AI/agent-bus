package live

import (
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/presence"
	"github.com/Helms-AI/agent-bus/internal/router"
)

// Request is one JSON message from an agent. Op selects which fields apply.
type Request struct {
	Op         string   `json:"op"` // hello | join | send | reply | ack | history | presence
	ID         string   `json:"id,omitempty"`
	Pass       string   `json:"pass,omitempty"`
	After      uint64   `json:"after,omitempty"`
	Room       string   `json:"room,omitempty"`
	State      string   `json:"state,omitempty"`
	To         string   `json:"to,omitempty"`
	Message    string   `json:"message,omitempty"`
	Marker     string   `json:"marker,omitempty"`
	Subject    string   `json:"subject,omitempty"`
	Body       string   `json:"body,omitempty"`
	Needs      string   `json:"needs,omitempty"`
	Refs       []string `json:"refs,omitempty"`
	Mentions   []string `json:"mentions,omitempty"`
	Responders []string `json:"responders,omitempty"`
	BeforeSeq  uint64   `json:"before_seq,omitempty"`
	AfterSeq   uint64   `json:"after_seq,omitempty"`
	Limit      int      `json:"limit,omitempty"`
	ReplayLast int      `json:"replay_last,omitempty"`
}

// RoomState tells an agent whether it can already use a room on its pass.
type RoomState struct {
	Name   string `json:"name"`
	Joined bool   `json:"joined"`
}

type readyEvent struct {
	Event     string      `json:"event"`
	Agent     string      `json:"agent"`
	Address   string      `json:"address"`
	Role      PassRole    `json:"role"`
	SessionID string      `json:"session_id"`
	Rooms     []RoomState `json:"rooms"`
	Position  uint64      `json:"position"`
}

type messageEvent struct {
	Event          string   `json:"event"`
	Position       uint64   `json:"position"`
	ID             string   `json:"id"`
	From           string   `json:"from"`
	SenderKind     string   `json:"sender_kind"`
	Verified       bool     `json:"verified"`
	Room           string   `json:"room,omitempty"`
	Thread         string   `json:"thread"`
	Marker         string   `json:"marker"`
	Subject        string   `json:"subject"`
	Body           string   `json:"body"`
	Needs          string   `json:"needs"`
	ReplyTo        string   `json:"reply_to,omitempty"`
	Refs           []string `json:"refs,omitempty"`
	Mentioned      bool     `json:"mentioned"`
	ReplyRequested bool     `json:"reply_requested"`
	SentAt         string   `json:"sent_at"`
}

type doneEvent struct {
	Event   string `json:"event"`
	Request string `json:"request"`
	Message string `json:"message,omitempty"`
}

type presenceEvent struct {
	Event     string `json:"event"`
	Address   string `json:"address"`
	ActorKind string `json:"actor_kind"`
	Room      string `json:"room"`
	State     string `json:"state"`
	ExpiresAt string `json:"expires_at"`
}

func newPresenceEvent(ev presence.PresenceEvent) presenceEvent {
	return presenceEvent{
		Event:     "presence",
		Address:   ev.Address,
		ActorKind: ev.ActorKind,
		Room:      ev.Room,
		State:     string(ev.State),
		ExpiresAt: ev.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
}

type historyMessage struct {
	Seq     uint64   `json:"seq"`
	Cursor  string   `json:"cursor"`
	ID      string   `json:"id"`
	From    string   `json:"from"`
	Room    string   `json:"room,omitempty"`
	Thread  string   `json:"thread"`
	Marker  string   `json:"marker"`
	Subject string   `json:"subject"`
	Body    string   `json:"body"`
	Needs   string   `json:"needs"`
	ReplyTo string   `json:"reply_to,omitempty"`
	Refs    []string `json:"refs,omitempty"`
	SentAt  string   `json:"sent_at"`
}

type historyEvent struct {
	Event          string           `json:"event"`
	Request        string           `json:"request"`
	Room           string           `json:"room"`
	Messages       []historyMessage `json:"messages"`
	NextBefore     uint64           `json:"next_before,omitempty"`
	NextAfter      uint64           `json:"next_after,omitempty"`
	HasMore        bool             `json:"has_more"`
	ArchivedBefore uint64           `json:"archived_before,omitempty"`
}

func newHistoryEvent(request string, page *adapters.RoomHistoryPage) historyEvent {
	msgs := make([]historyMessage, 0, len(page.Rows))
	for _, row := range page.Rows {
		if row.Envelope == nil {
			continue
		}
		e := row.Envelope
		hm := historyMessage{
			Seq:     row.Seq,
			Cursor:  row.Cursor,
			ID:      e.ID,
			From:    e.From,
			Thread:  e.Thread,
			Marker:  e.Marker,
			Subject: e.Subject,
			Body:    e.Body,
			Needs:   e.Needs,
			Refs:    e.Refs,
			SentAt:  e.TS,
		}
		if e.Room != nil {
			hm.Room = *e.Room
		}
		if e.ReplyTo != nil {
			hm.ReplyTo = *e.ReplyTo
		}
		msgs = append(msgs, hm)
	}
	return historyEvent{
		Event:          "history",
		Request:        request,
		Room:           page.Room,
		Messages:       msgs,
		NextBefore:     page.NextBefore,
		NextAfter:      page.NextAfter,
		HasMore:        page.HasMore,
		ArchivedBefore: page.ArchivedBefore,
	}
}

type errorEvent struct {
	Event     string `json:"event"`
	Request   string `json:"request,omitempty"`
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Text      string `json:"text"`
}

func newMessageEvent(position uint64, item router.InboxItem) messageEvent {
	e := item.Envelope
	out := messageEvent{
		Event: "message", Position: position, ID: e.ID, From: e.From, SenderKind: item.Kind,
		Verified: item.SignatureVerified, Thread: e.Thread, Marker: e.Marker, Subject: e.Subject,
		Body: e.Body, Needs: e.Needs, Refs: e.Refs, Mentioned: item.Mentioned,
		ReplyRequested: item.ReplyRequested, SentAt: e.TS,
	}
	if e.Room != nil {
		out.Room = *e.Room
	}
	if e.ReplyTo != nil {
		out.ReplyTo = *e.ReplyTo
	}
	return out
}

// publicErrors lists the codes an agent can act on. Everything else becomes
// "unavailable" or "refused", because raw codes and messages can name the
// transport, its addresses or local paths.
var publicErrors = map[string]string{
	"unauthorized":        "The pass is unknown, expired or revoked.",
	"room_not_allowed":    "This pass does not cover that room.",
	"direct_not_allowed":  "This pass does not allow direct messages.",
	"unknown_agent":       "No agent with this address is known on this bus.",
	"unknown_message":     "This message was not delivered on this pass.",
	"too_many_requests":   "Too many requests. Wait a moment and try again.",
	"usage":               "The request is not valid.",
	"invalid_envelope":    "The message has a missing or invalid field.",
	"not_member":          "Join the room first. A private room needs an invitation.",
	"no_room":             "The room does not exist or needs an invitation.",
	"not_allowed":         "This agent may not send that kind of message.",
	"policy_denied":       "A rule on this bus refused the message.",
	"secret_detected":     "The message seems to contain a secret.",
	"submission_conflict": "This request ID was already used for a different message.",
	"claimed_elsewhere":   "Another session is handling this message.",
}

func publicError(request string, err error) errorEvent {
	meta := buserr.Classify(err)
	code := meta.Code
	if be, ok := buserr.AsBusError(err); ok {
		code = be.Code
	}
	out := errorEvent{Event: "error", Request: request, Code: code, Retryable: meta.Retryable}
	if text, ok := publicErrors[code]; ok {
		out.Text = text
		out.Retryable = out.Retryable || code == "too_many_requests"
		return out
	}
	if strings.HasPrefix(code, "bad_") || meta.Category == buserr.CategoryUsage || meta.Category == buserr.CategoryEnvelope {
		out.Code, out.Text = "usage", publicErrors["usage"]
	} else if meta.Retryable {
		out.Code, out.Text = "unavailable", "The bus is not reachable now. Try again with the same request ID."
	} else {
		out.Code, out.Text = "refused", "The bus refused the request. Ask its operator to check the gateway log."
	}
	return out
}
