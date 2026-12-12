package bus

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

func TestSPISessionReadAndSummary(t *testing.T) {
	for _, nats := range []bool{false, true} {
		name := "local"
		if nats {
			name = "jetstream"
		}
		t.Run(name, func(t *testing.T) {
			a, b := conversationPeers(t, nats)
			const body = "Specific text that must stay in the mailbox."
			due := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			sent := messageCall[spi.MessagingSendResult](t, a, "ask", spi.MessagingSendParams{To: "beta", Body: body, Deadline: due})
			bc, err := b.openContext(t.Context(), true)
			if err != nil {
				t.Fatal(err)
			}
			until := bc.Identity.LeaseUntil
			endpoint := bc.Endpoint
			_ = bc.Close()
			summary := func(h *MultiContractSPIHandler, budget int) string {
				t.Helper()
				res, err := h.collectContext(t.Context(), spi.ContextCollectParams{MaxTokens: budget}, spi.WireRequestContext{})
				if err != nil {
					t.Fatal(err)
				}
				if len(res.Items) == 0 {
					return ""
				}
				item := res.Items[0]
				if item.Tokens > budget || strings.Contains(item.Markdown, body) {
					t.Fatalf("unsafe summary %q", item.Markdown)
				}
				return item.Markdown
			}
			if got := summary(b, 1000); !strings.Contains(got, "unread=1") || !strings.Contains(got, *sent.MessageID) || !strings.Contains(got, due) {
				t.Fatalf("missing summary fields: %s", got)
			}
			if got := summary(a, 1000); !strings.Contains(got, "Waiting on "+endpoint) {
				t.Fatalf("no outstanding summary: %s", got)
			}
			b.opts.Env["AGENT_BUS_CONTEXT_DETAIL"] = "counts"
			if got := summary(b, 1500); !strings.Contains(got, "questions=1") || strings.Contains(got, *sent.MessageID) || strings.Contains(got, endpoint) || strings.Contains(got, due) {
				t.Fatalf("unexpected counts summary %q", got)
			}
			b.opts.Env["AGENT_BUS_CONTEXT_DETAIL"] = "off"
			b.opts.Env["AGENT_BUS_COMMUNICATION_STYLE"] = "review"
			if got := summary(b, 1500); strings.Contains(got, "questions=") || strings.Contains(got, *sent.MessageID) || !strings.Contains(got, "Report the finding") {
				t.Fatalf("unexpected style-only summary %q", got)
			}
			delete(b.opts.Env, "AGENT_BUS_CONTEXT_DETAIL")
			delete(b.opts.Env, "AGENT_BUS_COMMUNICATION_STYLE")
			if summary(b, 1) != "" {
				t.Fatal("budget ignored")
			}
			bc, err = b.openContext(t.Context(), true)
			if err != nil {
				t.Fatal(err)
			}
			defer bc.Close()
			if endpoint != bc.Endpoint || until != bc.Identity.LeaseUntil || bc.Identity.Writable {
				t.Fatal("read changed endpoint or lease")
			}
			opts := b.opts
			opts.Env = maps.Clone(opts.Env)
			opts.Env["AGENT_BUS_SESSION_ID"] = "absent"
			missing := NewMultiContractSPIHandler(opts)
			result := missing.HandleEnvelope(t.Context(), spi.WireRequestEnvelope{Contract: spi.ContractAgentMessaging, Op: "inbox", Params: json.RawMessage("{}")})
			if result.OK || result.Error.Code != spi.ErrUnavailable || !strings.Contains(summary(missing, 500), "unavailable") {
				t.Fatalf("missing session treated as empty: %+v", result)
			}
		})
	}
}

// Signed NATS history requests proactively renew short leases. An SPI reader
// must never change the record, even after an inactive session's lease expires.
func TestSPIReadLeavesShortAndExpiredLeasesToActiveHarness(t *testing.T) {
	a, b := conversationPeers(t, true)
	sent := messageCall[spi.MessagingSendResult](t, a, "send", spi.MessagingSendParams{To: "beta", Body: "Check session continuity."})
	// Set the time of the last active registration without sleeping for a lease.
	activate := func(remaining time.Duration) int64 {
		t.Helper()
		last := time.Now().Add(remaining - time.Duration(identity.DefaultLeaseTTLMS)*time.Millisecond)
		bc, err := Open(t.Context(), OpenOptions{CWD: b.opts.CWD, Env: b.opts.Env, Now: func() time.Time { return last }})
		if err != nil {
			t.Fatal(err)
		}
		defer bc.Close()
		return bc.Identity.LeaseUntil
	}
	verify := func(until int64) {
		t.Helper()
		ro, err := b.openContext(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		if ro.Identity.Writable || ro.Identity.LeaseUntil != until {
			t.Fatal("passive inbox changed the stored lease")
		}
		if err := ro.Identity.RenewLease(t.Context()); !buserr.HasCode(err, "read_only") {
			t.Fatalf("read-only lease extension was not rejected: %v", err)
		}
	}
	read := func() {
		t.Helper()
		result := messageCall[spi.MessagingInboxResult](t, b, "inbox", spi.MessagingInboxParams{})
		if len(result.Messages) != 1 || result.Messages[0].ID != *sent.MessageID {
			t.Fatalf("lost message across lease boundary: %+v", result)
		}
	}
	until := activate(12 * time.Second)
	read()
	verify(until)
	expired := activate(-time.Second)
	stale := messageRequest(t, b, "inbox", spi.MessagingInboxParams{})
	if stale.OK || stale.Error == nil {
		t.Fatalf("passive read silently resumed expired session: %+v", stale)
	}
	verify(expired)
	resumed := activate(time.Minute)
	read()
	verify(resumed)
}
