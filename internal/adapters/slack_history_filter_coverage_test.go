package adapters

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

type slackHistoryRowFixture struct {
	TS   string `json:"ts"`
	User string `json:"user"`
	Text string `json:"text"`
}

func TestSlackHistoryPreservesWireThreadsAndRejectsUnmappedHumanRows(t *testing.T) {
	const first = "1700000001.000100"
	const second = "1700000002.000200"
	const third = "1700000003.000300"
	post, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "sender", To: "reader", Marker: "PROGRESS", Thread: "wire-thread", Subject: "Review status",
	})
	if err != nil {
		t.Fatal(err)
	}
	var docs []json.RawMessage
	for _, row := range []slackHistoryRowFixture{
		{third, "UNKNOWN", "STATUS unmapped foreign post"},
		{third, "U1234567", " "},
		{third, "U1234567", "@reader"},
		{third, "U1234567", "@other STATUS explicit recipient"},
		{second, "U1234567", envelope.ToText(post)},
		{first, "U1234567", "STATUS configured recipient"},
		{"not-a-cursor", "U1234567", "STATUS bad cursor"},
		{third, "U1234567", ""},
	} {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, raw)
	}
	docs = append(docs, json.RawMessage("false"))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conversations.history" || r.URL.Query().Get("channel") != "C12345" {
			t.Errorf("unexpected Slack history request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		if cursor := r.URL.Query().Get("oldest"); cursor != "" && cursor != first {
			t.Errorf("unexpected Slack cursor forwarded: %q", cursor)
		}
		_ = json.NewEncoder(w).Encode(struct {
			OK       bool              `json:"ok"`
			Messages []json.RawMessage `json:"messages"`
		}{true, docs})
	}))
	t.Cleanup(api.Close)
	ad := NewSlackAdapter(SlackOptions{
		Agent: "reader", Channel: "C12345", HumanTo: "default-reviewer", APIBase: api.URL,
		Env: map[string]string{SlackEnvBot: "fixture"}, Users: map[string]string{"operator": "U1234567"},
	})
	t.Cleanup(func() { _ = ad.Close() })
	rows, err := ad.History(t.Context(), HistoryFilter{})
	if err != nil || len(rows) != 3 {
		t.Fatalf("invalid Slack rows entered history: %+v (%v)", rows, err)
	}
	if rows[0].Cursor != first || rows[0].Kind != "person" || rows[0].Envelope.To != "default-reviewer" ||
		rows[1].Cursor != second || rows[1].Kind != "agent" || rows[1].Envelope.ID != post.ID ||
		rows[2].Cursor != third || rows[2].Kind != "person" || rows[2].Envelope.To != "other" {
		t.Fatalf("wire ownership or explicit/configured human recipient was lost: %+v", rows)
	}
	rows, err = ad.History(t.Context(), HistoryFilter{Since: first, Thread: post.Thread})
	if err != nil || len(rows) != 1 || rows[0].Envelope.ID != post.ID {
		t.Fatalf("thread selection crossed human or unrelated records: %+v (%v)", rows, err)
	}
}
