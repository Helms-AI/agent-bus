package router

import (
	"context"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type failingSendFixture struct {
	adapters.Adapter
	refuse bool
	calls  int
}

func (f *failingSendFixture) Send(ctx context.Context, env *envelope.Envelope, opts adapters.SendOptions) (*adapters.SendReceipt, error) {
	f.calls++
	if f.refuse {
		return nil, buserr.New("offline", "fixture route offline")
	}
	return f.Adapter.Send(ctx, env, opts)
}

func TestRetrySubmissionRetriesOnlyIncompleteRoutes(t *testing.T) {
	ctx := t.Context()
	newRoute := func(name string) *failingSendFixture {
		return &failingSendFixture{Adapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: name, Agent: "sender"})}
	}
	first, last := newRoute("first"), newRoute("last")
	last.refuse = true
	router := New(Options{
		Self: "sender", Routes: []string{"first", "last"},
		Adapters: map[string]adapters.Adapter{"first": first, "last": last},
		State:    state.NewFileState(t.TempDir(), nil),
	})
	if _, err := router.RetrySubmission(ctx, "missing"); !buserr.HasCode(err, "not_found") {
		t.Fatalf("unknown submission = %v", err)
	}
	key := "partial-disposable"
	sent, err := router.Send(ctx, SendRequest{
		To: "reader", Marker: "PROGRESS", Subject: "Ready", Body: "Local fixture", SubmissionID: key,
	})
	if err != nil || len(sent.Receipts) != 1 || len(sent.Failed) != 1 || sent.Failed[0].Adapter != "last" {
		t.Fatalf("initial partial delivery = %+v, %v", sent, err)
	}
	failed, err := router.RetrySubmission(ctx, key)
	if err != nil || len(failed.Failed) != 1 || failed.Failed[0].Code != "offline" ||
		len(failed.Receipts) != 1 || !failed.Receipts[0].Duplicate || first.calls != 1 || last.calls != 2 {
		t.Fatalf("retry did not preserve partial result: %+v, %v; calls %d/%d", failed, err, first.calls, last.calls)
	}
	if err := router.State.SetPaused(ctx, "last", true); err != nil {
		t.Fatal(err)
	}
	if _, err := router.RetrySubmission(ctx, key); !buserr.HasCode(err, "paused") || last.calls != 2 {
		t.Fatalf("paused retry invoked adapter or returned wrong error: %v, calls %d", err, last.calls)
	}
	if err := router.State.SetPaused(ctx, "last", false); err != nil {
		t.Fatal(err)
	}
	delete(router.Adapters, "last")
	if _, err := router.RetrySubmission(ctx, key); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("retry accepted an unavailable adapter: %v", err)
	}
	router.Adapters["last"] = last
	last.refuse = false
	recovered, err := router.RetrySubmission(ctx, key)
	if err != nil || len(recovered.Failed) != 0 || len(recovered.Receipts) != 2 ||
		!recovered.Receipts[0].Duplicate || recovered.Receipts[1].Duplicate || recovered.Envelope.ID != sent.Envelope.ID ||
		first.calls != 1 || last.calls != 3 {
		t.Fatalf("recovery resent a completed route or changed intent: %+v, %v; calls %d/%d",
			recovered, err, first.calls, last.calls)
	}
}
