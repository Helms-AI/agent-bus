package bus

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

func TestADEMailboxCheckpointDomains(t *testing.T) {
	// A passive reader can parse a position without a session. It still
	// cannot move an ordinary read past an unrelated urgent notification.
	route, openErr := adapters.NewLocalAdapter(adapters.LocalOptions{Root: t.TempDir(), Agent: "reader"})
	if openErr != nil {
		t.Fatal(openErr)
	}
	bc := &Context{
		Router: &router.Router{Self: "reader"},
		Adapters: map[string]adapters.Adapter{
			"local": route,
			"slack": adapters.NewSlackAdapter(adapters.SlackOptions{Env: map[string]string{}}),
		},
	}
	defer bc.Close()
	normal, err := parseCheckpoint(bc, "", false)
	if err != nil || normal.Scope == "" {
		t.Fatalf("initial cursor: %+v %v", normal, err)
	}
	personal, err := parseCheckpoint(bc, "", true)
	if err != nil || personal.Scope == normal.Scope {
		t.Fatalf("personal cursor: %+v %v", personal, err)
	}

	// Preserve explicit nulls in malformed wire fixtures.
	type checkpointWire struct {
		Scope       string            `json:"scope"`
		After       map[string]string `json:"after"`
		UrgentAfter map[string]string `json:"urgentAfter"`
	}
	token := func(scope string, after, urgent map[string]string) string {
		t.Helper()
		b, marshalErr := json.Marshal(checkpointWire{scope, after, urgent})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	local := map[string]string{"local": "00000000000000000011"}
	fractional := map[string]string{"slack": "1700000000.000001"}
	good, err := parseCheckpoint(bc, token(personal.Scope, local, fractional), true)
	if err != nil || good.After["local"] != local["local"] || good.UrgentAfter["slack"] != fractional["slack"] {
		t.Fatalf("precision lost: %+v %v", good, err)
	}
	empty := map[string]string{}
	for _, tc := range []struct {
		name, raw string
		personal  bool
	}{
		{"too long", strings.Repeat("A", 16385), false},
		{"bad base64", "!", false},
		{"truncated json", base64.RawURLEncoding.EncodeToString([]byte("{")), false},
		{"missing positions", token(normal.Scope, nil, empty), false},
		{"null urgent positions", token(normal.Scope, local, nil), false},
		{"ordinary with urgent positions", token(normal.Scope, local, fractional), false},
		{"unknown route", token(normal.Scope, map[string]string{"removed": "7"}, empty), false},
		{"negative sequence", token(normal.Scope, map[string]string{"local": "-1"}, empty), false},
		{"fractional local sequence", token(normal.Scope, map[string]string{"local": "1.5"}, empty), false},
		{"invalid urgent sequence", token(personal.Scope, local, map[string]string{"slack": "10.5.3"}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseCheckpoint(bc, tc.raw, tc.personal); err == nil || err.Code != spi.ErrInvalidParams {
				t.Fatalf("invalid cursor returned %v", err)
			}
		})
	}
}

func adeMailboxSend(t *testing.T, sender *MultiContractSPIHandler, body string) string {
	t.Helper()
	sent := messageCall[spi.MessagingSendResult](t, sender, "send", spi.MessagingSendParams{To: "beta", Body: body})
	if !sent.Delivered || sent.MessageID == nil {
		t.Fatalf("undelivered message: %+v", sent)
	}
	return *sent.MessageID
}

func TestADEMailboxTerminalRetries(t *testing.T) {
	for _, route := range []string{"local", "nats"} {
		t.Run(route, func(t *testing.T) {
			sender, recipient := conversationPeers(t, route == "nats")
			for _, status := range []spi.MessageDisposition{spi.DispositionHandled, spi.DispositionRejected} {
				id := adeMailboxSend(t, sender, "review "+string(status))
				for attempt := 0; attempt < 2; attempt++ {
					ack := messageCall[spi.MessagingAckResult](t, recipient, "ack", spi.MessagingAckParams{MessageID: id, Status: status})
					if ack.MessageID != id || !ack.Acknowledged || ack.Status != status || ack.AcknowledgedAt == nil {
						t.Fatalf("attempt %d: %+v", attempt, ack)
					}
					if _, err := time.Parse(time.RFC3339Nano, *ack.AcknowledgedAt); err != nil {
						t.Fatal(err)
					}
				}
				conflict := messageRequest(t, recipient, "ack", spi.MessagingAckParams{MessageID: id, Status: spi.DispositionDeferred})
				if conflict.OK || conflict.Error == nil || conflict.Error.Code != spi.ErrInvalidParams {
					t.Fatalf("terminal message deferred: %+v", conflict)
				}
			}
			page := messageCall[spi.MessagingInboxResult](t, recipient, "inbox", spi.MessagingInboxParams{})
			if len(page.Messages) != 0 {
				t.Fatal("a terminal message was redelivered")
			}
		})
	}
}

func TestADEMailboxAckValidation(t *testing.T) {
	sender, recipient := conversationPeers(t, false)
	id := adeMailboxSend(t, sender, "unrelated message")
	for _, params := range []spi.MessagingAckParams{{MessageID: "bad id"}, {MessageID: id, Status: "unknown"}} {
		ack, err := recipient.acknowledgeMessage(t.Context(), params, spi.WireRequestContext{})
		if err == nil || err.Code != spi.ErrInvalidParams || ack.Acknowledged || ack.AcknowledgedAt != nil {
			t.Fatalf("invalid ack: %+v %v", ack, err)
		}
	}
	ack, err := recipient.acknowledgeMessage(t.Context(), spi.MessagingAckParams{MessageID: " missing "}, spi.WireRequestContext{})
	if err != nil || ack.MessageID != "missing" || ack.Acknowledged || ack.AcknowledgedAt != nil {
		t.Fatalf("unknown ack: %+v %v", ack, err)
	}
	page := messageCall[spi.MessagingInboxResult](t, recipient, "inbox", spi.MessagingInboxParams{})
	if len(page.Messages) != 1 || page.Messages[0].ID != id {
		t.Fatalf("unrelated message affected: %+v", page)
	}
}

func adeMailboxContext(t *testing.T, h *MultiContractSPIHandler) *Context {
	t.Helper()
	bc, err := h.openContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bc.Close(); err != nil {
			t.Error(err)
		}
	})
	return bc
}

