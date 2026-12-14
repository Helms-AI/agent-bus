package adapters

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type slackHealthFixture struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func TestSlackHealthClassifiesProviderFailuresBeforeRouting(t *testing.T) {
	for _, tc := range []struct {
		name, provider, want string
		status               int
		retryAfter           string
		malformed            bool
	}{
		{name: "success", status: http.StatusOK},
		{name: "HTTP gateway failure", status: http.StatusBadGateway, want: "bad_response"},
		{name: "rate limit without delay", status: http.StatusTooManyRequests, want: "rate_limit"},
		{name: "rate limit with delay", status: http.StatusTooManyRequests, retryAfter: "7", want: "rate_limit"},
		{name: "non JSON body", status: http.StatusOK, malformed: true, want: "bad_response"},
		{name: "expired login", status: http.StatusOK, provider: "token_revoked", want: "auth"},
		{name: "missing channel", status: http.StatusOK, provider: "channel_not_found", want: "no_room"},
		{name: "outside channel", status: http.StatusOK, provider: "not_in_channel", want: "not_member"},
		{name: "archived channel", status: http.StatusOK, provider: "is_archived", want: "room_archived"},
		{name: "Slack-level throttling", status: http.StatusOK, provider: "ratelimited", want: "rate_limit"},
		{name: "unexpected semantic error", status: http.StatusOK, provider: "fixture_error", want: "bad_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called atomic.Int32
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Add(1)
				if r.URL.Path != "/auth.test" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("health attempted another provider operation: %s %s", r.Method, r.URL.Path)
				}
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				if tc.malformed {
					_, _ = io.WriteString(w, "not JSON")
					return
				}
				_ = json.NewEncoder(w).Encode(slackHealthFixture{OK: tc.provider == "" && tc.status == http.StatusOK, Error: tc.provider})
			}))
			t.Cleanup(fixture.Close)
			ad := NewSlackAdapter(SlackOptions{Agent: "reader", Env: map[string]string{SlackEnvBot: "fixture"}, APIBase: fixture.URL})
			t.Cleanup(func() { _ = ad.Close() })
			status, err := ad.Health(t.Context())
			if ad.Agent() != "reader" || ad.Type() != "slack" || called.Load() != 1 || status["type"] != "slack" {
				t.Fatalf("invalid health request or descriptor: %+v (%v), calls=%d", status, err, called.Load())
			}
			if tc.want == "" {
				if err != nil || status["ok"] != true || status["error"] != nil {
					t.Fatalf("healthy provider reported failure: %+v (%v)", status, err)
				}
			} else if !buserr.HasCode(err, tc.want) || status["ok"] != false || status["error"] != err.Error() {
				t.Fatalf("provider failure %q lost classification %q: %+v (%v)", tc.provider, tc.want, status, err)
			}
			if tc.retryAfter != "" && !strings.Contains(err.Error(), "7s") {
				t.Fatalf("provider retry delay lost: %v", err)
			}
		})
	}

	never := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("local preflight reached fixture HTTP server")
		http.NotFound(w, r)
	}))
	t.Cleanup(never.Close)
	ad := NewSlackAdapter(SlackOptions{Agent: "reader", Env: map[string]string{}, APIBase: never.URL})
	if got, err := ad.Health(t.Context()); got["ok"] != false || !buserr.HasCode(err, "auth") {
		t.Fatalf("missing Slack credential did not fail before dispatch: %+v (%v)", got, err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	ad = NewSlackAdapter(SlackOptions{Agent: "reader", Env: map[string]string{SlackEnvBot: "fixture"}, APIBase: never.URL})
	if got, err := ad.Health(cancelled); got["ok"] != false || !buserr.HasCode(err, "network") {
		t.Fatalf("cancelled health request attempted to contact provider: %+v (%v)", got, err)
	}
}
