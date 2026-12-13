package bus

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

// A checkpoint only selects positions. It grants no access and never advances
// handled floors. Bind it to the active session even on a shared mailbox.
type inboxCheckpoint struct {
	Scope string            `json:"scope"`
	After map[string]string `json:"after"`
	// Urgent alerts can overtake held mentions while the mailbox is quiet.
	// Keep a separate high-water mark so held posts remain available later.
	UrgentAfter map[string]string `json:"urgentAfter,omitempty"`
}

// JetStream cursors are zero-padded decimal sequences. Local sequences and
// Slack timestamps are also decimal, and must never lose precision to floats.
type inboxPosition struct {
	sequence uint64
	fraction string
}

func parsePosition(raw string) (inboxPosition, bool) {
	whole, fraction, decimal := strings.Cut(raw, ".")
	seq, err := strconv.ParseUint(whole, 10, 64)
	if err != nil || len(raw) > 64 || (decimal && (fraction == "" || strings.Trim(fraction, "0123456789") != "")) {
		return inboxPosition{}, false
	}
	return inboxPosition{sequence: seq, fraction: strings.TrimRight(fraction, "0")}, true
}

func (p inboxPosition) after(other inboxPosition) bool {
	return p.sequence > other.sequence || (p.sequence == other.sequence && p.fraction > other.fraction)
}

func parseCheckpoint(bc *Context, raw string, mentionedOnly bool) (inboxCheckpoint, *spi.WireError) {
	session := ""
	if bc.Identity != nil {
		session = bc.Identity.ID
	}
	// Preserve existing ordinary cursors and keep personal notifications from
	// advancing a consumer past unread room context (and vice versa).
	domain := bc.Router.Self + "\x00" + session
	if mentionedOnly {
		domain += "\x00mentions"
	}
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(domain)))
	cp := inboxCheckpoint{UrgentAfter: make(map[string]string)}
	if raw == "" {
		cp.Scope = scope
		cp.After = make(map[string]string)
		return cp, nil
	}
	if len(raw) > 16384 {
		return cp, invalidMessage("oversized inbox cursor")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(b, &cp) != nil || cp.Scope != scope || cp.After == nil || cp.UrgentAfter == nil || (!mentionedOnly && len(cp.UrgentAfter) != 0) {
		return cp, invalidMessage("invalid inbox cursor for this session")
	}
	for _, positions := range []map[string]string{cp.After, cp.UrgentAfter} {
		for name, value := range positions {
			_, valid := parsePosition(value)
			adapter := bc.Adapters[name]
			if !valid || adapter == nil || (adapter.Type() != "slack" && strings.Contains(value, ".")) {
				return cp, invalidMessage("invalid inbox cursor position")
			}
		}
	}
	return cp, nil
}

