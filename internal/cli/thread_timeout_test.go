package cli

import (
	"maps"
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
