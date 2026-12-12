package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/authority"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

type conversationRoute struct {
	Type string `json:"type"`
	natsutil.ClientConfig
}

type conversationConfig struct {
	Agent     string                       `json:"agent"`
	Root      string                       `json:"root"`
	Routes    []string                     `json:"routes"`
	Adapters  map[string]conversationRoute `json:"adapters"`
	Mailbox   *conversationRoute           `json:"mailbox,omitempty"`
	Directory *conversationRoute           `json:"directory,omitempty"`
}

func conversationBroker(t *testing.T) conversationRoute {
	t.Helper()
	_, server := startBusPoolTestNats(t)
	ctx, cancel := context.WithCancel(t.Context())
	cfg := natsutil.ClientConfig{Servers: []string{server}, Namespace: "spiconversations", Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cfg, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	dir, err := identity.OpenNatsDirectory(ctx, cfg, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	ready := make(chan struct{})
	authorityServer, err := authority.New(js, authority.Options{Client: cfg, Directory: dir, Provision: true, OnReady: func() { close(ready) }})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- authorityServer.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authority startup timeout")
	}
	return conversationRoute{Type: "nats", ClientConfig: cfg}
}

func conversationPeers(t *testing.T, jetStream bool) (*MultiContractSPIHandler, *MultiContractSPIHandler) {
	t.Helper()
	peer := conversationPeerFactory(t, jetStream)
	return peer("alpha"), peer("beta")
}

type conversationPeer func(name string) *MultiContractSPIHandler

// Only JetStream and the authority are shared between distributed participants.
// The filesystem adapter shares its transport root as it does in normal use.
func conversationPeerFactory(t *testing.T, jetStream bool) conversationPeer {
	t.Helper()
	shared := t.TempDir()
	route := conversationRoute{Type: "local"}
	if jetStream {
		route = conversationBroker(t)
	}
	return func(name string) *MultiContractSPIHandler {
		t.Helper()
		home := t.TempDir()
		config := conversationConfig{Agent: name, Root: shared, Routes: []string{route.Type}, Adapters: map[string]conversationRoute{route.Type: route}}
		if jetStream {
			config.Root = home
			config.Directory = &route
			config.Mailbox = &route
		}
		file := filepath.Join(home, "bus.json")
		data, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		h := NewMultiContractSPIHandler(SPIProviderOptions{CWD: home, Env: map[string]string{
			"HOME": home, "HARNESS_SPI_HOME": filepath.Join(home, "spi"),
			"AGENT_BUS_CONFIG": file, "AGENT_BUS_ROOT": config.Root,
			"AGENT_BUS_AGENT": name, "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": "session-" + name,
		}})
		bc, err := h.openContext(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		_ = bc.Close()
		return h
	}
}

type messagingInput interface {
	spi.MessagingStatusParams | spi.MessagingSendParams | spi.MessagingInboxParams | spi.MessagingAckParams | spi.MessagingOutstandingParams
}
type messagingOutput interface {
	spi.MessagingStatusResult | spi.MessagingSendResult | spi.MessagingInboxResult | spi.MessagingAckResult | spi.MessagingOutstandingResult
}

func messageRequest[P messagingInput](t *testing.T, h *MultiContractSPIHandler, op string, p P) spi.RawWireResponse {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return h.HandleEnvelope(t.Context(), spi.WireRequestEnvelope{SPI: spi.SPIVersion, Contract: spi.ContractAgentMessaging, ID: "request", Op: op, Params: raw})
}

func messageCall[R messagingOutput, P messagingInput](t *testing.T, h *MultiContractSPIHandler, op string, p P) R {
	t.Helper()
	res := messageRequest(t, h, op, p)
	if !res.OK {
		t.Fatalf("%s failed: %+v", op, res.Error)
	}
	var value R
	if err := json.Unmarshal(res.Result, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestSPIConversationRoundTrip(t *testing.T) {
	for _, transport := range []string{"local", "nats"} {
		t.Run(transport, func(t *testing.T) {
			alpha, beta := conversationPeers(t, transport == "nats")
			corr := "exchange.1"
			subject := "Protocol test"
			due := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			ask := spi.MessagingSendParams{To: "beta", Subject: &subject, Body: "Which version should I use?", Refs: []string{"doc:version"}, SubmissionID: "ask.1", CorrelationID: &corr, ConversationID: "review", Deadline: due}
			sent := messageCall[spi.MessagingSendResult](t, alpha, "ask", ask)
			if !sent.Delivered || sent.MessageID == nil || !slices.Equal(sent.Receipts, []string{transport}) {
				t.Fatalf("ask = %+v", sent)
			}
			retry := messageCall[spi.MessagingSendResult](t, alpha, "ask", ask)
			if retry.MessageID == nil || *retry.MessageID != *sent.MessageID {
				t.Fatalf("retry lost idempotency: %+v", retry)
			}
			follow := ask
			follow.Body = "Is this backward compatible?"
			if failure := messageRequest(t, alpha, "ask", follow); failure.OK || failure.Error.Code != spi.ErrInvalidParams {
				t.Fatalf("submission reuse = %+v", failure)
			}
			follow.SubmissionID = "ask.2"
			second := messageCall[spi.MessagingSendResult](t, alpha, "ask", follow)
			if second.MessageID == nil || *sent.MessageID == *second.MessageID {
				t.Fatal("shared correlation suppressed a distinct message")
			}

			firstPage := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{Limit: 1})
			if len(firstPage.Messages) != 1 || firstPage.NextCursor == "" {
				t.Fatalf("first page = %+v", firstPage)
			}
			msg := firstPage.Messages[0]
			if msg.ID != *sent.MessageID || msg.Needs != "answer" || msg.Marker != "QUESTION" || msg.Subject != subject || msg.CorrelationID == nil || *msg.CorrelationID != corr || msg.ConversationID != "review" || msg.Deadline != due || !slices.Equal(msg.Refs, ask.Refs) || msg.SubmissionID != "ask.1" {
				t.Fatalf("wrong ask projection %+v", msg)
			}
			if failure := messageRequest(t, alpha, "inbox", spi.MessagingInboxParams{Cursor: firstPage.NextCursor}); failure.OK || failure.Error.Code != spi.ErrInvalidParams {
				t.Fatal("cursor reused by another session")
			}
			deferred := messageCall[spi.MessagingAckResult](t, beta, "ack", spi.MessagingAckParams{MessageID: msg.ID, Status: spi.DispositionDeferred})
			if !deferred.Acknowledged || deferred.Status != spi.DispositionDeferred {
				t.Fatalf("defer = %+v", deferred)
			}
			beta = NewMultiContractSPIHandler(beta.opts)
			revisit := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{})
			if len(revisit.Messages) != 2 || revisit.Messages[0].Disposition != spi.DispositionDeferred {
				t.Fatalf("deferred message lost on restart: %+v", revisit)
			}
			next := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{Cursor: firstPage.NextCursor})
			if len(next.Messages) != 1 || next.Messages[0].ID != *second.MessageID {
				t.Fatalf("next page = %+v", next)
			}
			drained := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{Cursor: next.NextCursor})
			if len(drained.Messages) != 0 || drained.NextCursor != next.NextCursor {
				t.Fatalf("empty resumption = %+v", drained)
			}
			rejected := messageCall[spi.MessagingAckResult](t, beta, "ack", spi.MessagingAckParams{MessageID: *second.MessageID, Status: spi.DispositionRejected})
			if !rejected.Acknowledged || rejected.Status != spi.DispositionRejected {
				t.Fatalf("rejected = %+v", rejected)
			}
			if conflict := messageRequest(t, beta, "ack", spi.MessagingAckParams{MessageID: *second.MessageID, Status: spi.DispositionHandled}); conflict.OK {
				t.Fatal("reversed a terminal rejection")
			}
			pending := messageCall[spi.MessagingOutstandingResult](t, alpha, "outstanding", spi.MessagingOutstandingParams{})
			if len(pending.Requests) != 2 {
				t.Fatalf("expected both unanswered requests: %+v", pending)
			}
			reply := spi.MessagingSendParams{ReplyTo: msg.ID, Body: "Use the latest compatible version.", SubmissionID: "answer.1", To: "other"}
			if response := messageRequest(t, beta, "reply", reply); response.OK {
				t.Fatal("redirected reply")
			}
			reply.To = ""
			answer := messageCall[spi.MessagingSendResult](t, beta, "reply", reply)
			if !answer.Delivered || answer.MessageID == nil {
				t.Fatalf("reply = %+v", answer)
			}
			retry = messageCall[spi.MessagingSendResult](t, beta, "reply", reply)
			if retry.MessageID == nil || *retry.MessageID != *answer.MessageID {
				t.Fatal("reply retry lost idempotency")
			}
			inbox := messageCall[spi.MessagingInboxResult](t, alpha, "inbox", spi.MessagingInboxParams{})
			if len(inbox.Messages) != 1 {
				t.Fatalf("answers: %+v", inbox)
			}
			got := inbox.Messages[0]
			if got.ReplyTo != msg.ID || got.Marker != "ANSWER" || got.CorrelationID == nil || *got.CorrelationID != corr || got.ConversationID != "review" || got.SubmissionID != "answer.1" || got.Deadline != "" {
				t.Fatalf("wrong answer metadata: %+v", got)
			}
			pending = messageCall[spi.MessagingOutstandingResult](t, alpha, "outstanding", spi.MessagingOutstandingParams{})
			if len(pending.Requests) != 1 || pending.Requests[0].ID != *second.MessageID {
				t.Fatalf("wrong unanswered requests: %+v", pending)
			}
			if b := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{}); len(b.Messages) != 0 {
				t.Fatalf("remaining pending messages: %+v", b.Messages)
			}
			handled := messageCall[spi.MessagingAckResult](t, alpha, "ack", spi.MessagingAckParams{MessageID: got.ID})
			if !handled.Acknowledged || handled.Status != spi.DispositionHandled {
				t.Fatalf("handled = %+v", handled)
			}
		})
	}
}

