package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/router"
)

func TestPlainSendReportsFailureAndRetriesTheSameMessage(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	address := adminJSON[cliThreadIdentity](t, f, "identity", "ensure").Address

	// A file where the mailbox directory belongs makes every delivery fail.
	mailboxes := filepath.Join(f.Root, "local")
	if err := os.WriteFile(mailboxes, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "send", address, "STATUS", "Review", "The review is ready.")
	if code != ExitPartial || stdout != "" {
		t.Fatalf("failed send looked successful: exit=%d stdout=%q", code, stdout)
	}
	if !strings.HasPrefix(stderr, "not delivered: ") || !strings.Contains(stderr, "local") {
		t.Fatalf("failure not explained: %q", stderr)
	}
	_, id, found := strings.Cut(stderr, "agent-bus retry ")
	if !found {
		t.Fatalf("no retry command: %q", stderr)
	}
	id = strings.TrimSpace(id)
	if code, stdout, stderr = runCLITest(t, f.Root, f.Env, "", "retry", id); code != ExitPartial || stdout != "" || !strings.HasPrefix(stderr, "not delivered: ") {
		t.Fatalf("failed retry: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if err := os.Remove(mailboxes); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr = runCLITest(t, f.Root, f.Env, "", "retry", id); code != ExitOK || !strings.Contains(stdout, "retried "+id) {
		t.Fatalf("suggested retry did not work: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestDeliveryFailureText(t *testing.T) {
	env := &envelope.Envelope{ID: "message-id", To: "review"}
	failed := []router.RouteFailure{{Adapter: "nats", Code: "nats_unavailable", Error: "no reply"}}
	receipt := []*adapters.SendReceipt{{Adapter: "local"}}
	for _, tc := range []struct {
		name string
		res  router.SendResult
		sub  string
		want string
	}{
		{"delivered", router.SendResult{Envelope: env, Receipts: receipt}, "", ""},
		{"nothing delivered", router.SendResult{Envelope: env, Failed: failed}, "",
			"not delivered: message-id -> review\n  nats: no reply (nats_unavailable)\nRetry without sending a duplicate: agent-bus retry message-id"},
		{"some routes", router.SendResult{Envelope: env, Receipts: receipt, Failed: failed}, "caller-key",
			"partly delivered: message-id -> review\n  nats: no reply (nats_unavailable)\nRetry without sending a duplicate: agent-bus retry caller-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deliveryFailureText(bus.FormatSendResult(&tc.res, tc.sub)); got != tc.want {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}
