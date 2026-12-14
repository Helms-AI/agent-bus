package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type unavailableInput struct{}

func (unavailableInput) Read(_ []byte) (int, error) {
	return 0, errors.New("fixture input unavailable")
}

func TestCLIMessageBodiesFromFilesAndStdinPreserveThread(t *testing.T) {
	sender := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	recipient := adminFixture{Root: sender.Root, Env: maps.Clone(sender.Env)}
	recipient.Env["AGENT_BUS_AGENT"] = "body-reader"
	recipient.Env["AGENT_BUS_SESSION_ID"] = "body-reader-session"
	address := adminJSON[cliThreadIdentity](t, recipient, "identity", "ensure").Address
	if address == "" {
		t.Fatal("expected registered recipient")
	}

	const body = "First observation\nSecond observation"
	bodyFile := filepath.Join(sender.Root, "message.txt")
	if err := os.WriteFile(bodyFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fileSend := adminJSON[cliSendSummary](t, sender, "send", address, "QUESTION", "File question", "--body-file", bodyFile,
		"--thread", "body-fixture", "--needs", "answer")
	if fileSend.Envelope.Body != body || fileSend.Envelope.Thread != "body-fixture" || fileSend.Envelope.To != address {
		t.Fatalf("file body or delivery metadata changed: %+v", fileSend.Envelope)
	}
	call := func(f adminFixture, input string, args ...string) cliSendSummary {
		t.Helper()
		code, stdout, stderr := runCLITest(t, f.Root, f.Env, input, append(args, "--json")...)
		var result cliSendSummary
		if err := json.Unmarshal([]byte(stdout), &result); err != nil || code != ExitOK || result.Envelope.ID == "" {
			t.Fatalf("message operation failed: exit=%d stderr=%q", code, stderr)
		}
		return result
	}
	reply := call(recipient, "Verified offline", "reply", fileSend.Envelope.ID, "-")
	if reply.Envelope.Body != "Verified offline" || reply.Envelope.Thread != fileSend.Envelope.Thread ||
		reply.Envelope.ReplyTo == nil || *reply.Envelope.ReplyTo != fileSend.Envelope.ID {
		t.Fatalf("stdin reply lost its body or correlation: %+v", reply.Envelope)
	}

	sources := [][]string{
		{"send", address, "PROGRESS", "Stdin flag", "--body-file", "-"},
		{"send", address, "PROGRESS", "Dash body", "--body", "-"},
		{"send", address, "PROGRESS", "Positional dash", "-"},
	}
	for _, args := range sources {
		if sent := call(sender, body, args...); sent.Envelope.Body != body {
			t.Fatalf("stdin source %v altered the message: %+v", args, sent.Envelope)
		}
	}
	for _, args := range [][]string{
		{"send", address, "PROGRESS", "Read file", "--body-file", filepath.Join(sender.Root, "missing")},
		{"reply", fileSend.Envelope.ID, "--body-file", filepath.Join(sender.Root, "missing")},
		{"reply", fileSend.Envelope.ID}, {"reply"}, {"send", address},
		{"send", address, "PROGRESS", "Bad TTL", "--ttl", "later"},
		{"send", address, "PROGRESS", "Bad fields", "--fields", "["},
		{"send", address, "PROGRESS", "Bad field key", "--field", "=value"},
	} {
		code, out, errText := runCLITest(t, sender.Root, sender.Env, "", args...)
		if code == ExitOK || out != "" || errText == "" {
			t.Fatalf("invalid message source was not rejected: %v, %d %q %q", args, code, out, errText)
		}
	}
	for _, args := range [][]string{
		{"send", address, "PROGRESS", "Unreadable body", "--body-file", "-"},
		{"send", address, "PROGRESS", "Unreadable dash", "--body", "-"},
		{"send", address, "PROGRESS", "Unreadable positional body", "-"},
		{"reply", fileSend.Envelope.ID, "-"},
	} {
		var out, logs bytes.Buffer
		code := Run(t.Context(), args, Runtime{CWD: sender.Root, Env: sender.Env, Stdin: unavailableInput{}, Stdout: &out, Stderr: &logs})
		if code == ExitOK || out.Len() != 0 || !strings.Contains(logs.String(), "fixture input unavailable") {
			t.Fatalf("unreadable stdin allowed a send: %d %q %q", code, out.String(), logs.String())
		}
	}
}
