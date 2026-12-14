package cli

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/router"
)

func TestCLIWaitFiltersAndPreservesFlatAttentionEnvelope(t *testing.T) {
	sender := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	receiver := adminFixture{Root: sender.Root, Env: maps.Clone(sender.Env)}
	receiver.Env["AGENT_BUS_AGENT"] = "wait-guest"
	receiver.Env["AGENT_BUS_SESSION_ID"] = "wait-receiver"
	address := adminJSON[cliThreadIdentity](t, receiver, "identity", "ensure").Address
	const room = "wait-review"
	adminJSON[json.RawMessage](t, sender, "room", "create", room, "--public")
	adminJSON[json.RawMessage](t, receiver, "room", "join", room)
	question := adminJSON[cliSendSummary](t, sender, "send", room, "QUESTION", "Needs reviewer response", "Confirm the fixture.",
		"--thread", "decision", "--responder", address)
	progress := adminJSON[cliSendSummary](t, sender, "send", room, "PROGRESS", "Mention without a question", "Progress fixture.",
		"--thread", "progress", "--mention", address)
	plain := adminJSON[cliSendSummary](t, sender, "send", room, "PROGRESS", "Ordinary room update", "Ordinary fixture.",
		"--thread", "updates")

	response := adminJSON[[]waitLine](t, receiver, "wait", "--needs", "answer", "--room", room,
		"--marker", "progress,question", "--thread", "decision", "--mentioned-only", "--timeout", "1")
	if len(response) != 1 || response[0].Envelope == nil || response[0].ID != question.Envelope.ID ||
		response[0].Mentioned == nil || !*response[0].Mentioned || response[0].ReplyRequested == nil ||
		!*response[0].ReplyRequested || !slices.Equal(response[0].Responders, []string{address}) ||
		response[0].Body != "Confirm the fixture." || !response[0].SignatureVerified {
		t.Fatalf("filtered wait did not retain the original envelope and directed response: %+v", response)
	}
	notice := adminJSON[[]waitLine](t, receiver, "wait", "--room", room, "--thread", "progress", "--timeout", "1")
	if len(notice) != 1 || notice[0].Envelope == nil || notice[0].ID != progress.Envelope.ID ||
		notice[0].Mentioned == nil || !*notice[0].Mentioned ||
		notice[0].ReplyRequested == nil || *notice[0].ReplyRequested || len(notice[0].Responders) != 0 {
		t.Fatalf("a mention silently became a response request: %+v", notice)
	}
	ordinary := adminJSON[[]waitLine](t, receiver, "wait", "--room", room, "--thread", "updates", "--timeout", "1")
	if len(ordinary) != 1 || ordinary[0].Envelope == nil || ordinary[0].ID != plain.Envelope.ID ||
		ordinary[0].Mentioned != nil || ordinary[0].ReplyRequested != nil {
		t.Fatalf("ordinary message acquired personal attention fields: %+v", ordinary)
	}
	repeat := adminJSON[[]waitLine](t, receiver, "wait", "--room", room, "--thread", "decision", "--timeout", "1")
	if len(repeat) != 1 || repeat[0].Envelope == nil || repeat[0].ID != question.Envelope.ID || repeat[0].Handled {
		t.Fatalf("wait consumed a message without a claim: %+v", repeat)
	}
	code, out, stderr := runCLITest(t, receiver.Root, receiver.Env, "", "wait", "--room", room, "--thread", "decision", "--timeout", "1")
	if code != ExitOK || stderr != "" || !strings.Contains(out, "Needs reviewer response [mentioned] [reply requested]") {
		t.Fatalf("human wait output lost the response indication: %d %q %q", code, out, stderr)
	}
}

func TestWaitProjectionDropsEmptyEnvelopeAndUsesAgentDefault(t *testing.T) {
	envelopeOnly := &envelope.Envelope{ID: "fixture-id"}
	got := waitRows([]router.InboxItem{{}, {Envelope: envelopeOnly, Adapter: "local", Cursor: "1"}})
	if len(got) != 1 || got[0].Envelope != envelopeOnly || got[0].Kind != "agent" || got[0].Cursor != "1" {
		t.Fatalf("wait projection changed a valid envelope or emitted an empty row: %+v", got)
	}
}
