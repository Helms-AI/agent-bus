package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/spi"
)

// The operator console can opt into an explicit principal. A personal watch
// and the private provider must then reach the very same signed mailbox.
func TestSPIExplicitOperatorMailbox(t *testing.T) {
	t.Run("explicit host", func(t *testing.T) { checkSPIOperatorMailbox(t, "operator") })
	t.Run("host inferred before session override", func(t *testing.T) { checkSPIOperatorMailbox(t, "") })
}

func checkSPIOperatorMailbox(t *testing.T, host string) {
	t.Helper()
	root := t.TempDir()
	cfg := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME": root, "AGENT_BUS_CONFIG": cfg, "AGENT_BUS_ROOT": root,
		"AGENT_BUS_AGENT": "ambient", "CODEX_THREAD_ID": "ambient",
		"AGENT_BUS_OPERATOR_HANDLE": "reader", "AGENT_BUS_OPERATOR_NAME": "Reader",
	}
	call := func(flags []string, input string, args ...string) string {
		t.Helper()
		code, out, stderr := runCLITest(t, root, env, input, append(slices.Clone(flags), args...)...)
		if code != ExitOK || stderr != "" {
			t.Fatalf("%v: exit %d: %s %s", args, code, stderr, out)
		}
		return out
	}
	sender := []string{"--agent", "sender", "--session", "outbound"}
	human := []string{"--as-operator", "--session", "local-reader"}
	if host != "" {
		env["AGENT_BUS_SESSION_ID"] = "ambient"
		human = append(human, "--host", host)
	}
	operator := append(slices.Clone(human), "--agent", "reader")
	call(sender, "", "room", "create", "review", "--public")
	call(operator, "", "room", "join", "review")
	var post cliRoomPost
	raw := call(sender, "", "send", "--room", "review", "--to", "review", "--marker", "QUESTION", "--subject", "Room alert", "--body", "Please verify the new profile.", "--responder", "reader", "--json")
	if err := json.Unmarshal([]byte(raw), &post); err != nil || len(post.Responders) != 1 {
		t.Fatalf("request: %s", raw)
	}
	endpoint := post.Responders[0]
	var event receivedEvent
	raw = call(operator, "", "spi", "watch-events", "--mentioned-only", "--timeout", "0", "--limit", "1")
	if err := json.Unmarshal([]byte(raw), &event); err != nil || event.ID != post.Envelope.ID || event.Source != "urn:agent-bus:inbox:"+endpoint {
		t.Fatalf("event: %s", raw)
	}
	const status = `{"spi":"0.2","contract":"agent-messaging@1","op":"status","id":"s","params":{}}`
	var binding spi.WireResponse[spi.MessagingStatusResult]
	raw = call(operator, status, "spi", "exec")
	if err := json.Unmarshal([]byte(raw), &binding); err != nil || !binding.OK || binding.Result.ActorKind != spi.MessagingOperator || binding.Result.Endpoint != endpoint {
		t.Fatalf("SPI did not use operator mailbox %q: %s", endpoint, raw)
	}
	const inbox = `{"spi":"0.2","contract":"agent-messaging@1","op":"inbox","id":"i","params":{"mentionedOnly":true}}`
	var response spi.WireResponse[spi.MessagingInboxResult]
	raw = call(operator, inbox, "spi", "exec")
	if err := json.Unmarshal([]byte(raw), &response); err != nil || !response.OK || len(response.Result.Messages) != 1 || response.Result.Messages[0].ID != event.ID {
		t.Fatalf("personal read: %s", raw)
	}
	// Configured names and attribution alone never select the explicit principal.
	for _, flags := range [][]string{sender, human} {
		var other spi.WireResponse[spi.MessagingStatusResult]
		raw = call(flags, status, "spi", "exec")
		if err := json.Unmarshal([]byte(raw), &other); err != nil || other.Result.Endpoint == endpoint || other.Result.ActorKind == spi.MessagingOperator {
			t.Fatalf("unexpected operator access: %s", raw)
		}
	}
}
