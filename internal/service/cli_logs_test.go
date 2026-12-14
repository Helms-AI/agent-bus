package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/cli"
)

type serviceLogReport struct {
	LogFile    string   `json:"log_file"`
	Lines      []string `json:"lines"`
	TotalLines int      `json:"total_lines"`
}

func TestServiceLogsCLIHandlesAbsentAndPopulatedLogs(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "state")
	logPath := filepath.Join(root, "logs", "service.log")
	var out, errOut bytes.Buffer
	runtime := cli.Runtime{
		CWD: dir, Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config")},
		Stdout: &out, Stderr: &errOut, ServiceHandler: CLIHandler,
	}

	run := func(args ...string) int {
		out.Reset()
		errOut.Reset()
		return cli.Run(context.Background(), append([]string{"service", "logs", "--root", root}, args...), runtime)
	}
	readReport := func() serviceLogReport {
		t.Helper()
		var report serviceLogReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("invalid service logs JSON: %v", err)
		}
		return report
	}

	if code := run(); code != cli.ExitOK || out.String() != "no service logs yet\n" {
		t.Fatalf("missing log status %d, output %q, error %q", code, out.String(), errOut.String())
	}
	if code := run("--json"); code != cli.ExitOK {
		t.Fatalf("missing log JSON status %d: %s", code, errOut.String())
	}
	if report := readReport(); report.LogFile != logPath || report.TotalLines != 0 || report.Lines == nil || len(report.Lines) != 0 {
		t.Fatalf("unexpected missing log JSON: %+v", report)
	}
	if code := run("--lines", "0"); code != cli.ExitUsage || !strings.Contains(out.String()+errOut.String(), "--lines") {
		t.Fatalf("invalid line count returned %d: %q %q", code, out.String(), errOut.String())
	}

	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	sensitive := "ghp" + "_" + strings.Repeat("Q", 36)
	if err := os.WriteFile(logPath, []byte("started\nsynced\nreceived "+sensitive+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run("--lines", "2", "--json"); code != cli.ExitOK {
		t.Fatalf("log JSON status %d: %s", code, errOut.String())
	}
	if report := readReport(); report.LogFile != logPath || report.TotalLines != 3 ||
		!slices.Equal(report.Lines, []string{"synced", "received [redacted:github-token]"}) {
		t.Fatal("JSON log tail did not preserve counts, order, or redaction")
	}
	if code := run("--lines", "1"); code != cli.ExitOK || out.String() != "received [redacted:github-token]\n" {
		t.Fatalf("text log tail returned %d or an unexpected line", code)
	}
}

func TestServiceCLIRejectsMissingOperationAndNonNumericPort(t *testing.T) {
	var out, errOut bytes.Buffer
	dir := t.TempDir()
	rt := cli.Runtime{
		CWD: dir, Env: map[string]string{"HOME": dir}, Stdout: &out, Stderr: &errOut,
		ServiceHandler: CLIHandler,
	}
	for _, tc := range []struct {
		args []string
		text string
	}{
		{args: []string{"service"}, text: "usage: agent-bus service"},
		{args: []string{"service", "logs", "--port", "not-numeric"}, text: "--port must be an integer"},
	} {
		out.Reset()
		errOut.Reset()
		if code := cli.Run(context.Background(), tc.args, rt); code != cli.ExitUsage || !strings.Contains(out.String()+errOut.String(), tc.text) {
			t.Fatalf("service CLI %v returned %d: %q %q", tc.args, code, out.String(), errOut.String())
		}
	}
}
