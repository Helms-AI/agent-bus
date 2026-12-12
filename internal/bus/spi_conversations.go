package bus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

func (h *MultiContractSPIHandler) registerConversationOps() {
	spi.RegisterOp(h.messaging, "send", h.sendMessage)
	spi.RegisterOp(h.messaging, "ask", h.askQuestion)
	spi.RegisterOp(h.messaging, "reply", h.replyToMessage)
	spi.RegisterOp(h.messaging, "inbox", h.readInbox)
	spi.RegisterOp(h.messaging, "ack", h.acknowledgeMessage)
	spi.RegisterOp(h.messaging, "outstanding", h.readOutstanding)
}

func invalidMessage(reason string) *spi.WireError {
	return &spi.WireError{Code: spi.ErrInvalidParams, Message: reason}
}

// Preserve typed failures. A transport error can follow a committed write, so
// only advise retry for reads or submissions with a stable idempotency key.
func messagingError(err error, safeRetry bool) *spi.WireError {
	meta := buserr.Classify(err)
	code := spi.ErrInternal
	switch meta.Category {
	case buserr.CategoryUsage, buserr.CategoryEnvelope, buserr.CategoryNotFound:
		code = spi.ErrInvalidParams
	case buserr.CategoryAuth, buserr.CategoryPolicy:
		code = spi.ErrPermissionDenied
	case buserr.CategoryConfig, buserr.CategoryTransient, buserr.CategoryConflict:
		code = spi.ErrUnavailable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		code = spi.ErrTimeout
	}
	if meta.Code == "submission_conflict" {
		code = spi.ErrInvalidParams
	}
	return &spi.WireError{Code: code, Message: err.Error(), Retryable: safeRetry && meta.Retryable}
}

func routeError(failures []router.RouteFailure) *spi.WireError {
	first := failures[0]
	return &spi.WireError{Code: spi.ErrUnavailable, Message: fmt.Sprintf("incomplete mailbox on %s (%s)", first.Adapter, first.Code), Retryable: true}
}

func (h *MultiContractSPIHandler) openMailbox(ctx context.Context) (*Context, *spi.WireError) {
	if !h.hasConfig() {
		return nil, &spi.WireError{Code: spi.ErrUnavailable, Message: "agent-bus has no mailbox configuration"}
	}
	bc, err := h.openContext(ctx, true)
	if err != nil {
		return nil, &spi.WireError{Code: spi.ErrUnavailable, Message: err.Error(), Retryable: buserr.Classify(err).Retryable}
	}
	if bc.Router != nil && bc.Router.Self != "" {
		for _, route := range bc.Router.Routes {
			if bc.Router.Adapters[route] == nil {
				continue
			}
			paused, err := bc.State.IsPaused(ctx, route)
			if err == nil && !paused {
				return bc, nil
			}
		}
	}
	_ = bc.Close()
	return nil, &spi.WireError{Code: spi.ErrUnavailable, Message: "no active mailbox route"}
}

func (h *MultiContractSPIHandler) askQuestion(ctx context.Context, p spi.MessagingSendParams, req spi.WireRequestContext) (spi.MessagingSendResult, *spi.WireError) {
	if p.Needs != "" && p.Needs != "answer" {
		return spi.MessagingSendResult{}, invalidMessage("ask requires needs=answer")
	}
	p.Needs = "answer"
	if p.Marker == nil {
		marker := "QUESTION"
		p.Marker = &marker
	}
	return h.sendMessage(ctx, p, req)
}