func TestSPIConversationFailures(t *testing.T) {
	h := NewMultiContractSPIHandler(SPIProviderOptions{CWD: t.TempDir(), Env: map[string]string{"HOME": t.TempDir()}})
	if res := messageRequest(t, h, "inbox", spi.MessagingInboxParams{}); res.OK || res.Error.Code != spi.ErrUnavailable {
		t.Fatalf("missing config masked: %+v", res)
	}
	result, err := deliveryReceipt(&router.SendResult{Envelope: &envelope.Envelope{ID: "id"}, Receipts: []*adapters.SendReceipt{{Adapter: "local"}}, Failed: []router.RouteFailure{{Adapter: "nats", Code: "network"}}})
	if err != nil || result.Delivered || !slices.Equal(result.Failures, []string{"nats:network"}) || !slices.Equal(result.Receipts, []string{"local"}) {
		t.Fatalf("partial failure masked: %+v", result)
	}
}

func TestSPIConversationNativeReplyAndValidation(t *testing.T) {
	alpha, beta := conversationPeers(t, false)
	ctx := t.Context()
	ttl := float64(120)
	correlation := "customer.confirm"
	subject := "Confirm the preferred method"
	question := spi.MessagingSendParams{
		To: "beta", Body: "Do you prefer markdown?", Subject: &subject, CorrelationID: &correlation,
		ConversationID: "format", SubmissionID: "submission", TTLSeconds: &ttl,
	}
	if result := messageRequest(t, beta, "inbox", spi.MessagingInboxParams{Cursor: "bad-cursor"}); result.OK || result.Error.Code != spi.ErrInvalidParams {
		t.Fatal("accepted invalid cursor")
	}
	disallowed := question
	disallowed.Refs = []string{spiReference + "submission=forged"}
	if result := messageRequest(t, alpha, "send", disallowed); result.OK || result.Error.Code != spi.ErrInvalidParams {
		t.Fatal("accepted reserved references")
	}
	disallowed = question
	disallowed.Deadline = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if result := messageRequest(t, alpha, "ask", disallowed); result.OK || result.Error.Code != spi.ErrInvalidParams {
		t.Fatal("accepted expired request")
	}
	sent := messageCall[spi.MessagingSendResult](t, alpha, "ask", question)
	if sent.MessageID == nil {
		t.Fatal("no question ID")
	}
	changedTTL := float64(100)
	disallowed = question
	disallowed.TTLSeconds = &changedTTL
	if result := messageRequest(t, alpha, "ask", disallowed); result.OK || result.Error.Code != spi.ErrInvalidParams {
		t.Fatal("changed deadline accepted using prior submission")
	}
	different := "elsewhere"
	for _, reply := range []spi.MessagingSendParams{
		{ReplyTo: *sent.MessageID, Body: "Hello", ConversationID: different},
		{ReplyTo: *sent.MessageID, Body: "Hello", CorrelationID: &different},
		{ReplyTo: (*sent.MessageID)[:12], Body: "Hello"},
	} {
		if result := messageRequest(t, beta, "reply", reply); result.OK || result.Error.Code != spi.ErrInvalidParams {
			t.Fatal("accepted a mismatched reply")
		}
	}
	if result := messageRequest(t, beta, "ack", spi.MessagingAckParams{MessageID: *sent.MessageID, Identity: &different}); result.OK || result.Error.Code != spi.ErrInvalidParams {
		t.Fatal("accepted a foreign identity")
	}
	messageCall[spi.MessagingAckResult](t, beta, "ack", spi.MessagingAckParams{MessageID: *sent.MessageID, Status: spi.DispositionDeferred})
	native, err := beta.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	batch, rows, err := native.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil || len(rows) != 1 || rows[0]["disposition"] != "deferred" || batch.Messages[0].Envelope.ID != *sent.MessageID {
		t.Fatalf("native deferred inbox: %v, %v", rows, err)
	}
	if _, err := native.Reply(ctx, ReplyOptions{ID: *sent.MessageID, Body: "Yes, please.", Keep: true}); err != nil {
		t.Fatal(err)
	}
	answers := messageCall[spi.MessagingInboxResult](t, alpha, "inbox", spi.MessagingInboxParams{})
	if len(answers.Messages) != 1 {
		t.Fatalf("expected one reply: %+v", answers)
	}
	answer := answers.Messages[0]
	if answer.CorrelationID == nil || *answer.CorrelationID != correlation || answer.ConversationID != "format" || answer.SubmissionID != "" || answer.TTLSeconds != nil {
		t.Fatalf("incorrect inherited metadata: %+v", answer)
	}
	pending := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{})
	if len(pending.Messages) != 1 || pending.Messages[0].Disposition != spi.DispositionDeferred {
		t.Fatalf("reply with keep discarded deferred parent: %+v", pending)
	}
	if err := native.State.SetPaused(ctx, "local", true); err != nil {
		t.Fatal(err)
	}
	if result := messageRequest(t, beta, "inbox", spi.MessagingInboxParams{}); result.OK || result.Error.Code != spi.ErrUnavailable {
		t.Fatal("paused mailbox reported empty")
	}
}

