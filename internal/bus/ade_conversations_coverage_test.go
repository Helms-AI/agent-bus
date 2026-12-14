package bus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

func TestADEConversationsDeliveryUncertainty(t *testing.T) {
	timeout := fmt.Errorf("waiting for delivery: %w", context.DeadlineExceeded)
	for _, safeRetry := range []bool{true, false} {
		failure := messagingError(timeout, safeRetry)
		if failure.Code != spi.ErrTimeout || failure.Retryable != safeRetry || failure.Message != timeout.Error() {
			t.Fatalf("deadline on retry-safe=%t: %+v", safeRetry, failure)
		}
	}
	if failure := messagingError(errors.New("unexpected response"), true); failure.Code != spi.ErrInternal || failure.Retryable {
		t.Fatalf("unclassified error: %+v", failure)
	}
	for _, uncommitted := range []*router.SendResult{nil, {}, {Envelope: &envelope.Envelope{}, Receipts: []*adapters.SendReceipt{{Adapter: "local"}}}} {
		result, failure := deliveryReceipt(uncommitted)
		if failure == nil || failure.Code != spi.ErrUnavailable || result.MessageID != nil || result.Delivered {
			t.Fatalf("delivery claimed without a committed ID: %+v %v", result, failure)
		}
	}
	pending := &router.SendResult{Envelope: &envelope.Envelope{ID: "queued"}, Receipts: []*adapters.SendReceipt{nil}}
	result, failure := deliveryReceipt(pending)
	if failure != nil || result.Delivered || result.MessageID == nil || *result.MessageID != "queued" || len(result.Receipts) != 0 {
		t.Fatalf("committed but unconfirmed delivery: %+v %v", result, failure)
	}
	pending.Receipts = append(pending.Receipts, &adapters.SendReceipt{Adapter: "local"})
	result, failure = deliveryReceipt(pending)
	if failure != nil || !result.Delivered || !slices.Equal(result.Receipts, []string{"local"}) {
		t.Fatalf("confirmed delivery: %+v %v", result, failure)
	}
}

func TestADEConversationsReplyBindings(t *testing.T) {
	alpha, beta := conversationPeers(t, false)
	room := "review"
	owner := joinSPIConversation(t, room, alpha, true)
	reviewer := joinSPIConversation(t, room, beta, false)
	for _, tc := range []struct {
		op     string
		params spi.MessagingSendParams
		reason string
	}{
		{"ask", spi.MessagingSendParams{To: room, Body: "Can you review?", Needs: "ack"}, "needs=answer"},
		{"send", spi.MessagingSendParams{To: "  ", Body: "Update"}, "params.to"},
		{"reply", spi.MessagingSendParams{ReplyTo: "  ", Body: "Update"}, "params.replyTo"},
		{"reply", spi.MessagingSendParams{ReplyTo: "question", Body: "  "}, "params.body"},
	} {
		res := messageRequest(t, alpha, tc.op, tc.params)
		if res.OK || res.Error == nil || res.Error.Code != spi.ErrInvalidParams || !strings.Contains(res.Error.Message, tc.reason) {
			t.Fatalf("invalid %s: %+v", tc.op, res.Error)
		}
	}
	marker := "question"
	request := owner.post(t, "ask", spi.MessagingSendParams{
		To: room, Room: &room, Body: "Can we publish the new guide?", Marker: &marker, Needs: "answer",
		Responders: []string{reviewer.address}, ConversationID: "guide",
	})
	inbox := reviewer.read(t, spi.MessagingInboxParams{})
	if len(inbox.Messages) != 1 || inbox.Messages[0].Marker != "QUESTION" || inbox.Messages[0].ID != *request.MessageID {
		t.Fatalf("invalid input created messages or explicit marker was lost: %+v", inbox)
	}
	answer := spi.MessagingSendParams{ReplyTo: *request.MessageID, To: room, Room: &room, Body: "Yes, it is ready.", SubmissionID: "guide-answer"}
	passive := beta.opts
	passive.Env = maps.Clone(passive.Env)
	passive.Env["AGENT_BUS_NO_REGISTER"] = "1"
	denied := messageRequest(t, NewMultiContractSPIHandler(passive), "reply", answer)
	if denied.OK || denied.Error == nil || denied.Error.Code != spi.ErrPermissionDenied || denied.Error.Retryable {
		t.Fatalf("passive reply: %+v", denied.Error)
	}
	elsewhere := "another-room"
	for _, tc := range []struct {
		reason string
		change func(*spi.MessagingSendParams)
	}{
		{"recipient does not match", func(p *spi.MessagingSendParams) { p.To = owner.address }},
		{"room does not match", func(p *spi.MessagingSendParams) { p.Room = &elsewhere }},
		{"reserved messaging reference", func(p *spi.MessagingSendParams) { p.Refs = []string{spiReference + "submission=other"} }},
	} {
		changed := answer
		tc.change(&changed)
		res := messageRequest(t, beta, "send", changed)
		if res.OK || res.Error == nil || res.Error.Code != spi.ErrInvalidParams || !strings.Contains(res.Error.Message, tc.reason) {
			t.Fatalf("expected %q from threaded send: %+v", tc.reason, res.Error)
		}
	}
	if waiting := owner.outstanding(t); len(waiting) != 1 || !slices.Equal(waiting[0].Awaiting, []string{reviewer.address}) {
		t.Fatalf("invalid reply changed outstanding requests: %+v", waiting)
	}
	sent := reviewer.post(t, "send", answer)
	retry := reviewer.post(t, "reply", answer)
	if *sent.MessageID != *retry.MessageID || len(owner.outstanding(t)) != 0 {
		t.Fatal("send with a reply target must resolve the same question as reply")
	}
	messages := owner.read(t, spi.MessagingInboxParams{}).Messages
	if len(messages) != 1 || messages[0].ReplyTo != *request.MessageID || messages[0].ConversationID != "guide" || messages[0].Room == nil || *messages[0].Room != room {
		t.Fatalf("threaded send lost its room or duplicated the reply: %+v", messages)
	}
}

