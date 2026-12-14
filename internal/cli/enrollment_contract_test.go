package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/enroll"
)

func enrollmentCLI(t *testing.T) adminFixture {
	t.Helper()
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	f.Env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	cfg := fmt.Sprintf(`{"agent":"reviewer","root":%q,"routes":["local"],"registry":{"approvers":["reviewer"]}}`, f.Root)
	if err := os.WriteFile(f.Env["AGENT_BUS_CONFIG"], []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCLIEnrollmentAutomaticApprovalControls(t *testing.T) {
	f := enrollmentCLI(t)
	type state struct {
		Paused bool `json:"paused"`
	}
	if adminJSON[state](t, f, "enroll", "auto-status").Paused {
		t.Fatal("fresh auto-approval state should be unpaused")
	}
	if !adminJSON[state](t, f, "enroll", "auto", "--pause").Paused ||
		!adminJSON[state](t, f, "enroll", "auto-status").Paused {
		t.Fatal("auto-approval pause did not persist")
	}
	if adminJSON[state](t, f, "enroll", "auto", "--resume").Paused ||
		adminJSON[state](t, f, "enroll", "auto-status").Paused {
		t.Fatal("auto-approval resume did not persist")
	}

	type standingRule struct {
		Agent      string                `json:"agent"`
		Identity   []enroll.AuthIdentity `json:"identity"`
		Adapters   []string              `json:"adapters"`
		Expires    string                `json:"expires"`
		MaxPerDay  int                   `json:"max_per_day"`
		MaxAgeSecs int                   `json:"max_age_s"`
	}
	create := func(opts ...string) (int, string, string) {
		return runCLITest(t, f.Root, f.Env, "", append([]string{"enroll", "auto-rule-template"}, opts...)...)
	}
	code, raw, stderr := create("guest-worker", "--identity", "slack:fixture-id", "--identity", "github:fixture-user",
		"--adapters", "local", "--expires", "30d")
	var got standingRule
	if err := json.Unmarshal([]byte(raw), &got); err != nil || code != ExitOK || stderr != "" ||
		got.Agent != "guest-worker" || got.MaxPerDay <= 0 || got.MaxAgeSecs <= 0 ||
		!slices.Equal(got.Adapters, []string{"local"}) || !slices.Equal(got.Identity, []enroll.AuthIdentity{
		{Source: "slack", ID: "fixture-id"}, {Source: "github", ID: "fixture-user"},
	}) {
		t.Fatalf("invalid standing-rule template: code=%d error=%v stderr=%q", code, err, stderr)
	}
	expires, err := time.Parse("2006-01-02", got.Expires)
	if err != nil || time.Until(expires) < 28*24*time.Hour || time.Until(expires) > 31*24*time.Hour {
		t.Fatalf("expected expiration about 30 days out, got %q", got.Expires)
	}
	for _, args := range [][]string{
		{}, {"guest-worker"}, {"guest-worker", "--identity", "slack:*", "--adapters", "local"},
		{"guest-worker", "--identity", "slack:fixture-id"},
		{"guest-worker", "--identity", "slack:fixture-id", "--adapters", "local", "--expires", "never"},
	} {
		if code, out, errText := create(args...); code == ExitOK || out != "" || errText == "" {
			t.Fatalf("invalid standing-rule args %v accepted: code=%d out=%q err=%q", args, code, out, errText)
		}
	}
}

func TestCLIEnrollmentInputValidationDoesNotWriteApproval(t *testing.T) {
	f := enrollmentCLI(t)
	output := filepath.Join(f.Root, "fixture-grant.out")
	cases := []struct {
		args, expected []string
		input          string
	}{
		{args: []string{"approve", "--auto", "word"}, expected: []string{"never takes words"}},
		{args: []string{"approve", "--auto"}, expected: []string{"--authenticated-as"}},
		{args: []string{"approve", "--auto", "--in", "-", "--authenticated-as", "slack:fixture-id", "--out", "-"}, expected: []string{"drop --out -"}},
		{args: []string{"approve", "--auto", "--in", "-", "--authenticated-as", "slack:*"}, expected: []string{"authenticated identity"}},
		{args: []string{"approve", "--auto", "--in", "-", "--authenticated-as", "slack:fixture-id", "--max-bytes", "-1"}, expected: []string{"positive integer"}},
		{args: []string{"request", "--out", "-"}, expected: []string{"cannot be combined with --json"}},
		{args: []string{"accept", "--in", "-", "--timeout", "negative"}, expected: []string{"non-negative integer"}, input: "malformed fixture data"},
		{args: []string{"accept", "--in", "-"}, expected: []string{"blob_too_large", "paste only the enrollment line"}, input: strings.Repeat("x", enroll.MaxInputBytes+1)},
		{args: []string{"approve", "--in", "-", "--out", output}, expected: []string{"blob"}, input: "unrecognized fixture data"},
		{args: []string{"auto", "--pause", "--resume"}, expected: []string{"--pause | --resume"}},
		{args: []string{"auto-release"}, expected: []string{"usage: enroll auto-release"}},
		{args: []string{"revoke"}, expected: []string{"usage: enroll revoke"}},
		{args: []string{"exec"}, expected: []string{"usage: enroll exec"}},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			args := append([]string{"enroll"}, tc.args...)
			args = append(args, "--json")
			code, stdout, stderr := runCLITest(t, f.Root, f.Env, tc.input, args...)
			if code == ExitOK || stdout != "" {
				t.Fatalf("unexpected successful enrollment operation: %v, code=%d", args, code)
			}
			for _, want := range tc.expected {
				if !strings.Contains(stderr, want) {
					t.Fatalf("wrong enrollment error: want %q in %q", want, stderr)
				}
			}
		})
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("rejected operation produced an approval file: %v", err)
	}
}