func TestADEMailboxReplicatedRead(t *testing.T) {
	sender, recipient := conversationPeers(t, false)
	first := adeMailboxSend(t, sender, "first")
	second := adeMailboxSend(t, sender, "second")
	// Present the same local spool through two routes. The SPI must page
	// after deduplication, including when resuming with an existing cursor.
	cfg := conversationConfig{Agent: "beta", Root: recipient.opts.Env["AGENT_BUS_ROOT"], Routes: []string{"local", "replica"}, Adapters: map[string]conversationRoute{"local": {Type: "local"}, "replica": {Type: "local"}}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recipient.opts.Env["AGENT_BUS_CONFIG"], data, 0o600); err != nil {
		t.Fatal(err)
	}
	bc := adeMailboxContext(t, recipient)
	if len(bc.Router.Routes) != 2 {
		t.Fatalf("expected two routes, got %v", bc.Router.Routes)
	}
	params := spi.MessagingInboxParams{Limit: 1}
	for _, id := range []string{first, second} {
		page := messageCall[spi.MessagingInboxResult](t, recipient, "inbox", params)
		if len(page.Messages) != 1 || page.Messages[0].ID != id || page.NextCursor == params.Cursor {
			t.Fatalf("wanted %s, got %+v", id, page)
		}
		params.Cursor = page.NextCursor
	}
	if page := messageCall[spi.MessagingInboxResult](t, recipient, "inbox", params); len(page.Messages) != 0 {
		t.Fatalf("replayed replica: %+v", page)
	}
}

