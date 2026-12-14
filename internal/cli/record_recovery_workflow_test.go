package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

type cliRecordState struct {
	ID, Lease, State, Ref, Issue string
	Skipped                      bool   `json:"skipped"`
	LastError                    string `json:"last_error"`
}

func TestCLIRecordClaimLeaseAndRecovery(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	for _, command := range []string{"get", "done", "fail", "skip", "invalid"} {
		code, out, errText := runCLITest(t, f.Root, f.Env, "", "records", command)
		if code != ExitUsage || out != "" || errText == "" {
			t.Fatalf("invalid records command not rejected: %v %d %q %q", command, code, out, errText)
		}
	}
	type nextRecord struct {
		Record *cliRecordState `json:"record"`
	}
	empty := adminJSON[nextRecord](t, f, "records", "next")
	if empty.Record != nil {
		t.Fatal("fresh record queue had an active request")
	}
	for _, subject := range []string{"PROJ-44 ready", "PROJ-45 ready"} {
		adminJSON[cliSendSummary](t, f, "send", "reader", "HANDOFF", subject, "Handling fixture", "--record")
	}
	pending := adminJSON[[]cliRecordState](t, f, "records", "list", "--status", "pending")
	if len(pending) != 2 {
		t.Fatalf("expected both queued records before claim: %+v", pending)
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "records", "claim", "--limit", "0"); code != ExitUsage ||
		stdout != "" || !strings.Contains(stderr, "positive integer") {
		t.Fatalf("invalid claim limit accepted: %d %q %q", code, stdout, stderr)
	}
	claimed := adminJSON[[]cliRecordState](t, f, "records", "claim", "--limit", "2")
	if len(claimed) != 2 || claimed[0].Lease == "" || claimed[1].Lease == "" || claimed[0].ID == claimed[1].ID {
		t.Fatalf("expected distinct leased claims: %+v", claimed)
	}
	first, second := claimed[0], claimed[1]
	got := adminJSON[cliRecordState](t, f, "records", "show", first.ID)
	if got.ID != first.ID || got.State != "claimed" || got.Lease != first.Lease {
		t.Fatalf("reading the claim changed its lease or state: %+v", got)
	}
	for _, action := range []string{"done", "fail", "skip"} {
		code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "records", action, first.ID, "--lease", "expired")
		if code == ExitOK || stdout != "" || !strings.Contains(stderr, "lease mismatch") {
			t.Fatalf("stale lease retained write permission for %s: %d %q %q", action, code, stdout, stderr)
		}
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "records", "done", second.ID, "--lease", second.Lease, "--meta-json", "[broken"); code != ExitUsage || stdout != "" || !strings.Contains(stderr, "valid JSON object") {
		t.Fatalf("malformed completion metadata accepted: %d %q %q", code, stdout, stderr)
	}
	const ref = "https://tracker.example.test/issue/comment"
	complete := adminJSON[cliRecordState](t, f, "records", "done", second.ID, "--lease", second.Lease,
		"--ref", ref, "--meta-json", `{"issue":"PROJ-45"}`)
	if complete.ID != second.ID || complete.State != "done" || complete.Ref != ref || complete.Issue != "PROJ-45" {
		t.Fatalf("completion lost its ref and ticket metadata: %+v", complete)
	}
	failed := adminJSON[cliRecordState](t, f, "records", "fail", first.ID, "--lease", first.Lease, "--error", "retry fixture")
	if failed.State != "pending" || failed.LastError != "retry fixture" {
		t.Fatalf("retryable failure did not return to pending: %+v", failed)
	}
	retried := adminJSON[cliRecordState](t, f, "records", "next")
	if retried.ID != first.ID || retried.Lease == first.Lease || retried.Lease == "" {
		t.Fatalf("retry did not issue a fresh lease: %+v", retried)
	}
	skipped := adminJSON[cliRecordState](t, f, "records", "skip", retried.ID, "--lease", retried.Lease, "--reason", "resolved elsewhere")
	if skipped.State != "done" || !skipped.Skipped {
		t.Fatalf("skip did not acknowledge the claimed retry: %+v", skipped)
	}
	if records := adminJSON[[]cliRecordState](t, f, "records", "list", "--state", "done"); len(records) != 2 {
		t.Fatalf("state filter did not return just the terminal results: %+v", records)
	}
	if record := adminJSON[json.RawMessage](t, f, "records", "get", "absent"); string(record) != "{}" {
		t.Fatalf("missing record should contain no metadata, got %s", record)
	}
}
