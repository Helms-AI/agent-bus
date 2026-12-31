package router

import (
	"context"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type unavailableRoutePause struct{ state.Store }

func (unavailableRoutePause) IsPaused(context.Context, string) (bool, error) {
	return false, buserr.New("network", "pause state unavailable")
}

func TestRouterRequiresPauseStateBeforeSendingOrReading(t *testing.T) {
	store := unavailableRoutePause{state.NewKVState(state.NewMemoryKVRows(), "reader", nil)}
	ad := adapters.NewFakeAdapter(adapters.FakeOptions{Name: "nats", Agent: "reader"})
	r := New(Options{Self: "reader", Adapters: map[string]adapters.Adapter{"nats": ad}, State: store})
	if sent, err := r.Send(t.Context(), SendRequest{To: "peer", Marker: "PROGRESS", Subject: "Review update"}); !buserr.HasCode(err, "network") || sent != nil {
		t.Errorf("send continued without pause state: %v", err)
	}
	result, err := r.Receive(t.Context(), ReceiveFilter{DryRun: true})
	if err != nil || len(result.Messages) != 0 || len(result.Errors) != 1 || result.Errors[0].Code != "network" || result.WatchAfter["nats"] != "" {
		t.Errorf("unread poll hid a pause failure: %+v, %v", result, err)
	}
}
