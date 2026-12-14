package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIOperatorIdentityUsesExplicitEmailConsent(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	gitFile := filepath.Join(f.Root, "gitconfig")
	const email = "operator-fixture@example.test"
	const name = "Workshop Operator"
	if err := os.WriteFile(gitFile, []byte("[user]\n\tname = "+name+"\n\temail = "+email+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.Env["GIT_CONFIG_GLOBAL"] = gitFile
	f.Env["GIT_CONFIG_NOSYSTEM"] = "1"

	type operator struct {
		Handle, Name, Email, Source string
	}
	type saveResult struct {
		Configured bool     `json:"configured"`
		Cleared    bool     `json:"cleared"`
		Operator   operator `json:"operator"`
	}
	check := func(info saveResult, address string) {
		t.Helper()
		if !info.Configured || info.Operator.Name != name || info.Operator.Email != address || info.Operator.Handle == "" {
			t.Fatalf("unexpected saved operator state: %+v", info)
		}
	}

	check(adminJSON[saveResult](t, f, "identity", "set-operator", "--from-git"), "")
	check(adminJSON[saveResult](t, f, "identity", "set-operator", "--from-git", "--share-email"), email)
	check(adminJSON[saveResult](t, f, "identity", "set-operator", "--operator-name", name, "--operator-handle", "operator",
		"--operator-email", email, "--clear-email"), "")

	code, output, prompts := runCLITest(t, f.Root, f.Env, "\nchosen-alias\nno\n", "identity", "set-operator", "--json")
	if code != ExitOK || !strings.Contains(prompts, "Operator display name") || !strings.Contains(prompts, "Share your git email") {
		t.Fatalf("interactive identity did not ask for consent: %d %q", code, prompts)
	}
	var result saveResult
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Operator.Handle != "chosen-alias" {
		t.Fatalf("interactive identity lost the chosen handle: %+v (%v)", result, err)
	}
	check(result, "")

	if result := adminJSON[saveResult](t, f, "identity", "set-operator", "--clear"); !result.Cleared || result.Configured {
		t.Fatalf("clear did not remove configured identity: %+v", result)
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "identity", "set-operator", "--non-interactive", "--name", name, "--handle", "INVALID!", "--json"); code == ExitOK || stdout != "" || !strings.Contains(stderr, "handle") {
		t.Fatalf("invalid handle not rejected by noninteractive command: %d %q %q", code, stdout, stderr)
	}
}

func TestCLIRenameAndPresenceKeepSessionAndMailbox(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	type session struct {
		Address, Alias, Mailbox, Session, Presence string
		ViewingRoom                                string            `json:"viewing_room"`
		Metadata                                   map[string]string `json:"metadata"`
	}
	start := adminJSON[session](t, f, "identity", "ensure", "--meta", "role=reviewer")
	if start.Address == "" || start.Session == "" || start.Metadata["role"] != "reviewer" {
		t.Fatalf("initial registration lost session metadata: %+v", start)
	}
	changed := adminJSON[session](t, f, "identity", "rename", "review-alias")
	if changed.Alias != "review-alias" || changed.Session != start.Session || changed.Mailbox != start.Mailbox {
		t.Fatalf("rename changed the bound session or mailbox: before=%+v after=%+v", start, changed)
	}
	found := adminJSON[session](t, f, "identity", "lookup", "--name", changed.Alias)
	if found.Address != start.Address {
		t.Fatalf("lookup by new alias returned wrong address: %+v", found)
	}
	observing := adminJSON[session](t, f, "identity", "presence", "--presence", "viewing", "--viewing-room", "release-room")
	if observing.Presence != "viewing" || observing.ViewingRoom != "release-room" {
		t.Fatalf("presence did not record the selected room: %+v", observing)
	}
	active := adminJSON[session](t, f, "identity", "presence", "--clear-viewing")
	if active.Presence != "active" || active.ViewingRoom != "" || active.Session != start.Session {
		t.Fatalf("clearing viewing did not restore the same active session: %+v", active)
	}
	cleared := adminJSON[session](t, f, "identity", "clear-meta")
	if len(cleared.Metadata) != 0 || cleared.Session != start.Session {
		t.Fatalf("clearing metadata changed the session or retained metadata: %+v", cleared)
	}
	for _, args := range [][]string{{"identity"}, {"identity", "rename"}, {"identity", "join"}, {"identity", "presence"},
		{"identity", "lookup"}, {"identity", "lookup", "missing-alias"}, {"identity", "export-binding"}, {"identity", "unknown"}} {
		code, out, errText := runCLITest(t, f.Root, f.Env, "", args...)
		if code == ExitOK || out != "" || errText == "" {
			t.Fatalf("invalid identity invocation %v was not rejected: %d %q %q", args, code, out, errText)
		}
	}
}
