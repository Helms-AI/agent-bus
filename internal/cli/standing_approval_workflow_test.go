package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCLIStandingApprovalScopesGrantAndPersistsHold(t *testing.T) {
	owner := enrollmentCLI(t)
	guest := adminFixture{Root: owner.Root, Env: maps.Clone(owner.Env)}
	home := t.TempDir()
	guest.Env["HOME"] = home
	guest.Env["XDG_CONFIG_HOME"] = filepath.Join(home, "config")
	guest.Env["AGENT_BUS_CONFIG"] = filepath.Join(home, "config.json")
	guest.Env["AGENT_BUS_AGENT"] = "auto-guest"
	guest.Env["AGENT_BUS_SESSION_ID"] = "auto-guest-session"
	guestConfig := fmt.Sprintf(`{"agent":"auto-guest","root":%q,"routes":["local"]}`, owner.Root)
	if err := os.WriteFile(guest.Env["AGENT_BUS_CONFIG"], []byte(guestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	key := adminJSON[struct {
		Approver  string `json:"approver"`
		PublicKey string `json:"public_key"`
	}](t, owner, "enroll", "key")
	request, approval := filepath.Join(home, "request.txt"), filepath.Join(home, "auto-approval.txt")
	summary := adminJSON[struct {
		Agent string `json:"agent"`
	}](t, guest, "enroll", "request", "--to", key.Approver, "--approver-key", key.PublicKey, "--adapters", "local", "--out", request)
	if summary.Agent == "" {
		t.Fatal("request omitted the guest ID")
	}

	expires := time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02")
	ownerConfig := fmt.Sprintf(`{
	  "agent":"reviewer","root":%q,"routes":["local"],
	  "registry":{"approvers":["reviewer",%q],"auto_approve":[{
	    "agent":%q,"identity":{"source":"jira","id":"fixture-reviewer"},
	    "adapters":["local"],"role":"worker","ticket_pattern":"^PROJ-[0-9]+$","max_per_day":1,"expires":%q
	  }]}
	}`, owner.Root, key.Approver, summary.Agent, expires)
	if err := os.WriteFile(owner.Env["AGENT_BUS_CONFIG"], []byte(ownerConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	type receipt struct {
		OK              bool   `json:"ok"`
		AuthenticatedAs string `json:"authenticated_as"`
		Fingerprint     string `json:"fingerprint"`
	}
	run := func(identity, where string) (int, string, string) {
		t.Helper()
		return runCLITest(t, owner.Root, owner.Env, "", "enroll", "approve", "--auto", "--in", request,
			"--authenticated-as", identity, "--where", where, "--posted-at", time.Now().UTC().Format(time.RFC3339),
			"--max-bytes", "8192", "--out", approval, "--json")
	}
	for _, invalid := range []struct {
		person, place, code string
	}{
		{"jira:wrong-reviewer", "PROJ-90", "identity_mismatch"},
		{"jira:fixture-reviewer", "untrusted-channel", "where_not_allowed"},
	} {
		code, out, errText := run(invalid.person, invalid.place)
		if code == ExitOK || out != "" || !strings.Contains(errText, invalid.code) {
			t.Fatalf("standing approval accepted a different identity or channel: %d %q", code, errText)
		}
	}
	if _, err := os.Stat(approval); !os.IsNotExist(err) {
		t.Fatalf("denied approval produced an output file: %v", err)
	}
	code, out, _ := run("jira:fixture-reviewer", "PROJ-90")
	var result receipt
	if err := json.Unmarshal([]byte(out), &result); code != ExitOK || err != nil ||
		!result.OK || result.AuthenticatedAs != "jira:fixture-reviewer" || result.Fingerprint == "" {
		t.Fatalf("standing approval did not acknowledge the exact verified identity: %d, %v, %+v", code, err, result)
	}
	if file, err := os.Stat(approval); err != nil || file.Size() == 0 || file.Mode().Perm() != 0o600 {
		t.Fatalf("standing approval did not write a private grant file: %v", err)
	}
	type hold struct {
		Released json.RawMessage `json:"released"`
	}
	if released := adminJSON[hold](t, owner, "enroll", "auto-release", summary.Agent); len(released.Released) == 0 || string(released.Released) == "null" {
		t.Fatal("automatic approval did not persist a releasable hold")
	}
	if code, out, errorText := run("jira:fixture-reviewer", "PROJ-90"); code == ExitOK || out != "" || !strings.Contains(errorText, "already_granted") {
		t.Fatalf("released hold allowed replay of an approved request: %d %q", code, errorText)
	}
	adminJSON[json.RawMessage](t, guest, "enroll", "request", "--replace", "--to", key.Approver, "--approver-key", key.PublicKey,
		"--adapters", "local", "--out", request)
	if code, out, errorText := run("jira:fixture-reviewer", "PROJ-90"); code == ExitOK || out != "" || !strings.Contains(errorText, "rate_limited") {
		t.Fatalf("released hold incorrectly reset the standing quota: %d %q", code, errorText)
	}
}

func TestCLIEnrollmentExecPreservesLiteralArgumentsAndExitCode(t *testing.T) {
	f := enrollmentCLI(t)
	for _, tc := range []struct {
		command string
		args    []string
		code    int
		text    string
	}{
		{"/usr/bin/printf", []string{"%s", "--literal"}, ExitOK, "--literal"},
		{"/usr/bin/false", nil, 1, ""},
	} {
		args := append([]string{"enroll", "exec", "--", tc.command}, tc.args...)
		code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", args...)
		if code != tc.code || stdout != tc.text || stderr != "" {
			t.Fatalf("exec changed child arguments or result: command=%s code=%d stdout=%q stderr=%q", tc.command, code, stdout, stderr)
		}
	}
	missing := filepath.Join(f.Root, "no-fixture-executable")
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "enroll", "exec", "--json", "--", missing)
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "exec_failed") {
		t.Fatalf("missing child did not report exec failure: %d %q %q", code, stdout, stderr)
	}
}
