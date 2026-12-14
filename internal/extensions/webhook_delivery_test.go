package extensions

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type webhookTransport func(*http.Request) (*http.Response, error)

func (transport webhookTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

type observedWebhook struct {
	id        string
	body      string
	timestamp string
	signature string
}

func TestWebhookRetainsDeliveryIdentityAcrossRetriesAndDeduplicatesSuccess(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	key := "webhook-fixture-signing-key"
	skew := 15
	var requests []observedWebhook
	client := &http.Client{Transport: webhookTransport(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
		if request.Method != http.MethodPost || request.Header.Get("X-Agent-Bus-Event") != "post" ||
			request.Header.Get("X-Fixture") != "room-update" {
			t.Fatalf("unexpected webhook request: %s %+v", request.Method, request.Header)
		}
		observed := observedWebhook{
			id: request.Header.Get("X-Agent-Bus-Delivery"), body: string(body),
			timestamp: request.Header.Get("X-Agent-Bus-Timestamp"), signature: request.Header.Get("X-Agent-Bus-Signature-256"),
		}
		requests = append(requests, observed)
		if observed.id == "" || !VerifyWebhookSignature(body, observed.timestamp, observed.signature, key, &skew, now) {
			t.Fatal("delivery lacks a verifiable identity and signature")
		}
		switch len(requests) {
		case 1:
			return nil, errors.New("fixture transport unavailable")
		case 2:
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
		case 3:
			return &http.Response{StatusCode: http.StatusRequestTimeout, Body: http.NoBody}, nil
		case 4:
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		case 5:
			return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
		default:
			return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, nil
		}
	})}
	extension, err := NewWebhookExtension(WebhookOptions{
		Name: "room-audit", Mode: ModeTap, URL: "https://webhook.example/events",
		HTTPClient: client, Now: func() time.Time { return now }, MaxRetries: 4, BatchSize: 1,
		SecretEnv: "FIXTURE_WEBHOOK_KEY", Env: map[string]string{"FIXTURE_WEBHOOK_KEY": key},
		Headers: map[string]string{"X-Fixture": "room-update"}, IncludeKinds: []string{"post"},
	})
	if err != nil {
		t.Fatal(err)
	}

	seq := uint64(7)
	event := BackboneEvent{Seq: &seq, Kind: "post", Envelope: makeTestEnv(t, "post-one", "alpha", "beta", "Review", "Ready for review")}
	receipt, err := extension.OnEvent(ctx, event, ExtensionContext{})
	if err != nil || receipt["status"] != http.StatusAccepted || receipt["delivered"] != true || len(requests) != 5 {
		t.Fatalf("delivery after transient failures: %+v, %d attempts (%v)", receipt, len(requests), err)
	}
	for _, request := range requests[1:] {
		if request != requests[0] || receipt["delivery_id"] != request.id {
			t.Fatal("retry changed the delivery id, payload, timestamp, or signature")
		}
	}
	observation := requests[0]
	for _, ts := range []time.Time{now.Add(-time.Minute), now.Add(time.Minute)} {
		if VerifyWebhookSignature([]byte(observation.body), observation.timestamp, observation.signature, key, &skew, ts) {
			t.Fatal("signature replay outside the allowed timestamp skew was accepted")
		}
	}
	if VerifyWebhookSignature([]byte(observation.body+" "), observation.timestamp, observation.signature, key, &skew, now) {
		t.Fatal("changed delivery body verified")
	}

	receipt, err = extension.OnEvent(ctx, event, ExtensionContext{})
	if err != nil || receipt["duplicate"] != true || len(requests) != 5 {
		t.Fatalf("already-delivered event was not deduplicated: %+v (%v)", receipt, err)
	}
	receipt, err = extension.OnEvent(ctx, BackboneEvent{Kind: "archive"}, ExtensionContext{})
	if err != nil || receipt["reason"] != "kind_filtered" || len(requests) != 5 {
		t.Fatalf("non-matching event was not filtered: %+v (%v)", receipt, err)
	}

	nextSeq := uint64(8)
	next := BackboneEvent{Seq: &nextSeq, Kind: "post"}
	receipt, err = extension.OnBatch(ctx, []BackboneEvent{event, next}, ExtensionContext{})
	if receipt != nil || !buserr.HasCode(err, "webhook_delivery_failed") || len(requests) != 6 {
		t.Fatalf("permanent 400 triggered retries or returned the wrong error: %+v, %d attempts (%v)", receipt, len(requests), err)
	}
	_, err = extension.OnEvent(ctx, next, ExtensionContext{})
	if !buserr.HasCode(err, "webhook_delivery_failed") || len(requests) != 7 {
		t.Fatalf("failed delivery should remain eligible for a later attempt: %d attempts (%v)", len(requests), err)
	}
	health, err := extension.Health(ctx)
	if err != nil || health["ok"] != true || health["delivered"] != 1 || health["signed"] != true {
		t.Fatalf("unexpected health and delivery count: %+v (%v)", health, err)
	}
}

func TestWebhookHealthAndDeliveryFailWithoutConfiguredSigningKey(t *testing.T) {
	ctx := context.Background()
	client := &http.Client{Transport: webhookTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodHead || request.URL.Path != "/health" {
			t.Fatalf("unexpected health probe %s %s", request.Method, request.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})}
	env := map[string]string{}
	options := WebhookOptions{
		URL: "https://webhook.example/events", HealthURL: "https://webhook.example/health", HealthMethod: "head",
		SecretEnv: "FIXTURE_WEBHOOK_KEY", Env: env, HTTPClient: client,
	}
	extension, err := NewWebhookExtension(options)
	if err != nil {
		t.Fatal(err)
	}
	health, err := extension.Health(ctx)
	if err != nil || health["ok"] != false || health["code"] != "credential_missing" {
		t.Fatalf("missing signing credential was not reflected in health: %+v (%v)", health, err)
	}
	_, err = extension.OnEvent(ctx, BackboneEvent{Kind: "post"}, ExtensionContext{})
	if !buserr.HasCode(err, "credential_missing") {
		t.Fatalf("missing signing credential did not prevent delivery: %v", err)
	}

	env["FIXTURE_WEBHOOK_KEY"] = "webhook-fixture-health-key"
	extension, err = NewWebhookExtension(options)
	if err != nil {
		t.Fatal(err)
	}
	health, err = extension.Health(ctx)
	if err != nil || health["ok"] != false || health["code"] != "health_probe_failed" || health["status"] != http.StatusServiceUnavailable {
		t.Fatalf("unhealthy endpoint did not report its HTTP status: %+v (%v)", health, err)
	}
	client.Transport = webhookTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unavailable: " + env["FIXTURE_WEBHOOK_KEY"])
	})
	health, err = extension.Health(ctx)
	detail, ok := health["detail"].(string)
	if err != nil || health["code"] != "health_probe_failed" || !ok || detail == "" || strings.Contains(detail, env["FIXTURE_WEBHOOK_KEY"]) {
		t.Fatalf("health probe failure did not return a scrubbed diagnostic: %v", err)
	}
}
