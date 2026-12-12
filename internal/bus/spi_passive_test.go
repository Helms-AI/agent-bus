package bus

import (
	"testing"

	"github.com/ryanhelms/agent-bus/internal/spi"
)

func TestPassiveSessionRefusesMessagingWrites(t *testing.T) {
	alpha, beta := conversationPeers(t, false)
	sent := messageCall[spi.MessagingSendResult](t, beta, "send", spi.MessagingSendParams{To: "alpha", Body: "Please review this change."})
	alpha.opts.Env["AGENT_BUS_NO_REGISTER"] = "1"
	send := messageRequest(t, alpha, "send", spi.MessagingSendParams{To: "beta", Body: "This action must be denied."})
	ack := messageRequest(t, alpha, "ack", spi.MessagingAckParams{MessageID: *sent.MessageID, Status: spi.DispositionHandled})
	for _, res := range []spi.RawWireResponse{send, ack} {
		if res.OK || res.Error == nil || res.Error.Code != spi.ErrPermissionDenied || res.Error.Retryable {
			t.Fatalf("passive write = %+v", res)
		}
	}
	inbox := messageCall[spi.MessagingInboxResult](t, alpha, "inbox", spi.MessagingInboxParams{})
	if len(inbox.Messages) != 1 || inbox.Messages[0].ID != *sent.MessageID {
		t.Fatalf("unexpected passive inbox: %+v", inbox)
	}
}