func trimmed(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func (h *MultiContractSPIHandler) sendMessage(ctx context.Context, p spi.MessagingSendParams, req spi.WireRequestContext) (spi.MessagingSendResult, *spi.WireError) {
	var empty spi.MessagingSendResult
	p.To = strings.TrimSpace(p.To)
	if p.To == "" || strings.TrimSpace(p.Body) == "" {
		return empty, invalidMessage("params.to and params.body are required non-empty strings")
	}
	// Only the reserved conformance recipient is side-effect free.
	if p.To == "__tck_probe__" {
		id := "tck-probe-ok"
		return spi.MessagingSendResult{Delivered: true, MessageID: &id}, nil
	}
	if p.ReplyTo != "" {
		return h.replyToMessage(ctx, p, req)
	}
	bc, err := h.openContext(ctx, false)
	if err != nil {
		return empty, messagingError(err, true)
	}
	defer bc.Close()

	marker := strings.ToUpper(trimmed(p.Marker))
	if marker == "" {
		marker = "PROGRESS"
	}
	subject := trimmed(p.Subject)
	if subject == "" {
		subject = "SPI message"
	}
	refs, ttl, err := metadataRefs(p, bc.Now())
	if err != nil {
		return empty, messagingError(err, false)
	}
	result, err := bc.SendTyped(ctx, SendOptions{
		To: p.To, Room: trimmed(p.Room), Marker: marker, Subject: subject, Body: p.Body,
		Thread: p.ConversationID, Needs: p.Needs, Refs: refs, TTLSeconds: ttl,
		Mentions: p.Mentions, Responders: p.Responders,
		SubmissionID: p.SubmissionID,
	})
	if err != nil {
		return empty, messagingError(err, p.SubmissionID != "")
	}
	return deliveryReceipt(result)
}

func (h *MultiContractSPIHandler) replyToMessage(ctx context.Context, p spi.MessagingSendParams, _ spi.WireRequestContext) (spi.MessagingSendResult, *spi.WireError) {
	var empty spi.MessagingSendResult
	if strings.TrimSpace(p.ReplyTo) == "" || strings.TrimSpace(p.Body) == "" {
		return empty, invalidMessage("params.replyTo and params.body are required non-empty strings")
	}
	bc, err := h.openContext(ctx, false)
	if err != nil {
		return empty, messagingError(err, true)
	}
	defer bc.Close()

	target, err := bc.resolveReply(ctx, p.ReplyTo, true)
	if err != nil {
		return empty, messagingError(err, true)
	}
	parent := spiMessage(target.item.Envelope)
	if p.To != "" && p.To != target.address {
		if target.item.Envelope.IsBroadcast() || bc.Identity == nil || bc.Identity.OwnerOf(target.address) != p.To {
			return empty, invalidMessage("recipient does not match the reply target")
		}
	}
	if p.Room != nil && *p.Room != trimmed(target.room) {
		return empty, invalidMessage("room does not match the reply target")
	}
	if p.ConversationID != "" && p.ConversationID != parent.ConversationID {
		return empty, invalidMessage("conversationId does not match the reply target")
	}
	if parent.CorrelationID != nil {
		if p.CorrelationID != nil && *parent.CorrelationID != *p.CorrelationID {
			return empty, invalidMessage("correlationId does not match the reply target")
		}
		p.CorrelationID = parent.CorrelationID
	}
	refs, ttl, err := metadataRefs(p, bc.Now())
	if err != nil {
		return empty, messagingError(err, false)
	}
	result, err := bc.sendReply(ctx, ReplyOptions{
		ID: p.ReplyTo, Body: p.Body, Subject: trimmed(p.Subject), Marker: trimmed(p.Marker), Needs: p.Needs,
		Mentions: p.Mentions, Responders: p.Responders,
		SubmissionID: p.SubmissionID, TTLSeconds: ttl, Refs: refs,
	}, target)
	if err != nil {
		return empty, messagingError(err, p.SubmissionID != "")
	}
	return deliveryReceipt(result.send)
}

func deliveryReceipt(result *router.SendResult) (spi.MessagingSendResult, *spi.WireError) {
	if result == nil || result.Envelope == nil || result.Envelope.ID == "" {
		return spi.MessagingSendResult{}, &spi.WireError{Code: spi.ErrUnavailable, Message: "no committed message identifier"}
	}
	attention := envelope.AttentionFor(result.Envelope)
	out := spi.MessagingSendResult{
		MessageID: &result.Envelope.ID, Mentions: attention.Mentions, Responders: attention.Responders,
	}
	for _, receipt := range result.Receipts {
		if receipt != nil {
			out.Receipts = append(out.Receipts, receipt.Adapter)
		}
	}
	for _, failure := range result.Failed {
		out.Failures = append(out.Failures, failure.Adapter+":"+failure.Code)
	}
	out.Delivered = len(out.Receipts) > 0 && len(out.Failures) == 0
	return out, nil
}

func (h *MultiContractSPIHandler) readOutstanding(ctx context.Context, _ spi.MessagingOutstandingParams, _ spi.WireRequestContext) (spi.MessagingOutstandingResult, *spi.WireError) {
	var empty spi.MessagingOutstandingResult
	bc, wireErr := h.openMailbox(ctx)
	if wireErr != nil {
		return empty, wireErr
	}
	defer bc.Close()
	rows, failures, err := outstandingRequests(ctx, bc.Router)
	if err != nil {
		return empty, messagingError(err, true)
	}
	if len(failures) != 0 {
		return empty, routeError(failures)
	}
	requests := make([]spi.AgentMessage, 0, len(rows))
	for _, row := range rows {
		request := spiMessage(row.Envelope)
		if len(request.Responders) > 0 {
			request.Awaiting = row.Awaiting
		}
		requests = append(requests, request)
	}
	return spi.MessagingOutstandingResult{Requests: requests}, nil
}
