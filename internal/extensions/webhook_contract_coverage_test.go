package extensions

import (
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestWebhookContractCoverageSignatures(t *testing.T) {
	now := time.Unix(1700000000, 0)
	body := []byte("local fixture")
	const key = "fixture-signature"
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := computeWebhookSig(key, ts, body)
	skew := 15
	if !VerifyWebhookSignature(body, " "+ts+" ", sig, key, nil, now.Add(time.Hour)) {
		t.Fatal("timestamp normalization failed with no age limit")
	}
	for _, offset := range []int{-16, -15, 15, 16} {
		valid := VerifyWebhookSignature(body, ts, sig, key, &skew, now.Add(time.Duration(offset)*time.Second))
		if valid != (offset >= -skew && offset <= skew) {
			t.Errorf("offset=%d valid=%t", offset, valid)
		}
	}
	for _, test := range []struct{ stamp, signature, key string }{
		{ts, sig, ""}, {ts, "unsupported", key}, {"invalid", sig, key}, {"9223372036854775808", sig, key},
	} {
		if VerifyWebhookSignature(body, test.stamp, test.signature, test.key, nil, now) {
			t.Fatal("malformed signature input accepted")
		}
	}
}

func TestWebhookContractCoverageEndpointClasses(t *testing.T) {
	// Address classification is local only. No connection is attempted.
	for _, test := range []struct {
		ip      net.IP
		blocked bool
	}{
		{nil, true}, {net.IPv6loopback, true}, {net.IPv6unspecified, true},
		{net.IPv6linklocalallnodes, true}, {net.ParseIP("fe80::1"), true},
		{net.IPv4(239, 0, 0, 1), true}, {net.IPv4(240, 0, 0, 1), true},
		{net.IPv4(100, 63, 255, 255), false}, {net.IPv4(100, 64, 0, 0), true},
		{net.IPv4(100, 127, 255, 255), true}, {net.IPv4(100, 128, 0, 0), false},
		{net.IPv4(198, 18, 0, 0), true}, {net.IPv4(198, 19, 255, 255), true},
		{net.IPv4(198, 51, 100, 1), false}, {net.ParseIP("2001:db8::1"), false},
	} {
		if got := isPrivateOrSpecialIP(test.ip); got != test.blocked {
			t.Errorf("IP %v: blocked=%v want %v", test.ip, got, test.blocked)
		}
	}
	for _, raw := range []string{" ", "https://%", "file:///events", "https:///events", "http://example.test/hook"} {
		if _, err := ValidateEndpointURL(raw, true, false); !buserr.HasCode(err, "invalid_url") {
			t.Errorf("unexpected configuration result for %q: %v", raw, err)
		}
	}
	for _, raw := range []string{"https://[::1]/events", "https://demo.localhost/events"} {
		if _, err := ValidateEndpointURL(raw, false, false); !buserr.HasCode(err, "ssrf_blocked") {
			t.Errorf("unexpected loopback result: %v", err)
		}
	}
	if u, err := ValidateEndpointURL("http://demo.localhost/events", true, false); err != nil || u.Hostname() != "demo.localhost" {
		t.Fatalf("loopback development endpoint unavailable: %v", err)
	}
}

func TestWebhookContractCoverageConfiguration(t *testing.T) {
	const endpoint = "https://example.test/events"
	for _, test := range []struct {
		opts WebhookOptions
		code string
	}{
		{WebhookOptions{}, "invalid_url"},
		{WebhookOptions{URL: endpoint, HealthURL: "not a URL"}, "invalid_url"},
		{WebhookOptions{URL: endpoint, Name: "bad name"}, "bad_extension"},
		{WebhookOptions{URL: endpoint, Headers: map[string]string{"X-aGENT-bUS-Delivery": "custom"}}, "bad_config"},
		{WebhookOptions{URL: endpoint, Headers: map[string]string{"X-Fixture": "Bearer " + strings.Repeat("x", 24)}}, "secret_detected"},
	} {
		if w, err := NewWebhookExtension(test.opts); w != nil || !buserr.HasCode(err, test.code) {
			t.Fatalf("expected configuration error %s, got %v", test.code, err)
		}
	}
	const envName = "AGENT_BUS_TEST_HOOK_OPTION"
	t.Setenv(envName, "")
	w, err := NewWebhookExtension(WebhookOptions{URL: endpoint, TimeoutMS: 1200, SecretEnv: envName})
	if err != nil {
		t.Fatal(err)
	}
	if w.httpClient.Timeout != 1200*time.Millisecond || w.signingKey() != "" {
		t.Fatal("unexpected defaults")
	}
	t.Setenv(envName, "local-value")
	if w.signingKey() != "local-value" {
		t.Fatal("environment changes went unnoticed")
	}
	// An invalid stored endpoint must fail health and delivery before transport.
	w.url = "https://%"
	if report, err := w.Health(t.Context()); err != nil || report["ok"] != false || report["code"] != "invalid_url" {
		t.Fatalf("health=%v err=%v", report, err)
	}
	if _, err := w.OnEvent(t.Context(), BackboneEvent{Kind: "archive"}, ExtensionContext{}); !buserr.HasCode(err, "invalid_url") {
		t.Fatalf("request error=%v", err)
	}
}

func TestWebhookContractCoverageLocalDelivery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/events" || r.Header.Get("X-Agent-Bus-Event") != "archive" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	for _, private := range []bool{false, true} {
		w, err := NewWebhookExtension(WebhookOptions{URL: server.URL + "/events", AllowHTTP: true, AllowPrivate: private})
		if err != nil {
			t.Fatal(err)
		}
		defer w.httpClient.CloseIdleConnections()
		if report, err := w.OnEvent(t.Context(), BackboneEvent{Kind: "archive"}, ExtensionContext{}); err != nil || report["status"] != http.StatusNoContent {
			t.Fatalf("private=%v report=%v error=%v", private, report, err)
		}
	}
	// A configured HTTPS client must reject a loopback destination while dialing.
	strict, err := NewWebhookExtension(WebhookOptions{URL: "https://example.test/events"})
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := strict.httpClient.Transport.(*http.Transport)
	if !ok || transport.DialContext == nil {
		t.Fatal("missing default HTTP transport")
	}
	for _, addr := range []string{"", server.Listener.Addr().String()} {
		conn, err := transport.DialContext(t.Context(), "tcp", addr)
		if conn != nil {
			_ = conn.Close()
			t.Fatal("unexpected connection")
		}
		if err == nil || addr != "" && !buserr.HasCode(err, "ssrf_blocked") {
			t.Fatalf("unexpected resolution result for %q: %v", addr, err)
		}
	}
}

