package mcp

import (
	"encoding/json"
	"testing"
)

type claimedRecord struct {
	ID    string `json:"id"`
	Lease string `json:"lease"`
	State string `json:"state"`
	Issue string `json:"issue"`
}

func TestMCPRecordQueueMissingAndFilteredResults(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	tools := workflowTool{t: t, server: NewServer(ServerOptions{CWD: cwd, Env: env}), env: env}
	for _, action := range []string{"show", "done", "skip", "fail"} {
		tools.rejected("records", map[string]any{"action": action}, "requires id")
	}
	tools.rejected("records", map[string]any{"action": "show", "id": "unknown"}, "record not found")
	if text := tools.success("records", map[string]any{"action": "next"}); text != `{"record":null}` {
		t.Fatalf("empty queue result = %s", text)
	}
	if text := tools.success("records", map[string]any{"action": "claim"}); text != "[]" {
		t.Fatalf("empty batch result = %s", text)
	}
	for range 2 {
		tools.success("send", map[string]any{
			"to": "agent-beta", "marker": "HANDOFF", "subject": "PROJ-32 review", "body": "Review the fixture.",
			"record": true,
		})
	}
	if text := tools.success("records", map[string]any{"action": "list", "issue": "PROJ-33"}); text != "[]" {
		t.Fatalf("nonmatching ticket returned records: %s", text)
	}
	var listed []claimedRecord
	text := tools.success("records", map[string]any{"action": "list", "issue": "proj-32", "limit": 1})
	if err := json.Unmarshal([]byte(text), &listed); err != nil || len(listed) != 1 || listed[0].State != "pending" {
		t.Fatalf("case-insensitive ticket limit returned %s, %v", text, err)
	}
	text = tools.success("records", map[string]any{"action": "claim"})
	var claimed []claimedRecord
	if err := json.Unmarshal([]byte(text), &claimed); err != nil || len(claimed) != 1 || claimed[0].Lease == "" {
		t.Fatalf("default claim must claim one record: %s (%v)", text, err)
	}
	record := claimed[0]
	for _, action := range []string{"fail", "skip"} {
		tools.rejected("records", map[string]any{"action": action, "id": record.ID, "lease": "stale"}, "lease mismatch")
	}
	text = tools.success("records", map[string]any{"action": "done", "id": record.ID, "lease": record.Lease, "issue": "PROJ-32"})
	var done claimedRecord
	if err := json.Unmarshal([]byte(text), &done); err != nil || done.State != "done" || done.ID != record.ID || done.Issue != "PROJ-32" {
		t.Fatalf("record completion did not persist its issue: %s (%v)", text, err)
	}
}