func TestSPIConversationAcknowledgmentInheritsCorrelation(t *testing.T) {
	alpha, beta := conversationPeers(t, false)
	corr := "receipt.confirm"
	message := messageCall[spi.MessagingSendResult](t, alpha, "send", spi.MessagingSendParams{
		To: "beta", Body: "Please confirm receipt.", Needs: "ack", CorrelationID: &corr, SubmissionID: "receipt.1",
	})
	if message.MessageID == nil {
		t.Fatal("no message ID")
	}
	status := messageCall[spi.MessagingAckResult](t, beta, "ack", spi.MessagingAckParams{MessageID: *message.MessageID})
	if !status.Acknowledged {
		t.Fatal("missing receipt")
	}
	answers := messageCall[spi.MessagingInboxResult](t, alpha, "inbox", spi.MessagingInboxParams{})
	if len(answers.Messages) != 1 {
		t.Fatalf("receipts: %+v", answers)
	}
	answer := answers.Messages[0]
	if answer.Marker != "ACK" || answer.CorrelationID == nil || *answer.CorrelationID != corr || answer.ReplyTo != *message.MessageID || answer.SubmissionID != "" {
		t.Fatalf("bad receipt: %+v", answer)
	}
}

func TestSPICheckpointPositionsAndMetadata(t *testing.T) {
	for _, pair := range [][2]string{
		{"0000000000000008", "0000000000000009"},
		{"9999999999999999", "10000000000000000"},
		{"1710000012.012340", "1710000012.012341"},
	} {
		before, ok := parsePosition(pair[0])
		after, valid := parsePosition(pair[1])
		if !ok || !valid || !after.after(before) || before.after(after) || after.after(after) {
			t.Fatalf("cursor order %v", pair)
		}
	}
	for _, raw := range []string{"1.", "0.1.2", "3x", "-1", ".3", "18446744073709551616"} {
		if _, ok := parsePosition(raw); ok {
			t.Fatalf("accepted malformed position %q", raw)
		}
	}
	refs := []string{spiReference + "correlation=first&correlation=second", spiReference + "other=field", spiReference + "correlation=bad%2Fvalue"}
	got := spiMessage(&envelope.Envelope{Refs: refs})
	if got.CorrelationID != nil || !slices.Equal(got.Refs, refs) {
		t.Fatalf("invalid metadata misclassified: %+v", got)
	}
}

