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
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestSlackEnrollmentValidatesLegacyGrantMappings(t *testing.T) {
	ad := NewSlackAdapter(SlackOptions{Agent: "reader", MaxSize: 500})
	if ad.Name() != "slack" || ad.Principal() != "reader" ||
		ad.Capabilities().MaxSize != 500 || ad.Capabilities().Wake {
		t.Fatalf("unexpected Slack transport descriptor: %s %s %+v", ad.Name(), ad.Principal(), ad.Capabilities())
	}
	for _, tc := range []struct {
		payload string
		valid   bool
	}{
		{`{"channel":"review","users":{"reader":"U1234567"},"display_names":{"reader":"Reviewer"}}`, true},
		{`{"channel":"#" }`, false},
		{`{"channel":123}`, false},
		{`{"users":true}`, false},
		{`{"users":{"missing name":"U1234567"}}`, false},
		{`{"users":{"reader":"not-a-slack-id"}}`, false},
		{`{"display_names":{"reader":123}}`, false},
		{`{"display_names":{"reader":"` + strings.Repeat("x", 81) + `"}}`, false},
	} {
		// Decode the legacy JSON grant into the repository's existing config
		// envelope. OnEnroll validates its channel, map types, and entries.
		var holder IssueResult
		if err := json.Unmarshal([]byte(`{"config":`+tc.payload+`}`), &holder); err != nil {
			t.Fatal(err)
		}
		got, err := ad.OnEnroll("reader", holder.Config)
		if !tc.valid {
			if !buserr.HasCode(err, "grant_malformed") {
				t.Errorf("malformed Slack mapping %s error = %v", tc.payload, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		users, usersOK := got["users"].(map[string]string)
		names, namesOK := got["display_names"].(map[string]string)
		if got["channel"] != "review" || !usersOK || users["reader"] != "U1234567" || !namesOK || names["reader"] != "Reviewer" {
			t.Fatalf("valid mappings were not preserved: %+v", got)
		}
	}

	guidance, err := ad.Revoke("reader")
	if err != nil || len(guidance.Rotate) != 1 || guidance.Rotate[0] != SlackEnvBot ||
		len(guidance.Notes) != 1 || !strings.Contains(guidance.Notes[0], "reader") {
		t.Fatalf("shared Slack revocation guidance = %+v (%v)", guidance, err)
	}
	if got := EscapeSlackText("A & <B>"); got != "A &amp; &lt;B&gt;" {
		t.Fatalf("escaped Slack text = %q", got)
	}
}

func TestSlackPollingResumesAfterRetryAndKeepsCursor(t *testing.T) {
	const firstCursor = "1700000000.000100"
	const secondCursor = "1700000001.000200"
	var polls atomic.Int64
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.list":
			_, _ = io.WriteString(w, `{"ok":true,"channels":[{"id":"C12345","name":"review"}]}`)
		case "/conversations.history":
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				if r.URL.Query().Get("oldest") != "" {
					t.Error("failed poll advanced the cursor")
				}
				_, _ = io.WriteString(w, `{"ok":true,"messages":[{"ts":"`+firstCursor+`","text":"STATUS first","user":"U1234567"}]}`)
			default:
				if r.URL.Query().Get("oldest") != firstCursor {
					t.Errorf("resume cursor = %q, want %q", r.URL.Query().Get("oldest"), firstCursor)
				}
				_, _ = io.WriteString(w, `{"ok":true,"messages":[{"ts":"`+secondCursor+`","text":"STATUS second","user":"U1234567"},{"ts":"`+firstCursor+`","text":"STATUS first","user":"U1234567"}]}`)
			}
		default:
			t.Errorf("unexpected Slack operation %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(broker.Close)
	ad := NewSlackAdapter(SlackOptions{Agent: "reader", Channel: "review", APIBase: broker.URL,
		Env: map[string]string{SlackEnvBot: "fixture"}, Users: map[string]string{"operator": "U1234567"}})
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	delivered := make(chan InboundMessage, 4)
	stop, err := ad.Subscribe(ctx, HistoryFilter{}, func(row InboundMessage) { delivered <- row })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, want := range []string{firstCursor, secondCursor} {
		select {
		case row := <-delivered:
			if row.Cursor != want || row.Envelope.From != "operator" || row.Kind != "person" {
				t.Fatalf("unexpected Slack poll row: %+v, want cursor %s", row, want)
			}
		case <-ctx.Done():
			t.Fatalf("missing Slack poll row %s, made %d requests", want, polls.Load())
		}
	}
	stop()
	stop()
	if polls.Load() != 3 {
		t.Fatalf("unexpected number of polls: %d", polls.Load())
	}
}
