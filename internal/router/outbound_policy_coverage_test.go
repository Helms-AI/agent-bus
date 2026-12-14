package router

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestSendBlocksPolicyViolationsBeforeCreatingOutboxIntent(t *testing.T) {
	ctx := t.Context()
	transport := &failingSendFixture{Adapter: adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "sender"})}
	store := state.NewFileState(t.TempDir(), nil)
	policy := map[string]any{"mode": "enforce", "max_subject_words": 2}
	config := map[string]any{
		"plain_language": policy,
		"markers":        []string{"PROGRESS"},
		"limits":         map[string]any{"max_body_bytes": 80},
		"registry": map[string]any{"agents": map[string]any{
			"sender": map[string]any{"may_send": "*"},
		}},
	}
	router := New(Options{
		Self: "sender", Routes: []string{"fake"}, State: store, RawConfig: config,
		Env: map[string]string{"HARNESS_SPI_HOME": t.TempDir()}, Adapters: map[string]adapters.Adapter{"fake": transport},
	})
	request := SendRequest{To: "peer", Marker: "PROGRESS", Subject: "Long subject beyond limit", Body: "An update.", SubmissionID: "blocked"}
	if _, err := router.Send(ctx, request); !buserr.HasCode(err, "plain_language_violation") {
		t.Fatalf("long subject should be blocked: %v", err)
	}
	if record, err := store.Outbox(router.Self).Get(ctx, request.SubmissionID); err != nil || record != nil || transport.calls != 0 {
		t.Fatalf("blocked send leaked to a route or outbox: %+v, %v, calls %d", record, err, transport.calls)
	}
	policy["mode"] = "warn"
	sent, err := router.Send(ctx, request)
	if err != nil || len(sent.Notices) != 1 || len(sent.Receipts) != 1 || transport.calls != 1 {
		t.Fatalf("warn mode did not report and deliver: %+v, %v", sent, err)
	}
	request.SubmissionID = "other-marker"
	request.Marker = "STATUS"
	if _, err := router.Send(ctx, request); err == nil || transport.calls != 1 {
		t.Fatalf("marker allowlist was bypassed: %v", err)
	}
	request.Marker = "PROGRESS"
	request.Body = "This local message body intentionally extends beyond the configured transport limit. It must be rejected."
	if _, err := router.Send(ctx, request); err == nil || transport.calls != 1 {
		t.Fatalf("configured body limit was bypassed: %v", err)
	}
	request.Body = "Accepted content."
	request.From = "different"
	if _, err := router.Send(ctx, request); !buserr.HasCode(err, "identity") {
		t.Fatalf("sender override = %v", err)
	}
	request.From = ""
	request.Room, request.Direct = &request.To, true
	if _, err := router.Send(ctx, request); !buserr.HasCode(err, "ambiguous_address") {
		t.Fatalf("ambiguous private room destination = %v", err)
	}
	request.Room, request.Direct = nil, false
	if err := store.SetPaused(ctx, "fake", true); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Send(ctx, request); !buserr.HasCode(err, "paused") || transport.calls != 1 {
		t.Fatalf("paused route accepted delivery: %v", err)
	}
}
