package extensions

import (
	"errors"
	"net/http"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// A sink can expose independent transports for page delivery and single-event fallback.
type hostSplitDelivery struct {
	Extension
	BatchExtension
}

func TestHostCoverageBatchFallback(t *testing.T) {
	for _, step := range []string{"accept", "reject", "retry", "circuit"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			stream := NewMemoryEventSource("history")
			for _, id := range []string{"first", "middle", "last"} {
				stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, id, "writer", "reader", "notice", "update")})
			}
			single, err := NewFakeExtension(FakeOptions{Name: "bridge", FailOn: func(ev BackboneEvent) error {
				if ev.Envelope.ID != "middle" || step == "accept" {
					return nil
				}
				if step == "reject" {
					return buserr.New("invalid_envelope", "unsupported event")
				}
				return errors.New("delivery interrupted")
			}})
			if err != nil {
				t.Fatal(err)
			}
			// Model a persisted batch destination becoming invalid before the next dispatch.
			// Request construction must fail before the client can send anything.
			batch, err := NewWebhookExtension(WebhookOptions{Name: "pages", URL: "https://example.org/notify", HTTPClient: &http.Client{Transport: webhookTransport(func(*http.Request) (*http.Response, error) {
				t.Error("unexpected outbound call")
				return nil, errors.New("no network")
			})}})
			if err != nil {
				t.Fatal(err)
			}
			batch.url = "https://["
			if health, err := batch.Health(ctx); err != nil || health["ok"] != false {
				t.Fatal(health, err)
			}
			threshold := 3
			if step == "circuit" {
				threshold = 1
			}
			host := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour, CircuitThreshold: threshold, BatchSize: 3})
			defer host.Close(ctx)
			if err := host.Register(hostSplitDelivery{single, batch}); err != nil {
				t.Fatal(err)
			}
			if err := host.Start(ctx); err != nil {
				t.Fatal(err)
			}
			cp, err := host.store.GetCheckpoint(ctx, single.Name())
			if err != nil {
				t.Fatal(err)
			}
			letters, err := host.store.ListDeadLetters(ctx, single.Name(), 0)
			if err != nil {
				t.Fatal(err)
			}
			switch step {
			case "accept":
				if cp.Seq != 3 || len(single.Events) != 3 || len(letters) != 0 {
					t.Fatal(cp, letters, len(single.Events))
				}
			case "reject":
				if cp.Seq != 3 || len(single.Events) != 2 || single.Events[1].Envelope.ID != "last" || len(letters) != 1 || letters[0].Event.Envelope.ID != "middle" {
					t.Fatal(cp, letters, len(single.Events))
				}
			case "retry", "circuit":
				if cp.Seq != 1 || len(single.Events) != 1 || len(letters) != 0 {
					t.Fatal(cp, letters, len(single.Events))
				}
				if open := host.entryByName(single.Name()).Circuit.State == "open"; open != (step == "circuit") {
					t.Fatal("unexpected circuit state", open)
				}
			}
		})
	}
}

func TestHostCoverageRetryAtFilterBoundary(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("events")
	for _, id := range []string{"first", "skip", "last"} {
		var via []string
		if id == "skip" {
			via = []string{"relay"}
		}
		stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, id, "writer", "reader", "notice", "update", via...)})
	}
	now := time.Unix(500, 0)
	sent := 0
	client := &http.Client{Transport: webhookTransport(func(request *http.Request) (*http.Response, error) {
		defer request.Body.Close()
		sent++
		if sent == 1 {
			return nil, errors.New("temporarily unavailable")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	hook, err := NewWebhookExtension(WebhookOptions{Name: "relay", URL: "https://example.org/notify", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	h := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour, BatchSize: 4, Now: func() time.Time { return now }})
	defer h.Close(ctx)
	if err := h.Register(hook); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if cp, err := h.store.GetCheckpoint(ctx, hook.Name()); err != nil || cp.Seq != 0 || sent != 1 {
		t.Fatal("filter skipped over unsuccessful prefix", cp, sent, err)
	}
	now = now.Add(time.Minute)
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if cp, err := h.store.GetCheckpoint(ctx, hook.Name()); err != nil || cp.Seq != 3 || sent != 3 {
		t.Fatal(cp, sent, err)
	}
}

func TestHostCoverageHalfOpenSkipsAreNotSuccessfulProbes(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("history")
	stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "first", "writer", "reader", "notice", "update")})
	stream.Append(BackboneEvent{Kind: "protocol"})
	stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "last", "writer", "reader", "notice", "update")})
	now := time.Unix(500, 0)
	h := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour, MaxRetries: 1, CircuitThreshold: 2, CircuitCooldown: time.Minute, RetryBaseDelay: time.Second, Now: func() time.Time { return now }})
	defer h.Close(ctx)
	probe := ""
	sink := hostCoverageRegister(t, h, FakeOptions{Name: "relay", FailOn: func(ev BackboneEvent) error {
		if ev.Envelope.ID == "first" {
			return errors.New("offline")
		}
		probe = h.entryByName("relay").Circuit.State
		return nil
	}})
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if cp, err := h.store.GetCheckpoint(ctx, sink.Name()); err != nil || cp.Seq != 1 || len(sink.Events) != 0 {
		t.Fatal(cp, sink.Events, err)
	}
	now = now.Add(time.Minute)
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if probe != "half-open" || h.entryByName("relay").Circuit.State != "closed" || len(sink.Events) != 1 {
		t.Fatal(probe, sink.Events)
	}
}