func TestADEConversationsOutstandingReadFailures(t *testing.T) {
	dir := t.TempDir()
	missing := NewMultiContractSPIHandler(SPIProviderOptions{CWD: dir, Env: map[string]string{"HOME": dir}})
	if res := messageRequest(t, missing, "outstanding", spi.MessagingOutstandingParams{}); res.OK || res.Error == nil || res.Error.Code != spi.ErrUnavailable || res.Error.Retryable {
		t.Fatalf("missing configuration: %+v", res.Error)
	}

	for _, tc := range []struct {
		name         string
		path         func(root, endpoint string) string
		routeFailure bool
	}{
		{"unreadable journal", func(root, endpoint string) string { return filepath.Join(root, "state", "submissions", endpoint) }, false},
		{"incomplete history", func(root, endpoint string) string { return filepath.Join(root, "local", "agents", endpoint, "outbox") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alpha, _ := conversationPeers(t, false)
			sent := messageCall[spi.MessagingSendResult](t, alpha, "ask", spi.MessagingSendParams{To: "beta", Body: "Do the examples compile?", SubmissionID: "examples"})
			if sent.MessageID == nil || !sent.Delivered {
				t.Fatal("expected a committed question")
			}
			bc, err := alpha.openContext(t.Context(), true)
			if err != nil {
				t.Fatal(err)
			}
			path := tc.path(bc.Config.Root(), bc.Router.Self)
			_ = bc.Close()
			// Simulate a damaged storage directory without relying on host permissions.
			saved := path + ".saved"
			if err := os.Rename(path, saved); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("unavailable"), 0600); err != nil {
				t.Fatal(err)
			}
			failure := messageRequest(t, alpha, "outstanding", spi.MessagingOutstandingParams{})
			if failure.OK || failure.Error == nil || failure.Error.Code != spi.ErrUnavailable || !failure.Error.Retryable {
				t.Fatalf("expected outstanding read failure: %+v", failure.Error)
			}
			if tc.routeFailure && !strings.Contains(failure.Error.Message, "incomplete mailbox on local") {
				t.Fatalf("missing failed route: %+v", failure.Error)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(saved, path); err != nil {
				t.Fatal(err)
			}
			restored := messageCall[spi.MessagingOutstandingResult](t, alpha, "outstanding", spi.MessagingOutstandingParams{})
			if len(restored.Requests) != 1 || restored.Requests[0].ID != *sent.MessageID {
				t.Fatalf("lost outstanding question after storage recovered: %+v", restored)
			}
		})
	}
}

func TestADEConversationsOptionalRoute(t *testing.T) {
	alpha, _ := conversationPeers(t, false)
	// A disabled adapter before a valid route must not mask that mailbox.
	path := alpha.opts.Env["AGENT_BUS_CONFIG"]
	if err := os.WriteFile(path, []byte(`{"routes":["optional","local"],"adapters":{"optional":false,"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	rows := messageCall[spi.MessagingOutstandingResult](t, alpha, "outstanding", spi.MessagingOutstandingParams{})
	if len(rows.Requests) != 0 {
		t.Fatalf("unexpected outstanding requests: %+v", rows)
	}
	bc, err := alpha.openContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if err := bc.State.SetPaused(t.Context(), "local", true); err != nil {
		t.Fatal(err)
	}
	failure := messageRequest(t, alpha, "outstanding", spi.MessagingOutstandingParams{})
	if failure.OK || failure.Error == nil || failure.Error.Code != spi.ErrUnavailable || !strings.Contains(failure.Error.Message, "no active mailbox route") {
		t.Fatalf("disabled adapter must not appear active when local is paused: %+v", failure.Error)
	}
}
