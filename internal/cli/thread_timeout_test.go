package cli

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/router"
)

type cliThreadSummary struct {
	Thread string `json:"thread"`
	Unread int    `json:"unhandled"`
}

type cliSendSummary struct {
	Envelope envelope.Envelope `json:"envelope"`
}

type cliThreadIdentity struct {
	Address string `json:"address"`
}

func TestCLIThreadFiltersAndTimeoutNoticeAreConsistent(t *testing.T) {
	alice := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	alice.Env["AGENT_BUS_AGENT"] = "reviewer"
	alice.Env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	bob := adminFixture{Root: alice.Root, Env: maps.Clone(alice.Env)}
	bob.Env["AGENT_BUS_AGENT"] = "worker"
	bob.Env["AGENT_BUS_SESSION_ID"] = "fixture-worker"

	for _, fixture := range []adminFixture{alice, bob} {
		identity := adminJSON[cliThreadIdentity](t, fixture, "identity", "ensure")
		if identity.Address == "" {
			t.Fatal("identity ensure omitted the mailbox address")
		}
	}
	sent := adminJSON[cliSendSummary](t, alice, "send", "--to", "worker", "--marker", "QUESTION",
		"--subject", "Review", "--body", "Is it ready?", "--thread", "build-review", "--needs", "answer", "--ttl", "1")
	if sent.Envelope.ID == "" {
		t.Fatal("send omitted envelope identifier")
	}
	timestamp, err := time.Parse(time.RFC3339Nano, sent.Envelope.TS)
	if err != nil {
		t.Fatal(err)
	}
	threads := adminJSON[[]cliThreadSummary](t, bob, "threads")
	if len(threads) != 1 || threads[0].Thread != "build-review" || threads[0].Unread != 1 {
		t.Fatalf("recipient thread did not include the unread question: %+v", threads)
	}
	if delay := time.Until(timestamp.Add(1100 * time.Millisecond)); delay > 0 {
		time.Sleep(delay)
	}
	expired := adminJSON[[]router.TimeoutItem](t, alice, "timeouts")
	if len(expired) != 1 || expired[0].ID != sent.Envelope.ID || expired[0].Thread != "build-review" || expired[0].Posted || expired[0].TTL != 1 {
		t.Fatalf("unexpected read-only timeout report: %+v", expired)
	}
	posted := adminJSON[[]router.TimeoutItem](t, alice, "timeouts", "--post")
	if len(posted) != 1 || !posted[0].Posted || !posted[0].SentNow {
		t.Fatalf("timeout post did not issue the notice: %+v", posted)
	}
	retried := adminJSON[[]router.TimeoutItem](t, alice, "timeouts", "--post")
	if len(retried) != 1 || !retried[0].Posted || retried[0].SentNow || retried[0].ID != sent.Envelope.ID {
		t.Fatalf("repeating a timeout duplicated the notice: %+v", retried)
	}
}

type cliRetryReceipt struct {
	Adapter string `json:"adapter"`
}

type cliRetrySummary struct {
	cliSendSummary
	SubmissionID string                `json:"submission_id"`
	Delivered    []cliRetryReceipt     `json:"delivered"`
	Failed       []router.RouteFailure `json:"failed"`
}

func TestCLIRetryPreservesEnvelopeAndDoesNotRedeliver(t *testing.T) {
	sender := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	sender.Env["AGENT_BUS_AGENT"] = "reviewer"
	sender.Env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	receiver := adminFixture{Root: sender.Root, Env: maps.Clone(sender.Env)}
	receiver.Env["AGENT_BUS_AGENT"] = "worker"
	receiver.Env["AGENT_BUS_SESSION_ID"] = "fixture-worker"
	for _, fixture := range []adminFixture{sender, receiver} {
		if value := adminJSON[cliThreadIdentity](t, fixture, "identity", "ensure"); value.Address == "" {
			t.Fatal("identity ensure omitted the mailbox address")
		}
	}

	code, _, _ := runCLITest(t, sender.Root, sender.Env, "", "retry")
	if code != ExitUsage {
		t.Fatalf("retry without submission id returned %d", code)
	}
	code, stdout, stderr := runCLITest(t, sender.Root, sender.Env, "", "retry", "unknown")
	if code == ExitOK || !strings.Contains(stdout+stderr, "submission unknown not found") {
		t.Fatalf("unknown submission returned %d: %s %s", code, stdout, stderr)
	}

	const id = "1234567890abcdef1234567890abcdef"
	sent := adminJSON[cliRetrySummary](t, sender, "send", "--to", "worker", "--marker", "PROGRESS",
		"--subject", "Review", "--body", "Ready for review", "--thread", "build-review", "--submission-id", id)
	if sent.SubmissionID != id || sent.Envelope.ID == "" || len(sent.Delivered) != 1 || sent.Delivered[0].Adapter != "local" {
		t.Fatalf("invalid initial submission receipt: %+v", sent)
	}
	for _, args := range [][]string{{"retry", id}, {"retry", "--submission-id", id}} {
		res := adminJSON[cliRetrySummary](t, sender, args...)
		if res.SubmissionID != id || res.Envelope.ID != sent.Envelope.ID ||
			res.Envelope.TS != sent.Envelope.TS || res.Envelope.Body != sent.Envelope.Body ||
			len(res.Failed) != 0 || len(res.Delivered) != 1 || res.Delivered[0] != sent.Delivered[0] {
			t.Fatalf("retry changed the persisted delivery receipt: %+v", res)
		}
	}
	threads := adminJSON[[]cliThreadSummary](t, receiver, "threads")
	if len(threads) != 1 || threads[0].Thread != "build-review" || threads[0].Unread != 1 {
		t.Fatalf("retry produced duplicate delivery or the wrong thread: %+v", threads)
	}
}
