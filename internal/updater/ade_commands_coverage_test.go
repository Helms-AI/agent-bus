package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/cli"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/mcp"
	"github.com/Helms-AI/agent-bus/internal/version"
)

type adeCommandsStatus struct {
	Version   string  `json:"version"`
	Policy    string  `json:"policy"`
	Latest    string  `json:"latest_version"`
	Available bool    `json:"update_available"`
	Staged    *string `json:"staged_version"`
}

func TestADECommandsCheckAndStatus(t *testing.T) {
	const latest = "99.0.0"
	work, _, env := setupUpdaterTestEnv(t, latest)
	fixture := startMockGitHubReleases(t, latest, []byte("metadata only"))
	var out bytes.Buffer
	rt := &cli.Runtime{CWD: work, Env: env, Stdout: &out}
	run := func(command string, asJSON bool) string {
		t.Helper()
		out.Reset()
		flags := cli.ParsedFlags{Values: map[string][]string{"base-url": {fixture.server.URL}}, Bools: map[string]bool{"json": asJSON}}
		if code, err := CLIHandler(t.Context(), rt, []string{command}, flags); err != nil || code != cli.ExitOK {
			t.Fatalf("%s exit %d: %v", command, code, err)
		}
		return out.String()
	}
	if got, want := run("check", false), "current="+version.Version+" latest="+latest+" available=true policy=notify\n"; got != want {
		t.Fatalf("check: %q", got)
	}
	var check CheckResult
	if err := json.Unmarshal([]byte(run("check", true)), &check); err != nil {
		t.Fatal(err)
	}
	if !check.NotModified || !check.UpdateAvailable || check.CurrentVersion != version.Version || check.LatestVersion != latest || check.Policy != "notify" {
		t.Fatalf("cached check: %+v", check)
	}
	// Status reads the cached result and the trusted policy, even when the
	// project requests automatic updates.
	if got, want := run("status", false), "version="+version.Version+" policy=notify staged=<nil> available=true\n"; got != want {
		t.Fatalf("status: %q", got)
	}
	var status adeCommandsStatus
	if err := json.Unmarshal([]byte(run("status", true)), &status); err != nil {
		t.Fatal(err)
	}
	if status.Version != version.Version || status.Policy != "notify" || status.Latest != latest || !status.Available || status.Staged != nil {
		t.Fatalf("status JSON: %+v", status)
	}
	if got := fixture.etagRequests.Load(); got != 2 {
		t.Fatalf("expected exactly two release checks, got %d", got)
	}
}

func TestADECommandsCLIRejectsInvalidRequests(t *testing.T) {
	work, _, env := setupUpdaterTestEnv(t, "99.0.0")
	env["AGENT_BUS_NO_UPDATE"] = "1"
	fixture := startMockGitHubReleases(t, "99.0.0", []byte("never staged"))
	var out bytes.Buffer
	rt := &cli.Runtime{CWD: work, Env: env, Stdout: &out}
	for _, tc := range []struct {
		name    string
		args    []string
		profile string
		want    string
		exit    int
	}{
		{"no command", nil, "", "usage", cli.ExitUsage},
		{"unknown", []string{"other"}, "", "usage", cli.ExitUsage},
		{"bad status profile", []string{"status"}, "bad profile", "bad_config", cli.ExitError},
		{"bad check profile", []string{"check"}, "bad profile", "bad_config", 0},
		{"disabled apply", []string{"apply"}, "", "update_disabled", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := cli.ParsedFlags{Values: map[string][]string{"profile": {tc.profile}, "base-url": {fixture.server.URL}}}
			code, err := CLIHandler(t.Context(), rt, tc.args, flags)
			if !buserr.HasCode(err, tc.want) {
				t.Fatalf("expected %s, got %v", tc.want, err)
			}
			wantExit := tc.exit
			if wantExit == 0 {
				wantExit = buserr.Classify(err).CLIExit
			}
			if code != wantExit || code == cli.ExitOK || out.Len() != 0 {
				t.Fatalf("exit=%d output=%q", code, out.String())
			}
		})
	}
	if got := fixture.etagRequests.Load(); got != 0 {
		t.Fatalf("rejected commands queried releases %d times", got)
	}
}

func TestADECommandsCLIRejectsUntrustedStage(t *testing.T) {
	work, _, env := setupUpdaterTestEnv(t, "99.0.0")
	fixture := startMockGitHubReleases(t, "99.0.0", []byte("fixture only"))
	var out bytes.Buffer
	rt := &cli.Runtime{CWD: work, Env: env, Stdout: &out}
	// A release signed with the fixture's ephemeral key cannot be staged
	// using the CLI's embedded release trust policy.
	flags := cli.ParsedFlags{
		Values: map[string][]string{"base-url": {fixture.server.URL}},
		Bools:  map[string]bool{"stage-only": true, "json": true, "force": true},
	}
	code, err := CLIHandler(t.Context(), rt, []string{"apply"}, flags)
	if !buserr.HasCode(err, "update_signature") || code != buserr.Classify(err).CLIExit || out.Len() != 0 {
		t.Fatalf("exit=%d output=%q error=%v", code, out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(env["AGENT_BUS_ROOT"], "updates")); !os.IsNotExist(err) {
		t.Fatalf("unexpected staging directory: %v", err)
	}
}

func TestADECommandsMCPArgumentValidation(t *testing.T) {
	work, _, env := setupUpdaterTestEnv(t, "99.0.0")
	// The absent profile keeps even an accidentally accepted payload local.
	env["AGENT_BUS_PROFILE"] = "missing"
	for _, op := range []struct {
		name string
		call mcp.MCPToolFunc
	}{
		{"check", MCPUpdateCheck}, {"apply", MCPUpdateApply},
	} {
		t.Run(op.name, func(t *testing.T) {
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			if result, err := op.call(cancelled, work, env, nil); !errors.Is(err, context.Canceled) || result != nil {
				t.Fatalf("cancel: %v %v", result, err)
			}
			cases := []struct{ input, detail string }{
				{`{"profile":true}`, "profile must be a string"},
				{`{"force":"false"}`, "force must be a boolean"},
			}
			for _, tc := range cases {
				var args map[string]any
				if err := json.Unmarshal([]byte(tc.input), &args); err != nil {
					t.Fatal(err)
				}
				if result, err := op.call(t.Context(), work, env, args); !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), tc.detail) || result != nil {
					t.Fatalf("%s: %v %v", tc.input, result, err)
				}
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(`{"profile":"  absent  ","force":null,"stage_only":null}`), &args); err != nil {
				t.Fatal(err)
			}
			if _, err := op.call(t.Context(), work, env, args); !buserr.HasCode(err, "bad_config") || !strings.Contains(err.Error(), `"absent"`) {
				t.Fatalf("trimmed profile: %v", err)
			}
		})
	}
	for _, field := range []string{"dry_run", "stage_only"} {
		var args map[string]any
		if err := json.Unmarshal([]byte(`{"profile":null,"`+field+`":1}`), &args); err != nil {
			t.Fatal(err)
		}
		if result, err := MCPUpdateApply(t.Context(), work, env, args); !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), field+" must be a boolean") || result != nil {
			t.Fatalf("%s: %v %v", field, result, err)
		}
	}
}
