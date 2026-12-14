package extensions

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

type hostDeliveryFrame struct {
	Events []json.RawMessage `json:"events"`
}

func TestHostCoverageBatchOrdering(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("events")
	for i, id := range []string{"one", "two", "loop", "three", "four", "five"} {
		var via []string
		if i == 2 {
			via = []string{"archive"}
		}
		if err := stream.Publish(ctx, makeTestEnv(t, id, "writer", "reader", "note", id, via...), nil); err != nil {
			t.Fatal(err)
		}
	}
	var sizes []int
	client := &http.Client{Transport: webhookTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var data hostDeliveryFrame
		if err := json.NewDecoder(req.Body).Decode(&data); err != nil {
			return nil, err
		}
		sizes = append(sizes, len(data.Events))
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
	})}
	ext, err := NewWebhookExtension(WebhookOptions{Name: "archive", URL: "https://hooks.example.org/delivery", BatchSize: 2, HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	h := NewExtensionHost(HostOptions{EventSource: stream, PollInterval: time.Hour, BatchSize: 6})
	defer h.Close(ctx)
	if err := h.Register(ext); err != nil {
		t.Fatal(err)
	}
	other := hostCoverageRegister(t, h, FakeOptions{Name: "other"})
	start := uint64(2)
	if _, err := h.store.SetCheckpoint(ctx, other.Name(), &start, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) || len(other.Events) != 4 || other.Events[0].Envelope.ID != "loop" {
		t.Fatal(sizes, len(other.Events))
	}
	cp, err := h.store.GetCheckpoint(ctx, ext.Name())
	if err != nil || cp.Seq != 6 {
		t.Fatal(cp, err)
	}
	if err := h.SyncOnce(ctx); err != nil || len(sizes) != 3 {
		t.Fatal("redelivery", sizes, err)
	}
}

func TestHostCoverageBatchRecovery(t *testing.T) {
	ctx := t.Context()
	stream := NewMemoryEventSource("events")
	for _, id := range []string{"one", "two", "three", "four"} {
		stream.Append(BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, id, "writer", "reader", "status", "update")})
	}
	attempts := 0
	client := &http.Client{Transport: webhookTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		attempts++
		if attempts == 1 {
			return nil, errors.New("delivery interrupted")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	ext, err := NewWebhookExtension(WebhookOptions{Name: "archive", URL: "https://hooks.example.org/delivery", BatchSize: 4, HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	dlq := false
	h := NewExtensionHost(HostOptions{EventSource: stream, Now: func() time.Time { return now }, DeadLetterOnExhaust: &dlq, PollInterval: time.Hour, BatchSize: 4, RetryBaseDelay: time.Minute})
	defer h.Close(ctx)
	if err := h.Register(ext); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	cp, err := h.store.GetCheckpoint(ctx, ext.Name())
	if err != nil || cp.Seq != 0 || attempts != 1 {
		t.Fatal("advanced or immediately retried failed batch", cp, attempts, err)
	}
	now = now.Add(time.Minute)
	if err := h.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	cp, err = h.store.GetCheckpoint(ctx, ext.Name())
	if err != nil || cp.Seq != 4 || attempts != 2 {
		t.Fatal("batch failed to recover", cp, attempts, err)
	}
}

func TestHostCoverageWebhookHealthAndFilters(t *testing.T) {
	ctx := t.Context()
	const url = "https://events.example.org/hooks"
	for _, opts := range []WebhookOptions{
		{URL: url, Mode: ModeBridge}, {URL: url, BatchSize: -1}, {URL: url, SecretEnv: "invalid name"},
		{URL: url, IncludeKinds: []string{"unrecognized"}}, {URL: url, Headers: map[string]string{" ": "field"}},
	} {
		if _, err := NewWebhookExtension(opts); err == nil {
			t.Fatal("accepted invalid options", opts)
		}
	}
	disabled := false
	missing, err := NewWebhookExtension(WebhookOptions{URL: url, Enabled: &disabled, SecretEnv: "MISSING_FIXTURE", Env: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if report, err := missing.Health(ctx); err != nil || report["code"] != "credential_missing" || missing.Enabled() {
		t.Fatal(report, err)
	}
	ec := ExtensionContext{}
	ev := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "id", "writer", "reader", "status", "update")}
	if _, err := missing.OnEvent(ctx, ev, ec); err == nil {
		t.Fatal("delivered without required configuration")
	}
	var calls int
	client := &http.Client{Transport: webhookTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method == http.MethodHead {
			if calls == 1 {
				return nil, errors.New("offline")
			}
			if calls == 2 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
		} else if req.Header.Get("X-Agent-Bus-Event") != "post" {
			return nil, errors.New("expected single post")
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
	w, err := NewWebhookExtension(WebhookOptions{Name: "delivery", URL: url, HealthURL: url, HealthMethod: "head", BatchSize: 1, HTTPClient: client, IncludeKinds: []string{"post"}, Markers: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		report, err := w.Health(ctx)
		if err != nil || report["ok"] != (i == 2) {
			t.Fatal(report, err)
		}
	}
	loop := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "loop", "writer", "reader", "status", "update", "delivery")}
	for i := range 2 {
		report, err := w.OnBatch(ctx, []BackboneEvent{{}, {Kind: "members"}, loop, ev}, ec)
		if err != nil || report["delivered"] != 1-i || calls != 4 {
			t.Fatal(report, calls, err)
		}
	}
}

func TestHostCoverageNATSStreamAndAdapterLifecycle(t *testing.T) {
	ctx := t.Context()
	client, src := liveStream(t, 8)
	if _, err := client.JS.Publish(src.paths.Events, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if info, err := src.Health(ctx); err != nil || info["ok"] != true || info["last_seq"] != uint64(1) {
		t.Fatal(info, err)
	}
	if err := client.JS.DeleteStream(src.paths.Stream); err != nil {
		t.Fatal(err)
	}
	if info, err := src.Health(ctx); err != nil || info["ok"] != true || info["last_seq"] != 0 {
		t.Fatal(info, err)
	}
	if rows, err := src.ReadAfter(ctx, 0, 8); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	stream := NewNatsEventSource(NatsEventSourceOptions{MaxAdapters: 1, Principal: "writer", Config: natsutil.ClientConfig{Namespace: "adaptertest"}})
	defer stream.Close()
	first, err := stream.adapterFor("writer")
	if err != nil {
		t.Fatal(err)
	}
	if reused, err := stream.adapterFor("writer"); err != nil || first != reused {
		t.Fatal("adapter not reused", err)
	}
	if _, err := stream.adapterFor("reader"); err != nil {
		t.Fatal(err)
	}
	if _, ok := stream.adapters["writer"]; ok || len(stream.adapters) != 1 {
		t.Fatal("adapter cache did not evict the previous writer")
	}
}