func TestWebhookContractCoverageDeliveryCache(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: webhookTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		calls++
		status := http.StatusAccepted
		if calls == 1 {
			status = http.StatusTemporaryRedirect
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})}
	w, err := NewWebhookExtension(WebhookOptions{URL: "https://example.test/events", HTTPClient: client, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	payload := projectTapRecord(BackboneEvent{Kind: "archive"})
	payload["metric"] = math.Inf(1)
	var valueError *json.UnsupportedValueError
	if _, err := w.deliverPayload(ctx, "archive", payload); !errors.As(err, &valueError) || calls != 0 {
		t.Fatalf("invalid JSON reached transport: %v", err)
	}
	ec := ExtensionContext{}
	if _, err := w.OnEvent(ctx, BackboneEvent{}, ec); !buserr.HasCode(err, "bad_extension") {
		t.Fatalf("missing event kind: %v", err)
	}
	loop := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "origin", "source", "reader", "status", "hello", w.Name())}
	if r, err := w.OnEvent(ctx, loop, ec); err != nil || r["reason"] != "loop" || calls != 0 {
		t.Fatalf("loop result=%v err=%v calls=%d", r, err, calls)
	}

	seq := uint64(1)
	ev := BackboneEvent{Kind: "archive", Seq: &seq}
	if _, err := w.OnEvent(ctx, ev, ec); !buserr.HasCode(err, "webhook_delivery_failed") || calls != 1 || w.isSeen("seq:1") {
		t.Fatalf("failed attempt changed cache or retried: calls=%d err=%v", calls, err)
	}
	if r, err := w.OnEvent(ctx, ev, ec); err != nil || r["delivered"] != true || calls != 2 {
		t.Fatalf("successful retry=%v err=%v", r, err)
	}
	w.remember("")
	w.remember("seq:1")
	if len(w.seenOrder) != 1 || w.isSeen("") {
		t.Fatal("empty or duplicate identity took a cache slot")
	}
	for n := 2; n <= 4096; n++ {
		w.remember("seq:" + strconv.Itoa(n))
	}
	if !w.isSeen("seq:1") {
		t.Fatal("evicted before reaching capacity")
	}
	w.remember("seq:4097")
	if w.isSeen("seq:1") || !w.isSeen("seq:2") || len(w.seen) != 4096 {
		t.Fatal("oldest identity not evicted at capacity")
	}
	if r, err := w.OnEvent(ctx, ev, ec); err != nil || r["delivered"] != true || calls != 3 || w.DeliveredCount != 2 {
		t.Fatalf("evicted event=%v err=%v calls=%d", r, err, calls)
	}
	for range 2 {
		if r, err := w.OnEvent(ctx, BackboneEvent{Kind: "archive"}, ec); err != nil || r["delivered"] != true {
			t.Fatalf("unkeyed event=%v err=%v", r, err)
		}
	}
	if calls != 5 || len(w.seenOrder) != 4096 {
		t.Fatalf("unkeyed delivery calls=%d keys=%d", calls, len(w.seenOrder))
	}
}
