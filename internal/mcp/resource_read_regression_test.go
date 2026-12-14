package mcp

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"
)

func TestThreadResourceOnlyReturnsMetadataAndDoesNotConsume(t *testing.T) {
	cwd, _, senderEnv := setupMCPEnv(t)
	recipientEnv := maps.Clone(senderEnv)
	recipientEnv["AGENT_BUS_AGENT"] = "thread-reader"
	recipientEnv["AGENT_BUS_SESSION_ID"] = "thread-reader-session"
	server := NewServer(ServerOptions{CWD: cwd, Env: senderEnv})
	sender := workflowTool{t: t, server: server, env: senderEnv}
	recipient := workflowTool{t: t, server: server, env: recipientEnv}

	var target struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal([]byte(recipient.success("identity_ensure", nil)), &target); err != nil || target.Address == "" {
		t.Fatalf("missing recipient mailbox: %v", err)
	}
	const body = "Private thread body must stay outside resource metadata."
	const subject = "Thread fixture question"
	sender.success("send", map[string]any{
		"to": target.Address, "thread": "first-thread", "marker": "QUESTION",
		"subject": subject, "body": body, "needs": "answer",
	})
	sender.success("send", map[string]any{
		"to": target.Address, "thread": "other-thread", "marker": "PROGRESS",
		"subject": "Unrelated message", "body": "Different thread.",
	})

	const uri = "agent-bus://threads/first%2Dthread"
	read := func() string {
		t.Helper()
		raw, mime, code, err := server.Resources.ReadResource(t.Context(), recipientEnv, uri)
		if err != nil || mime != "application/json" || code != 0 {
			t.Fatalf("read metadata: MIME=%s code=%d %v", mime, code, err)
		}
		if strings.Contains(raw, body) || strings.Contains(raw, "Unrelated message") || !strings.Contains(raw, subject) {
			t.Fatalf("thread metadata disclosed a body, crossed threads, or lost its subject: %s", raw)
		}
		return raw
	}
	first := read()
	inbox := recipient.success("inbox", map[string]any{"thread": "first-thread", "needs": "answer", "markers": []any{"question"}, "peek": true})
	if !strings.Contains(inbox, body) || strings.Contains(inbox, "Different thread.") {
		t.Fatalf("filtered peek lost the original body or included another-thread: %s", inbox)
	}
	if again := read(); first != again {
		t.Fatalf("metadata read or peek changed the visible record: before=%s after=%s", first, again)
	}
	threads := recipient.success("threads", nil)
	if !strings.Contains(threads, "first-thread") || !strings.Contains(threads, "other-thread") {
		t.Fatalf("thread listing did not include both threads: %s", threads)
	}
}

func TestResourcesReportConfigFailureAcrossMCPBoundary(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := NewServer(ServerOptions{Env: env})
	uris := []string{
		URIProtocolActive, URIInboxUnread, URIInboxMentions, URIRoomMembership,
		URIMailboxDispositions, URIStatus, "agent-bus://rooms/review", "agent-bus://threads/review",
		"agent-bus://extensions/review",
	}
	for _, uri := range uris {
		t.Run(uri, func(t *testing.T) {
			reply := server.HandleRequest(t.Context(), RPCRequest{
				JSONRPC: "2.0", ID: 1, Method: "resources/read", Params: map[string]any{"uri": uri},
			}, env, nil)
			payload, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			var frame transportReply
			if err := json.Unmarshal(payload, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.Error == nil || frame.Error.Code != -32603 || len(frame.Result) != 0 {
				t.Fatalf("expected resource error for malformed config, got %s", payload)
			}
		})
	}
	mgr := newSubManager(nil, cwd, func(uri string) { t.Errorf("unexpected update for %s", uri) }, nil)
	t.Cleanup(mgr.CloseAll)
	reply := server.HandleRequest(t.Context(), RPCRequest{
		JSONRPC: "2.0", ID: 1, Method: "resources/subscribe", Params: map[string]any{"uri": URIInboxUnread},
	}, env, mgr)
	payload, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	var frame transportReply
	if err := json.Unmarshal(payload, &frame); err != nil {
		t.Fatal(err)
	}
	if frame.Error == nil || frame.Error.Code != -32603 {
		t.Fatalf("expected subscription to fail with the malformed config: %s", payload)
	}
}
