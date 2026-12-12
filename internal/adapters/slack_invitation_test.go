package adapters

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

const (
	invitationText = "Join the room.\nReview this invitation separately."
	openedDM       = `{"ok":true,"channel":{"id":"D1000001"}}`
	confirmedDM    = `{"ok":true,"channel":"D1000001","ts":"1700000000.123456"}`
)

type slackOpenDMRequest struct {
	Users string `json:"users"`
}

type slackPostDMRequest struct {
	Channel     string `json:"channel"`
	Text        string `json:"text"`
	Parse       string `json:"parse"`
	Markdown    *bool  `json:"mrkdwn"`
	UnfurlLinks *bool  `json:"unfurl_links"`
	UnfurlMedia *bool  `json:"unfurl_media"`
}

type slackDMResponse struct {
	status int
	body   string
}

func mockSlackInvitation(t *testing.T, responses ...slackDMResponse) *SlackInvitations {
	t.Helper()
	var requests atomic.Int32
	const credential = "invitation-test-only"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		if i >= len(responses) {
			t.Error("unexpected retry, redirect or fallback")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+credential || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || r.URL.RawQuery != "" {
			t.Error("expected authenticated JSON POST with no query string")
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if i == 0 {
			var open slackOpenDMRequest
			if r.URL.Path != "/conversations.open" || dec.Decode(&open) != nil || open.Users != "U1000001" {
				t.Error("expected a direct conversation for exactly the selected member")
			}
		} else {
			var post slackPostDMRequest
			if r.URL.Path != "/chat.postMessage" || dec.Decode(&post) != nil || post.Channel != "D1000001" || post.Text != invitationText || post.Parse != "none" {
				t.Error("expected the reviewed message in the selected DM")
			}
			for _, flag := range []*bool{post.Markdown, post.UnfurlLinks, post.UnfurlMedia} {
				if flag == nil || *flag {
					t.Error("markdown and previews must be explicitly disabled")
				}
			}
		}
		if dec.Decode(new(json.RawMessage)) != io.EOF {
			t.Error("expected exactly one JSON document")
		}
		step := responses[i]
		if step.status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/unexpected")
		}
		if step.status != 0 {
			w.WriteHeader(step.status)
		}
		_, _ = fmt.Fprint(w, step.body)
	}))
	t.Cleanup(func() {
		server.Close()
		if n := int(requests.Load()); n != len(responses) {
			t.Errorf("got %d requests, expected %d", n, len(responses))
		}
	})
	carrier := NewSlackInvitations(map[string]string{SlackEnvBot: credential})
	carrier.adapter.apiBase = server.URL
	return carrier
}

func TestSlackInvitationDirectOnly(t *testing.T) {
	carrier := mockSlackInvitation(t, slackDMResponse{body: openedDM}, slackDMResponse{body: confirmedDM})
	got, err := carrier.Deliver(t.Context(), invitation.Message{Recipient: "U1000001", Text: invitationText})
	if err != nil || got.ID != "1700000000.123456" {
		t.Fatalf("expected confirmed DM, got %+v, %v", got, err)
	}
}

func TestSlackInvitationRejectsNonMembersBeforeNetwork(t *testing.T) {
	carrier := mockSlackInvitation(t)
	for _, target := range []string{"", "#room", "@name", "USLACKBOT", "C1000001", "G1000001", "D1000001", "U1000001,U1000002", "U1000001\n"} {
		got, err := carrier.Deliver(t.Context(), invitation.Message{Recipient: target, Text: invitationText})
		if !buserr.HasCode(err, "usage") || got != (invitation.Receipt{}) {
			t.Errorf("unexpected result for %q: %+v, %v", target, got, err)
		}
	}
}

func TestSlackInvitationNoFallbackOrReplay(t *testing.T) {
	for _, tc := range []struct {
		label     string
		code      string
		responses []slackDMResponse
	}{
		{"public channel", "bad_response", []slackDMResponse{{body: `{"ok":true,"channel":{"id":"C1000001"}}`}}},
		{"group DM", "bad_response", []slackDMResponse{{body: `{"ok":true,"channel":{"id":"G1000001"}}`}}},
		{"missing channel", "bad_response", []slackDMResponse{{body: `{"ok":true}`}}},
		{"denied", "bad_response", []slackDMResponse{{body: `{"ok":false,"error":"missing_scope"}`}}},
		{"wrong DM", "bad_response", []slackDMResponse{{body: openedDM}, {body: `{"ok":true,"channel":"D2000001","ts":"1700000000.123456"}`}}},
		{"missing timestamp", "bad_response", []slackDMResponse{{body: openedDM}, {body: `{"ok":true,"channel":"D1000001"}`}}},
		{"invalid timestamp", "bad_response", []slackDMResponse{{body: openedDM}, {body: `{"ok":true,"channel":"D1000001","ts":"bad"}`}}},
		{"truncated", "bad_response", []slackDMResponse{{body: openedDM}, {body: `{"ok":true,`}}},
		{"rate limited", "rate_limit", []slackDMResponse{{body: openedDM}, {status: http.StatusTooManyRequests}}},
		{"unavailable", "bad_response", []slackDMResponse{{body: openedDM}, {status: http.StatusServiceUnavailable, body: confirmedDM}}},
		{"redirect", "bad_response", []slackDMResponse{{body: openedDM}, {status: http.StatusTemporaryRedirect, body: confirmedDM}}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			carrier := mockSlackInvitation(t, tc.responses...)
			got, err := carrier.Deliver(t.Context(), invitation.Message{Recipient: "U1000001", Text: invitationText})
			if !buserr.HasCode(err, tc.code) || got != (invitation.Receipt{}) {
				t.Fatalf("expected no receipt and %s, got %+v, %v", tc.code, got, err)
			}
		})
	}
}
