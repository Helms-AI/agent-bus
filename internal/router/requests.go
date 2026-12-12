package router

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/errors"
)

// SentMessage retains the original delivery list, even after the room changes.
type SentMessage struct {
	Envelope   *envelope.Envelope
	Recipients []string
	ownerOf    func(string) string
}

type PendingRequest struct {
	Envelope *envelope.Envelope
	Awaiting []string
}

// SentMessages merges the immutable outbox with history from older clients.
func (r *Router) SentMessages(ctx context.Context) (map[string]SentMessage, []RouteFailure, error) {
	sent := make(map[string]SentMessage)
	var failures []RouteFailure
	if r.State != nil {
		records, err := r.State.Outbox(r.Self).List(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, record := range records {
			e := decodeStoredOutboxEnvelope(record)
			if e == nil || e.ID == "" || e.From != r.Self {
				continue
			}
			// A durable intent can precede the very first successful send.
			if _, tracked := record["destinations"]; tracked && !slices.ContainsFunc(strSlice(record["routes"]), func(route string) bool {
				return decodeStoredOutboxReceipt(route, record) != nil
			}) {
				continue
			}
			payload, _ := record["envelope"].(map[string]any)
			sent[e.ID] = SentMessage{Envelope: e, Recipients: strSlice(payload["recipients"]), ownerOf: r.principalOf}
		}
	}
	for _, route := range r.effectiveRoutes() {
		ad := r.Adapters[route]
		if ad == nil || !ad.Capabilities().History {
			continue
		}
		if r.State != nil {
			if paused, _ := r.State.IsPaused(ctx, route); paused {
				continue
			}
		}
		hist, err := ad.History(ctx, adapters.HistoryFilter{Address: r.Self, Box: "outbox", DryRun: true})
		if err != nil {
			failures = append(failures, RouteFailure{Adapter: route, Code: errors.Classify(err).Code, Error: err.Error()})
			continue
		}
		for _, msg := range hist {
			e := msg.Envelope
			if e == nil || e.From != r.Self || e.ID == "" {
				continue
			}
			if _, seen := sent[e.ID]; !seen {
				sent[e.ID] = SentMessage{Envelope: e, ownerOf: r.principalOf}
			}
		}
	}
	return sent, failures, nil
}

// Retain the principal-level matching used for ordinary requests. Named
// responders always refer to one exact authenticated mailbox.
func (s SentMessage) accepts(address, sender string) bool {
	if address == sender {
		return true
	}
	if s.ownerOf == nil || len(envelope.AttentionFor(s.Envelope).Responders) > 0 {
		return false
	}
	return strings.EqualFold(s.ownerOf(address), s.ownerOf(sender))
}

// MatchesReply is shared by inbox triage, outstanding requests and timeouts.
// A room answer must stay in that conversation. ACKs can be private receipts.
func (s SentMessage) MatchesReply(item InboxItem) bool {
	q, a := s.Envelope, item.Envelope
	if q == nil || a == nil || a.From == q.From || a.ReplyTo == nil || *a.ReplyTo != q.ID || a.Thread != q.Thread {
		return false
	}
	if !q.IsBroadcast() && (a.IsBroadcast() || a.To != q.From || !s.accepts(q.To, a.From)) {
		return false
	}
	targets := envelope.AttentionFor(q).Responders
	if len(targets) > 0 {
		return item.SignatureVerified && a.Marker == "ANSWER" && a.IsBroadcast() && a.To == q.To && slices.Contains(targets, a.From)
	}
	if a.IsBroadcast() && a.To != q.To {
		return false
	}
	return s.Recipients == nil || slices.ContainsFunc(s.Recipients, func(address string) bool {
		return s.accepts(address, a.From)
	})
}

func (r *Router) expected(ctx context.Context, msg SentMessage) ([]string, error) {
	e := msg.Envelope
	if responders := envelope.AttentionFor(e).Responders; len(responders) > 0 {
		return responders, nil
	}
	if !e.IsBroadcast() {
		return []string{e.To}, nil
	}
	if msg.Recipients != nil {
		return slices.Clone(msg.Recipients), nil
	}
	members, err := r.Rooms.Members(ctx, *e.Room)
	if err != nil {
		return nil, err
	}
	var recipients []string
	for _, m := range members {
		if m.Status == "member" && m.Address != e.From {
			recipients = append(recipients, m.Address)
		}
	}
	return recipients, nil
}

// Outstanding reconciles admitted, including already handled, replies against
// the same responder set used for expiration and for the sender's inbox.
func (r *Router) Outstanding(ctx context.Context) ([]PendingRequest, []RouteFailure, error) {
	if r.Self == "" {
		return nil, nil, errors.New("no_agent", "no agent configured")
	}
	rcv, err := r.Receive(ctx, ReceiveFilter{IncludeHandled: true, DryRun: true})
	if err != nil {
		return nil, nil, err
	}
	replies := make(map[string][]InboxItem)
	for _, msg := range rcv.Messages {
		if id := msg.Envelope.ReplyTo; id != nil {
			replies[*id] = append(replies[*id], msg)
		}
	}
	sent, failures, err := r.SentMessages(ctx)
	if err != nil {
		return nil, nil, err
	}
	pending := []PendingRequest{}
	for _, msg := range sent {
		q := msg.Envelope
		if q.Needs != "answer" && q.Needs != "ack" {
			continue
		}
		awaiting, err := r.expected(ctx, msg)
		if err != nil {
			return nil, nil, err
		}
		marker := "ANSWER"
		if q.Needs == "ack" {
			marker = "ACK"
		}
		for _, reply := range replies[q.ID] {
			if reply.Envelope.Marker != marker || !msg.MatchesReply(reply) {
				continue
			}
			awaiting = slices.DeleteFunc(awaiting, func(address string) bool {
				return msg.accepts(address, reply.Envelope.From)
			})
		}
		if len(awaiting) > 0 {
			slices.Sort(awaiting)
			pending = append(pending, PendingRequest{Envelope: q, Awaiting: awaiting})
		}
	}
	slices.SortFunc(pending, compareRequests)
	return pending, append(rcv.Errors, failures...), nil
}

func compareRequests(a, b PendingRequest) int {
	return cmp.Or(cmp.Compare(a.Envelope.TS, b.Envelope.TS), cmp.Compare(a.Envelope.ID, b.Envelope.ID))
}