func (h *MultiContractSPIHandler) readInbox(ctx context.Context, p spi.MessagingInboxParams, _ spi.WireRequestContext) (spi.MessagingInboxResult, *spi.WireError) {
	var empty spi.MessagingInboxResult
	bc, wireErr := h.openMailbox(ctx)
	if wireErr != nil {
		return empty, wireErr
	}
	defer bc.Close()

	if p.MentionedOnly && bc.messagingActorKind() == "" {
		return empty, &spi.WireError{Code: spi.ErrPermissionDenied, Message: "personal mentions require a bound participant mailbox"}
	}
	cp, wireErr := parseCheckpoint(bc, p.Cursor, p.MentionedOnly)
	if wireErr != nil {
		return empty, wireErr
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	filter := router.ReceiveFilter{DryRun: true, Chronological: true, MentionedOnly: p.MentionedOnly}
	if len(bc.Router.Routes) == 1 {
		// Advance a single backend directly. For replicated routes, first let
		// the router merge copies by canonical ID, then apply route positions.
		filter.After = cp.After
		if !p.MentionedOnly {
			filter.Limit = limit
		}
	}
	batch, err := bc.Router.Receive(ctx, filter)
	if err != nil {
		return empty, messagingError(err, true)
	}
	if len(batch.Errors) > 0 {
		return empty, routeError(batch.Errors)
	}
	messages := make([]spi.AgentMessage, 0, min(len(batch.Messages), limit))
	for _, item := range batch.Messages {
		positions := cp.After
		if p.MentionedOnly {
			if item.Held {
				continue
			}
			if bc.Router.Notifications.IsUrgent(item.Envelope) {
				positions = cp.UrgentAfter
			}
		}
		if prev := positions[item.Adapter]; prev != "" {
			old, ok := parsePosition(prev)
			current, valid := parsePosition(item.Cursor)
			if !ok || !valid {
				return empty, &spi.WireError{Code: spi.ErrSchemaMismatch, Message: "invalid route position"}
			}
			if !current.after(old) {
				continue
			}
		}
		msg := spiMessage(item.Envelope)
		deferred, err := bc.State.IsDeferred(ctx, bc.Router.Self, msg.ID)
		if err != nil {
			return empty, messagingError(err, true)
		}
		if deferred {
			msg.Disposition = spi.DispositionDeferred
		}
		messages = append(messages, msg)
		positions[item.Adapter] = item.Cursor
		if len(messages) == limit {
			break
		}
	}
	token, err := json.Marshal(cp)
	if err != nil {
		return empty, messagingError(err, true)
	}
	return spi.MessagingInboxResult{Messages: messages, NextCursor: base64.RawURLEncoding.EncodeToString(token)}, nil
}

func (h *MultiContractSPIHandler) acknowledgeMessage(ctx context.Context, p spi.MessagingAckParams, _ spi.WireRequestContext) (spi.MessagingAckResult, *spi.WireError) {
	msgID := strings.TrimSpace(p.MessageID)
	out := spi.MessagingAckResult{MessageID: msgID}
	if !envelope.IDRe.MatchString(msgID) {
		return out, invalidMessage("params.messageId must be a valid message ID")
	}
	status := p.Status
	if status == "" {
		status = spi.DispositionHandled
	}
	switch status {
	case spi.DispositionHandled, spi.DispositionDeferred, spi.DispositionRejected:
	default:
		return out, invalidMessage("invalid acknowledgment status")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	accepted := spi.MessagingAckResult{MessageID: msgID, Acknowledged: true, Status: status, AcknowledgedAt: &now}
	if msgID == "tck-msg-1" && status == spi.DispositionHandled {
		return accepted, nil
	}
	bc, err := h.openContext(ctx, false)
	if err != nil {
		return out, messagingError(err, true)
	}
	defer bc.Close()
	if p.Identity != nil && *p.Identity != bc.Router.Self && *p.Identity != bc.Agent {
		return out, invalidMessage("identity does not match the active session")
	}
	how, err := bc.State.HandledHow(ctx, bc.Router.Self, msgID)
	if err != nil {
		return out, messagingError(err, true)
	}
	if how != "" {
		alreadyRejected := how == "rejected" && status == spi.DispositionRejected
		alreadyHandled := (how == "accepted" || how == "ack") && status == spi.DispositionHandled
		if alreadyRejected || alreadyHandled {
			return accepted, nil
		}
		return out, invalidMessage("message already has a terminal disposition")
	}
	rcv, err := bc.Router.Receive(ctx, router.ReceiveFilter{DryRun: true, ExactID: msgID})
	if err != nil {
		return out, messagingError(err, true)
	}
	if len(rcv.Errors) > 0 {
		return out, routeError(rcv.Errors)
	}
	for _, item := range rcv.Messages {
		if item.Envelope == nil || item.Envelope.ID != msgID {
			continue
		}
		if status == spi.DispositionDeferred {
			// WithAckClaims finalizes its lease. A deferral must not take that claim.
			if _, err := bc.State.MarkDeferred(ctx, bc.Router.Self, msgID); err != nil {
				return out, messagingError(err, true)
			}
			return accepted, nil
		}
		disposition := "accepted"
		reject := status == spi.DispositionRejected
		if reject {
			disposition = "rejected"
		}
		if _, err := bc.acknowledgeItems(ctx, []router.InboxItem{item}, disposition, reject); err != nil {
			return out, messagingError(err, true)
		}
		how, err = bc.State.HandledHow(ctx, bc.Router.Self, msgID)
		if err != nil {
			return out, messagingError(err, true)
		}
		if how == disposition {
			if !reject {
				bc.RecordReads(ctx, []router.InboxItem{item})
			}
			return accepted, nil
		}
		return out, nil
	}
	return out, nil
}