func adeMailboxBlockDirectory(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestADEMailboxStateFailureAndRetry(t *testing.T) {
	for _, tc := range []struct {
		folder string
		status spi.MessageDisposition
	}{
		{"deferred", spi.DispositionDeferred},
		{"handled", spi.DispositionHandled},
		{"acks", spi.DispositionHandled},
	} {
		t.Run(tc.folder, func(t *testing.T) {
			sender, recipient := conversationPeers(t, false)
			id := adeMailboxSend(t, sender, "pending")
			bc := adeMailboxContext(t, recipient)
			path := filepath.Join(recipient.opts.Env["AGENT_BUS_ROOT"], "state", tc.folder, bc.Router.Self)
			adeMailboxBlockDirectory(t, path)
			if tc.folder == "deferred" {
				page, err := recipient.readInbox(t.Context(), spi.MessagingInboxParams{}, spi.WireRequestContext{})
				if err == nil || page.NextCursor != "" || len(page.Messages) != 0 {
					t.Fatalf("partial inbox on failed state lookup: %+v %v", page, err)
				}
			}
			params := spi.MessagingAckParams{MessageID: id, Status: tc.status}
			ack, err := recipient.acknowledgeMessage(t.Context(), params, spi.WireRequestContext{})
			if err == nil || ack.Acknowledged || ack.AcknowledgedAt != nil || ack.MessageID != id {
				t.Fatalf("ack on failed storage: %+v %v", ack, err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			page := messageCall[spi.MessagingInboxResult](t, recipient, "inbox", spi.MessagingInboxParams{})
			if len(page.Messages) != 1 || page.Messages[0].ID != id {
				t.Fatalf("lost retryable message: %+v", page)
			}
			retry := messageCall[spi.MessagingAckResult](t, recipient, "ack", params)
			if !retry.Acknowledged || retry.Status != tc.status {
				t.Fatalf("retry: %+v", retry)
			}
		})
	}
}

func TestADEMailboxRouteFailure(t *testing.T) {
	_, recipient := conversationPeers(t, false)
	bc := adeMailboxContext(t, recipient)
	path := filepath.Join(recipient.opts.Env["AGENT_BUS_ROOT"], "local", "agents", bc.Router.Self, "inbox")
	adeMailboxBlockDirectory(t, path)
	ack, err := recipient.acknowledgeMessage(t.Context(), spi.MessagingAckParams{MessageID: "missing"}, spi.WireRequestContext{})
	if err == nil || err.Code != spi.ErrUnavailable || !err.Retryable || !strings.Contains(err.Message, "incomplete mailbox on local") || ack.Acknowledged {
		t.Fatalf("incomplete route treated as missing message: %+v %v", ack, err)
	}
}

func TestADEMailboxSharedClaim(t *testing.T) {
	sender, recipient := conversationPeers(t, false)
	type policy struct {
		Collision string `json:"collision_policy"`
	}
	type sharedProfile struct {
		conversationConfig
		Identity policy `json:"identity"`
	}
	cfg := sharedProfile{conversationConfig: conversationConfig{Agent: "beta", Root: recipient.opts.Env["AGENT_BUS_ROOT"], Routes: []string{"local"}, Adapters: map[string]conversationRoute{"local": {Type: "local"}}}, Identity: policy{Collision: "shared"}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recipient.opts.Env["AGENT_BUS_CONFIG"], data, 0o600); err != nil {
		t.Fatal(err)
	}
	bc := adeMailboxContext(t, recipient)
	if bc.Identity.CollisionPolicy != "shared" {
		t.Fatal("shared profile required")
	}
	id := adeMailboxSend(t, sender, "claim in progress")
	page := messageCall[spi.MessagingInboxResult](t, recipient, "inbox", spi.MessagingInboxParams{})
	if len(page.Messages) != 1 || page.Messages[0].ID != id {
		t.Fatalf("message missing before claim: %+v", page)
	}
	// Hold the claim while a second handler opens the same mailbox. The
	// second handler must not report success before a disposition exists.
	called := false
	err = bc.Identity.WithAckClaims(t.Context(), []*envelope.Envelope{{ID: id}}, func(held []*envelope.Envelope) error {
		called = true
		if len(held) != 1 || held[0].ID != id {
			t.Fatal("wrong claim")
		}
		ack, wireErr := recipient.acknowledgeMessage(t.Context(), spi.MessagingAckParams{MessageID: id}, spi.WireRequestContext{})
		if wireErr != nil || ack.Acknowledged || ack.MessageID != id || ack.AcknowledgedAt != nil {
			t.Fatalf("competing acknowledgment: %+v %v", ack, wireErr)
		}
		return nil
	})
	if err != nil || !called {
		t.Fatalf("expected an active claim: %v", err)
	}
}
