package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCLIOfflineEnrollmentBindsApprovedFixtureRequest(t *testing.T) {
	approver := enrollmentCLI(t)
	requester := adminFixture{Root: approver.Root, Env: maps.Clone(approver.Env)}
	home := t.TempDir()
	requester.Env["HOME"] = home
	requester.Env["XDG_CONFIG_HOME"] = filepath.Join(home, "config")
	requester.Env["AGENT_BUS_CONFIG"] = filepath.Join(home, "config.json")
	requester.Env["AGENT_BUS_AGENT"] = "fixture-worker"
	requester.Env["AGENT_BUS_SESSION_ID"] = "fixture-worker-session"
	doc := fmt.Sprintf(`{"agent":"fixture-worker","root":%q,"routes":["local"]}`, approver.Root)
	if err := os.WriteFile(requester.Env["AGENT_BUS_CONFIG"], []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	type signingKey struct {
		Owner       string `json:"approver"`
		PublicKey   string `json:"public_key"`
		Fingerprint string `json:"fingerprint"`
	}
	key := adminJSON[signingKey](t, approver, "enroll", "key")
	if key.Owner == "" || len(key.PublicKey) != 64 || key.Fingerprint == "" {
		t.Fatalf("approval key metadata incomplete: owner present=%t key length=%d fingerprint present=%t", key.Owner != "", len(key.PublicKey), key.Fingerprint != "")
	}
	request, grant := filepath.Join(home, "request.txt"), filepath.Join(home, "approval.txt")
	type requestSummary struct {
		Agent string `json:"agent"`
		Words string `json:"words"`
	}
	out := adminJSON[requestSummary](t, requester, "enroll", "request", "--to", key.Owner, "--adapters", "local",
		"--approver-key", key.PublicKey, "--out", request)
	if out.Agent == "" || len(strings.Split(out.Words, "-")) < 2 {
		t.Fatalf("invalid enrollment request metadata: agent=%q", out.Agent)
	}
	raw, err := os.ReadFile(request)
	if err != nil || len(raw) == 0 {
		t.Fatalf("fixture request not written: %v", err)
	}
	probe, stdout, stderr := runCLITest(t, approver.Root, approver.Env, string(raw), "enroll", "approve", "--in", "-", "--out", grant, "--json")
	if probe == ExitOK || stdout != "" || !strings.Contains(stderr, "confirm_fingerprint") || !strings.Contains(stderr, out.Words) {
		t.Fatal("pasted request did not require explicit fingerprint confirmation")
	}
	if _, err := os.Stat(grant); !os.IsNotExist(err) {
		t.Fatalf("inspection created an approval file: %v", err)
	}
	approve := append([]string{"enroll", "approve"}, strings.Split(out.Words, "-")...)
	approve = append(approve, "--in", "-", "--out", grant, "--adapters", "local")
	code, approved, stderr := runCLITest(t, approver.Root, approver.Env, string(raw), append(approve, "--json")...)
	if code != ExitOK || stderr != "" || !json.Valid([]byte(approved)) {
		t.Fatalf("approval failed: exit=%d", code)
	}
	for _, path := range []string{request, grant} {
		info, err := os.Stat(path)
		if err != nil || info.Size() == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected a private handoff file %s: %v", filepath.Base(path), err)
		}
	}
	type acceptance struct {
		OK       bool     `json:"ok"`
		Agent    string   `json:"agent"`
		Approver string   `json:"approver"`
		Adapters []string `json:"adapters"`
	}
	accepted := adminJSON[acceptance](t, requester, "enroll", "accept", "--in", grant, "--approver-key", key.PublicKey)
	if !accepted.OK || accepted.Agent != out.Agent || accepted.Approver != key.Owner || !slices.Equal(accepted.Adapters, []string{"local"}) {
		t.Fatalf("acceptance lost the verified fixture binding: %+v", accepted)
	}

	if code, _, errText := runCLITest(t, requester.Root, requester.Env, "", "enroll", "revoke", "reviewer", "--json"); code == ExitOK || !strings.Contains(errText, "not_approver") && !strings.Contains(errText, "no_approvers") {
		t.Fatalf("enrollment granted the requester approver access: %d", code)
	}
}
