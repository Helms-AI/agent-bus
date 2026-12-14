package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestCLIGNUFlagsPreserveExplicitNegationAndLiteralArguments(t *testing.T) {
	args := []string{"send", "--peek=true", "--offline=1", "--json=YES", "--record=0", "--no-private", "--tag=one",
		"--tag", "two", "--marker", "A,,B", "--marker= C ", "--", "--literal", "="}
	positionals, flags, err := parseCLIArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(positionals, []string{"send", "--literal", "="}) ||
		!slices.Equal(flags.Strs("tag"), []string{"one", "two"}) || flags.Str("tag") != "two" ||
		!slices.Equal(flags.CSV("marker"), []string{"A", "B", "C"}) {
		t.Fatalf("literal arguments or repeated options were changed: %v %+v", positionals, flags)
	}
	for _, name := range []string{"peek", "offline", "json", "no-private"} {
		if !flags.Has(name) || !flags.Bool(name) {
			t.Fatalf("--%s was not parsed as an explicit true option", name)
		}
	}
	for _, name := range []string{"record", "private"} {
		if !flags.Has(name) || flags.Bool(name) {
			t.Fatalf("--%s lost explicit false state", name)
		}
	}
	if flags.Has("literal") || flags.Has("absent") || flags.Str("absent") != "" {
		t.Fatal("the sentinel or an absent option was interpreted as an option")
	}
}

func TestCLIManagementDispatchAndStructuredErrors(t *testing.T) {
	type invocation struct {
		command string
		path    string
		args    []string
	}
	for _, name := range []string{"setup", "service", "update"} {
		t.Run(name, func(t *testing.T) {
			var calls []invocation
			handler := func(_ context.Context, rt *Runtime, args []string, flags ParsedFlags) (int, error) {
				calls = append(calls, invocation{name, flags.Str("profile"), args})
				if len(args) == 1 && args[0] == "check" {
					rt.out("checked")
					return ExitPartial, nil
				}
				return ExitError, buserr.New("bad_config", "fixture handler rejected the request")
			}
			var stdout, stderr bytes.Buffer
			rt := Runtime{Stdout: &stdout, Stderr: &stderr}
			switch name {
			case "setup":
				rt.SetupHandler = handler
			case "service":
				rt.ServiceHandler = handler
			case "update":
				rt.UpdateHandler = handler
			}
			if code := Run(t.Context(), []string{name, "check", "--profile=sample"}, rt); code != ExitPartial ||
				stdout.String() != "checked\n" || stderr.Len() != 0 {
				t.Fatalf("dispatch did not preserve exit or output: %d %q %q", code, stdout.String(), stderr.String())
			}
			stdout.Reset()
			if code := Run(t.Context(), []string{name, "reject", "--json"}, rt); code == ExitOK || stdout.Len() != 0 {
				t.Fatalf("handler failure exit=%d stdout=%q", code, stdout.String())
			}
			var fault struct {
				Error struct {
					Code, Message string
				} `json:"error"`
			}
			if err := json.Unmarshal(stderr.Bytes(), &fault); err != nil || fault.Error.Code != "bad_config" ||
				!strings.Contains(fault.Error.Message, "fixture handler rejected") {
				t.Fatalf("invalid structured failure: %q", stderr.String())
			}
			if len(calls) != 2 || calls[0].command != name || calls[0].path != "sample" ||
				!slices.Equal(calls[0].args, []string{"check"}) {
				t.Fatalf("wrong handler dispatch: %+v", calls)
			}
			stderr.Reset()
			rt.SetupHandler, rt.ServiceHandler, rt.UpdateHandler = nil, nil, nil
			if code := Run(t.Context(), []string{name}, rt); code != ExitUsage || !strings.Contains(stderr.String(), "handler not registered") {
				t.Fatalf("missing %s handler did not return usage: %d %q", name, code, stderr.String())
			}
		})
	}
}

func TestCLIPauseAndTimestampArgumentValidation(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	cases := []struct {
		args    []string
		message string
	}{
		{[]string{"-h"}, "Usage:"},
		{[]string{"host", "-h"}, "Usage:"},
		{[]string{"help"}, "Usage:"},
		{[]string{"-v"}, "agent-bus"},
		{[]string{"pause"}, "usage: agent-bus pause"},
		{[]string{"resume"}, "usage: agent-bus resume"},
		{[]string{"init", "--root"}, "missing value for flag"},
		{[]string{"compact", "--older-than", "zero"}, "--older-than must be positive"},
		{[]string{"compact", "--days", "0"}, "--days must be positive"},
		{[]string{"wait", "--timeout", "-1"}, "--timeout must be a non-negative integer"},
		{[]string{"watch", "--interval", "0"}, "--interval must be a positive integer"},
		{[]string{"watch", "--timeout", "bad"}, "--timeout must be a non-negative integer"},
		{[]string{"protocol", "compile", "--markdown", "Fixture text.", "--page-version", "-1"}, "--page-version must be a positive integer"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, out, logs := runCLITest(t, f.Root, f.Env, "", tc.args...)
			if tc.message == "Usage:" || tc.message == "agent-bus" {
				if code != ExitOK || logs != "" || !strings.Contains(out, tc.message) {
					t.Fatalf("help/version request: code=%d stdout=%q stderr=%q", code, out, logs)
				}
			} else if code != ExitUsage || out != "" || !strings.Contains(logs, tc.message) {
				t.Fatalf("invalid argument: code=%d stdout=%q stderr=%q", code, out, logs)
			}
		})
	}
	type pauseResult struct {
		Adapter string `json:"adapter"`
		Paused  bool   `json:"paused"`
		Reason  string `json:"reason"`
		Actor   string `json:"paused_by"`
	}
	paused := adminJSON[pauseResult](t, f, "pause", "local", "--reason", "  scheduled fixture  ")
	if !paused.Paused || paused.Adapter != "local" || paused.Reason != "scheduled fixture" || paused.Actor == "" {
		t.Fatalf("unexpected pause result: %+v", paused)
	}
	resumed := adminJSON[pauseResult](t, f, "resume", "local")
	if resumed.Paused || resumed.Adapter != paused.Adapter || resumed.Reason != "" {
		t.Fatalf("unexpected resume result: %+v", resumed)
	}
	code, _, logs := runCLITest(t, f.Root, f.Env, "", "pause", "missing")
	if code == ExitOK || !strings.Contains(logs, "unknown adapter missing") {
		t.Fatalf("unknown adapter given permission: %d %q", code, logs)
	}
	compact := adminJSON[struct {
		DryRun bool `json:"dry_run"`
	}](t, f, "compact", "--older-than", "1.5", "--dry-run")
	if !compact.DryRun {
		t.Fatal("compact ignored dry-run during fractional cutoff")
	}

	alternate := filepath.Join(f.Root, "broken.json")
	if err := os.WriteFile(alternate, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"config", "explain"}, {"status"}, {"pause", "ALL"}, {"threads"}, {"compact"}} {
		args = append(args, "--config", alternate)
		code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", args...)
		if code == ExitOK || stdout != "" || !strings.Contains(stderr, "broken.json") {
			t.Fatalf("%v did not fail closed for invalid explicit config: %d %q %q", args, code, stdout, stderr)
		}
	}
}