// Expiry controls reminders. A peer that reconnects to the same mailbox
// can still answer the retained question using only its parent ID.
func TestSPILateReplyAfterSessionRestart(t *testing.T) {
	for _, name := range []string{"local", "jetstream"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			alpha, beta := conversationPeers(t, name == "jetstream")
			corr := "restart.check"
			ttl := float64(1)
			sent := messageCall[spi.MessagingSendResult](t, alpha, "ask", spi.MessagingSendParams{
				To: "beta", Body: "Did the session recover?", TTLSeconds: &ttl,
				SubmissionID: "restart.request", ConversationID: "recovery", CorrelationID: &corr,
			})
			before := messageCall[spi.MessagingInboxResult](t, beta, "inbox", spi.MessagingInboxParams{})
			if sent.MessageID == nil || len(before.Messages) != 1 || before.Messages[0].ID != *sent.MessageID {
				t.Fatalf("missing original question: %+v", before)
			}
			question := before.Messages[0]
			deadline, err := time.Parse(time.RFC3339Nano, question.Deadline)
			if err != nil {
				t.Fatal(err)
			}
			messageCall[spi.MessagingAckResult](t, beta, "ack", spi.MessagingAckParams{MessageID: question.ID, Status: spi.DispositionDeferred})
			// The handlers close their bus contexts on every operation. Start
			// with new providers and the same durable session configuration.
			alpha = NewMultiContractSPIHandler(alpha.opts)
			beta = NewMultiContractSPIHandler(beta.opts)
			time.Sleep(time.Until(deadline.Add(time.Millisecond)))
			bc, err := alpha.openContext(t.Context(), true)
			if err != nil {
				t.Fatal(err)
			}
			expired, err := bc.Router.Timeouts(t.Context(), false)
			_ = bc.Close()
			if err != nil || len(expired.Timeouts) != 1 || expired.Timeouts[0].ID != question.ID {
				t.Fatalf("timeout not observed: %+v %v", expired, err)
			}
			reply := messageCall[spi.MessagingSendResult](t, beta, "reply", spi.MessagingSendParams{ReplyTo: question.ID, Body: "The same mailbox reopened."})
			inbox := messageCall[spi.MessagingInboxResult](t, alpha, "inbox", spi.MessagingInboxParams{})
			if !reply.Delivered || len(inbox.Messages) != 1 {
				t.Fatalf("late reply: %+v", inbox)
			}
			answer := inbox.Messages[0]
			if answer.CorrelationID == nil || *answer.CorrelationID != corr || answer.ReplyTo != question.ID ||
				answer.ConversationID != question.ConversationID || answer.From != question.To || answer.SubmissionID != "" || answer.Deadline != "" {
				t.Fatalf("late reply lost correlation or inherited private request state: %+v", answer)
			}
			pending := messageCall[spi.MessagingOutstandingResult](t, alpha, "outstanding", spi.MessagingOutstandingParams{})
			if len(pending.Requests) != 0 {
				t.Fatalf("answered question still pending: %+v", pending)
			}
		})
	}
}
