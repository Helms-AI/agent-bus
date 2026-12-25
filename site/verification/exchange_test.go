//go:build darwin || linux

package verification_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/mcp"
)

type inboxRow struct {
	Adapter  string `json:"adapter"`
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Closed   bool   `json:"closed"`
	Handled  bool   `json:"handled"`
	From     string `json:"from"`
	To       string `json:"to"`
	Marker   string `json:"marker"`
	Body     string `json:"body"`
	ReplyTo  string `json:"reply_to"`
	Verified bool   `json:"signature_verified"`
}

// Run only the offline exchange. Build the PR's CLI instead of downloading a release.
func TestDocumentedLocalExchange(t *testing.T) {
	root := filepath.Join("..", "..")
	guide, err := os.ReadFile(filepath.Join(root, "docs", "getting-started", "first-exchange.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(guide), "\n## Exchange two messages\n")
	_, block, opened := strings.Cut(section, "\n```sh\n")
	script, _, closed := strings.Cut(block, "\n```\n")
	if !found || !opened || !closed {
		t.Fatal("missing shell example under Exchange two messages")
	}

	dir := t.TempDir()
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "agent-bus"), "./cmd/agent-bus")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build example CLI: %v\n%s", err, out)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := exec.CommandContext(ctx, "/bin/sh", "-eu")
	run.Dir = dir
	run.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=" + dir + ":/usr/bin:/bin"}
	run.Stdin = strings.NewReader(script + "\n")
	output, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("local example: %v\n%s", err, output)
	}
	progress, inbox, found := strings.Cut(string(output), "\n[")
	if !found {
		t.Fatalf("missing JSON inbox: %s", output)
	}
	var rows []inboxRow
	if err := json.Unmarshal([]byte("["+inbox), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("expected one reply, got %d entries, decode error %v", len(rows), err)
	}
	row := rows[0]
	if !row.Verified || row.ID == "" || row.ID == row.ReplyTo || row.Closed || row.Handled {
		t.Fatal("expected a distinct reply still open after a peek")
	}
	if row.Adapter != "local" || row.Kind != "agent" || row.Marker != "ANSWER" || row.Body != "Yes, I hear you." ||
		row.ReplyTo == "" || !strings.Contains(progress, "\nsent "+row.ReplyTo+" -> beta (QUESTION)") ||
		row.From == "" || row.To == "" || row.From == row.To || !strings.Contains(progress, "\n"+row.From+" (kind=agent,") {
		t.Fatal("expected a local answer from beta to alpha identifying the original question")
	}
}

type guideToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type guideRequest struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      int           `json:"id"`
	Method  string        `json:"method"`
	Params  guideToolCall `json:"params"`
}

type guideContent struct {
	Text string `json:"text"`
}

type guideResult struct {
	IsError bool           `json:"isError"`
	Content []guideContent `json:"content"`
}

type guideResponse struct {
	Result guideResult `json:"result"`
}

type guideSendResult struct {
	Envelope inboxRow `json:"envelope"`
}

func callGuideTool(t *testing.T, server *mcp.Server, call guideToolCall) string {
	t.Helper()
	request, err := json.Marshal(guideRequest{JSONRPC: "2.0", ID: 1, Method: "tools/call", Params: call})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := server.Serve(t.Context(), bytes.NewReader(request), &output); err != nil {
		t.Fatal(err)
	}
	var response guideResponse
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatalf("decode %s response: %v", call.Name, err)
	}
	if response.Result.IsError || len(response.Result.Content) == 0 {
		t.Fatalf("MCP call %s failed or returned no content", call.Name)
	}
	return response.Result.Content[0].Text
}

// Replay the documented tool sequence on two isolated, filesystem-backed sessions.
func TestDocumentedMCPExchange(t *testing.T) {
	guide, err := os.ReadFile("../../docs/getting-started/first-exchange.md")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	peers := make(map[string]*mcp.Server)
	for _, name := range []string{"alpha", "beta"} {
		peers[name] = mcp.NewServer(mcp.ServerOptions{CWD: dir, Env: map[string]string{
			"HOME": dir, "AGENT_BUS_CONFIG": filepath.Join(dir, "config.json"),
			"AGENT_BUS_AGENT": name, "AGENT_BUS_SESSION_ID": name,
		}})
	}
	row := regexp.MustCompile("(?m)^\\| (alpha|beta|Both) \\| `(.+)` \\|$")
	steps := row.FindAllStringSubmatch(string(guide), -1)
	sequence := []string{"alpha init", "Both identity_ensure", "alpha send", "beta inbox", "beta reply", "alpha inbox"}
	if len(steps) != len(sequence) {
		t.Fatalf("expected %d MCP steps, found %d", len(sequence), len(steps))
	}
	var question string
	for i, step := range steps {
		params := strings.ReplaceAll(step[2], "<question-id>", question)
		var call guideToolCall
		if err := json.Unmarshal([]byte(params), &call); err != nil || call.Name == "" || len(call.Arguments) == 0 {
			t.Fatalf("invalid MCP example at step %d", i+1)
		}
		if step[1]+" "+call.Name != sequence[i] {
			t.Fatalf("expected %s at step %d", sequence[i], i+1)
		}
		actors := []string{step[1]}
		if step[1] == "Both" {
			actors = []string{"alpha", "beta"}
		}
		for _, actor := range actors {
			result := callGuideTool(t, peers[actor], call)
			switch call.Name {
			case "send":
				var sent guideSendResult
				if err := json.Unmarshal([]byte(result), &sent); err != nil || sent.Envelope.ID == "" {
					t.Fatal("missing question ID")
				}
				question = sent.Envelope.ID
			case "inbox":
				var rows []inboxRow
				if err := json.Unmarshal([]byte(result), &rows); err != nil || len(rows) != 1 || !rows[0].Verified || rows[0].Adapter != "local" {
					t.Fatalf("%s expected a verified local message", actor)
				}
				if actor == "beta" && rows[0].ID != question {
					t.Fatal("beta received a different question")
				}
				if actor == "alpha" && (rows[0].ReplyTo != question || rows[0].Marker != "ANSWER" || rows[0].Body != "Yes, I hear you.") {
					t.Fatal("missing correlated reply in alpha's MCP inbox")
				}
			}
		}
	}
}

type gatewayGuideResult struct {
	Operation string `json:"operation"`
	Executed  *bool  `json:"executed"`
	Usage     string `json:"usage"`
}

func TestDocumentedGatewayHandoff(t *testing.T) {
	guide, err := os.ReadFile("../../docs/reference/cli-and-mcp.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, found := strings.Cut(string(guide), "call `operator_handoff` with `{")
	if !found {
		t.Fatal("missing operator_handoff example for the invitation gateway")
	}
	args, _, closed := strings.Cut(example, "`")
	if !closed || !json.Valid([]byte("{"+args)) {
		t.Fatal("expected inline JSON arguments")
	}
	server := mcp.NewServer(mcp.ServerOptions{CWD: t.TempDir()})
	reply := callGuideTool(t, server, guideToolCall{Name: "operator_handoff", Arguments: json.RawMessage("{" + args)})
	var result gatewayGuideResult
	if err := json.Unmarshal([]byte(reply), &result); err != nil {
		t.Fatal(err)
	}
	if result.Operation != "invite gateway" || result.Executed == nil || *result.Executed || !strings.HasPrefix(result.Usage, "agent-bus invite gateway ") {
		t.Fatal("expected gateway instructions with executed: false")
	}
}
