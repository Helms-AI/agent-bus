package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type transportReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestStdioRepliesAcrossDecodeErrors(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: env})
	input := strings.NewReader(strings.Join([]string{
		"",
		"{",
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":999}}`,
		`{"jsonrpc":"1.0","id":"wrong-version","method":"ping"}`,
		`{"jsonrpc":"2.0","id":"unknown-method","method":"missing"}`,
		`{"jsonrpc":"2.0","id":"unknown-tool","method":"tools/call","params":{"name":"missing"}}`,
		`{"jsonrpc":"2.0","id":"bad-arguments","method":"tools/call","params":{"name":"status","arguments":[]}}`,
		`{"jsonrpc":"2.0","id":"missing-resource","method":"resources/subscribe","params":{"uri":"agent-bus://missing"}}`,
		`{"jsonrpc":"2.0","id":"ping","method":"ping"}`,
	}, "\n"))
	var output bytes.Buffer
	if err := server.Serve(t.Context(), input, &output); err != nil {
		t.Fatal(err)
	}

	want := map[string]int{
		"null": -32700, `"wrong-version"`: -32600, `"unknown-method"`: -32601,
		`"unknown-tool"`: -32602, `"bad-arguments"`: -32602, `"missing-resource"`: -32002,
		`"ping"`: 0,
	}
	scanner := bufio.NewScanner(&output)
	for scanner.Scan() {
		var reply transportReply
		if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		key := string(reply.ID)
		code, ok := want[key]
		if !ok || reply.JSONRPC != "2.0" {
			t.Fatalf("unexpected reply: %s", scanner.Text())
		}
		delete(want, key)
		if code == 0 {
			if reply.Error != nil || string(reply.Result) != "{}" {
				t.Fatalf("unexpected ping result: %s", scanner.Text())
			}
		} else if reply.Error == nil || reply.Error.Code != code || reply.Error.Message == "" {
			t.Fatalf("wanted RPC error %d, got %s", code, scanner.Text())
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 {
		t.Fatalf("missing replies: %v", want)
	}
}

func TestStdioCancellationSuppressesReplyButKeepsSession(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: env})
	handlerEntered := make(chan struct{})
	handlerDone := make(chan error, 1)
	server.Tools.Register(ToolDef{
		Name: "test_cancel", InputSchema: objSchema(nil),
		Handler: func(ctx context.Context, _ map[string]string, _ map[string]any) (any, bool, error) {
			close(handlerEntered)
			<-ctx.Done()
			handlerDone <- ctx.Err()
			return "cancelled output", false, ctx.Err()
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	var output bytes.Buffer
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(ctx, reader, &output) }()
	go func() {
		<-ctx.Done()
		_ = writer.CloseWithError(ctx.Err())
	}()
	send := func(frame string) {
		t.Helper()
		if _, err := io.WriteString(writer, frame+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"jsonrpc":"2.0","id":"active","method":"tools/call","params":{"name":"test_cancel"}}`)
	select {
	case <-handlerEntered:
	case <-ctx.Done():
		t.Fatal("tool handler never started")
	}
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"active"}}`)
	select {
	case err := <-handlerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handler ended for the wrong reason: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("tool handler was not cancelled")
	}
	send(`{"jsonrpc":"2.0","id":"still-ready","method":"ping"}`)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(&output)
	if !scanner.Scan() {
		t.Fatal("ping produced no reply")
	}
	var reply transportReply
	if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if string(reply.ID) != `"still-ready"` || string(reply.Result) != "{}" || scanner.Scan() {
		t.Fatalf("expected only the ping reply, got %s", output.String())
	}
}

func TestStdioFrameLimit(t *testing.T) {
	var output bytes.Buffer
	server := NewServer(ServerOptions{CWD: t.TempDir()})
	err := server.Serve(t.Context(), strings.NewReader(strings.Repeat(" ", MaxFrameBytes)+"\n"), &output)
	if err == nil || !strings.Contains(err.Error(), "MCP frame error") {
		t.Fatalf("oversized frame returned %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("oversized input emitted output: %q", output.String())
	}
}

func TestResourceSubscriptionRequiresTransport(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	server := NewServer(ServerOptions{CWD: cwd, Env: env})
	for _, method := range []string{"resources/subscribe", "resources/unsubscribe"} {
		response := server.HandleRequest(t.Context(), RPCRequest{
			JSONRPC: "2.0", ID: 1, Method: method,
			Params: map[string]any{"uri": URIInboxUnread},
		}, env, nil)
		raw, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		var reply transportReply
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error == nil || reply.Error.Code != -32603 || !strings.Contains(reply.Error.Message, "live MCP connection") {
			t.Fatalf("%s returned %s", method, raw)
		}
	}
}
