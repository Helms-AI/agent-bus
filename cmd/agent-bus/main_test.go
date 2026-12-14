package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// Re-enter the actual process entry point so os.Exit and the stdio wiring are exercised.
func TestMain(m *testing.M) {
	if os.Getenv("AGENT_BUS_TEST_CLI_PROCESS") == "1" {
		main()
	}
	os.Exit(m.Run())
}

type invocation struct {
	args  []string
	input string
}

type processResult struct {
	stdout, stderr string
	exitCode       int
}

func runCLI(t *testing.T, request invocation) processResult {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	command := exec.CommandContext(t.Context(), executable, request.args...)
	command.Dir = root
	command.Env = []string{
		"AGENT_BUS_TEST_CLI_PROCESS=1",
		"HOME=" + root,
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"),
		"AGENT_BUS_ROOT=" + filepath.Join(root, "state", "bus"),
	}
	if dir := os.Getenv("GOCOVERDIR"); dir != "" {
		command.Env = append(command.Env, "GOCOVERDIR="+dir)
	}
	command.Stdin = strings.NewReader(request.input)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return processResult{stdout: string(output), stderr: stderr.String(), exitCode: code}
}

func TestProcessVersionAndUsageExit(t *testing.T) {
	info := runCLI(t, invocation{args: []string{"--version"}})
	if info.exitCode != cli.ExitOK || info.stderr != "" ||
		!strings.Contains(info.stdout, "agent-bus "+version.Version+" (wire "+version.WireVersion+")") {
		t.Fatalf("unexpected version response: %+v", info)
	}
	usage := runCLI(t, invocation{})
	if usage.exitCode != cli.ExitUsage || usage.stdout != "" || !strings.Contains(usage.stderr, "Usage:") {
		t.Fatalf("unexpected missing-command response: %+v", usage)
	}
}

func TestProcessStdioHandshake(t *testing.T) {
	result := runCLI(t, invocation{args: []string{"mcp"}, input: strings.Join([]string{
		`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-client","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":"ping","method":"ping"}`,
		"",
	}, "\n")})
	if result.exitCode != cli.ExitOK || result.stderr != "" {
		t.Fatalf("MCP stdio failed: %+v", result)
	}
	type response struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Result  struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	var initialized, pinged bool
	for line := range strings.Lines(result.stdout) {
		var frame response
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("non-RPC stdout %q: %v", line, err)
		}
		if frame.JSONRPC != "2.0" || len(frame.Error) != 0 {
			t.Fatalf("unexpected reply: %s", line)
		}
		switch frame.ID {
		case "init":
			if initialized || frame.Result.ProtocolVersion != "2025-06-18" || frame.Result.ServerInfo.Name != "agent-bus" {
				t.Fatalf("unexpected initialization result: %s", line)
			}
			initialized = true
		case "ping":
			if pinged {
				t.Fatalf("duplicate ping result: %s", line)
			}
			pinged = true
		default:
			t.Fatalf("unexpected callback or notification: %s", line)
		}
	}
	if !initialized || !pinged {
		t.Fatalf("missing MCP replies: %s", result.stdout)
	}
}
