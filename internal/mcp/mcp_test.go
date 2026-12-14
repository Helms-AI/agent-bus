package mcp

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/identity"
	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/enroll"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/version"
)

type goldenMCPVectors struct {
	V                 int      `json:"v"`
	ToolNames         []string `json:"tool_names"`
	ResourceURIs      []string `json:"resource_uris"`
	ResourceTemplates []string `json:"resource_templates"`
	Transcript        []struct {
		Request  RPCRequest     `json:"request"`
		Response map[string]any `json:"response"`
	} `json:"transcript"`
}

func readGoldenMCPVectors(t *testing.T) goldenMCPVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "mcp-transcripts.json"))
	if err != nil {
		t.Fatalf("read mcp-transcripts.json: %v", err)
	}
	var v goldenMCPVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode mcp-transcripts.json: %v", err)
	}
	return v
}

func setupMCPEnv(t *testing.T) (cwd, root string, env map[string]string) {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	cwd = filepath.Join(tmp, "repo")
	root = filepath.Join(home, ".local", "state", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(cwd, 0o755)
	_ = os.MkdirAll(root, 0o700)

	cfgBytes, _ := json.Marshal(map[string]any{
		"agent":  "agent-alpha",
		"root":   root,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
		"protocol": map[string]any{
			"publishers": []string{"agent-alpha"},
		},
		"poll_ms": 50,
	})
	cfgFile := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgFile, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	env = map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":     cfgFile,
		"AGENT_BUS_ROOT":       root,
		"AGENT_BUS_AGENT":      "agent-alpha",
		"AGENT_BUS_HOST":       "claude",
		"AGENT_BUS_SESSION_ID": "mcp-test-session",
		"AGENT_BUS_VERSION":    "0123456789ab",
	}
	return cwd, root, env
}

func TestGoldenMCPContractAndTranscripts(t *testing.T) {
	vec := readGoldenMCPVectors(t)
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	ctx := context.Background()

	// 1. Verify initialize, ping, tools/list, resources/list, resources/templates/list against golden vectors
	initResp := srv.HandleRequest(ctx, vec.Transcript[0].Request, env, nil)
	resObj := initResp["result"].(map[string]any)
	caps := resObj["capabilities"].(map[string]any)
	if resCaps := caps["resources"].(map[string]any); resCaps["subscribe"] != true {
		t.Fatalf("expected subscribe=true in initialize caps: %+v", resObj)
	}

	listTools := srv.HandleRequest(ctx, RPCRequest{JSONRPC: "2.0", ID: 3, Method: "tools/list"}, env, nil)
	toolList := listTools["result"].(map[string]any)["tools"].([]ToolDef)
	toolSet := map[string]ToolDef{}
	for _, tl := range toolList {
		toolSet[tl.Name] = tl
	}
	for _, wantName := range vec.ToolNames {
		if _, ok := toolSet[wantName]; !ok {
			t.Fatalf("missing golden MCP tool %q", wantName)
		}
	}
	for _, v2Tool := range []string{"service_status", "update_status"} {
		td, ok := toolSet[v2Tool]
		if !ok || td.Annotations["readOnlyHint"] != true {
			t.Fatalf("missing or non-readonly v2 tool %q: %+v", v2Tool, td)
		}
	}

	resList := srv.HandleRequest(ctx, RPCRequest{JSONRPC: "2.0", ID: 4, Method: "resources/list"}, env, nil)
	gotRes := resList["result"].(map[string]any)["resources"].([]ResourceDef)
	// Preserve the legacy resources alongside the native operator feeds.
	wantResources := append(slices.Clone(vec.ResourceURIs), URIInboxMentions, URIRoomMembership, URIMailboxDispositions, URITeamActivity)
	gotResources := make([]string, 0, len(gotRes))
	for _, resource := range gotRes {
		gotResources = append(gotResources, resource.URI)
	}
	if !slices.Equal(gotResources, wantResources) {
		t.Fatalf("resources: got %v want %v", gotResources, wantResources)
	}

	tplList := srv.HandleRequest(ctx, RPCRequest{JSONRPC: "2.0", ID: 5, Method: "resources/templates/list"}, env, nil)
	gotTpls := tplList["result"].(map[string]any)["resourceTemplates"].([]TemplateDef)
	if len(gotTpls) != len(vec.ResourceTemplates) {
		t.Fatalf("template count mismatch: got %d want %d", len(gotTpls), len(vec.ResourceTemplates))
	}

	// 2. Drive end-to-end tool calls matching golden transcripts
	// status
	r6 := srv.HandleRequest(ctx, vec.Transcript[5].Request, env, nil)["result"].(map[string]any)
	if r6["isError"] != false {
		t.Fatalf("status error: %+v", r6)
	}
	// identity_ensure
	r7 := srv.HandleRequest(ctx, vec.Transcript[6].Request, env, nil)["result"].(map[string]any)
	if r7["isError"] != false {
		t.Fatalf("identity_ensure error: %+v", r7)
	}
	var ensureOut map[string]any
	_ = json.Unmarshal([]byte(r7["content"].([]map[string]any)[0]["text"].(string)), &ensureOut)
	if ensureOut["protocol_revision"] == "" {
		t.Fatalf("expected protocol_revision in identity_ensure output: %+v", ensureOut)
	}
	// room_create, room_update, room_show, room_list, send
	for _, idx := range []int{8, 9, 10, 11, 12} {
		resp := srv.HandleRequest(ctx, vec.Transcript[idx].Request, env, nil)
		resMap := resp["result"].(map[string]any)
		if resMap["isError"] != false {
			t.Fatalf("tool %s failed: %+v", vec.Transcript[idx].Request.Params["name"], resMap)
		}
	}
	// protocol_compile & resources/read
	for _, idx := range []int{13, 14, 15, 16} {
		resp := srv.HandleRequest(ctx, vec.Transcript[idx].Request, env, nil)
		if resp["error"] != nil {
			t.Fatalf("request idx=%d (%s) error: %+v", idx, vec.Transcript[idx].Request.Method, resp["error"])
		}
	}
	// Unknown tool error matches -32602
	lastIdx := len(vec.Transcript) - 1
	rUnknown := srv.HandleRequest(ctx, vec.Transcript[lastIdx].Request, env, nil)
	errMap := rUnknown["error"].(map[string]any)
	if errMap["code"] != buserr.MCPInvalidParams || errMap["message"] != "Unknown tool" {
		t.Fatalf("expected Unknown tool -32602, got %+v", errMap)
	}

	// Verify read-only service_status and update_status
	for _, name := range []string{"service_status", "update_status"} {
		resp := srv.HandleRequest(ctx, RPCRequest{
			JSONRPC: "2.0", ID: 99, Method: "tools/call",
			Params: map[string]any{"name": name, "arguments": map[string]any{}},
		}, env, nil)
		if resp["result"].(map[string]any)["isError"] != false {
			t.Fatalf("%s returned error: %+v", name, resp)
		}
	}
}

func TestMCPServeSubscriptionsAndNonConsumingInbox(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	// Initialize publisher keys cleanly so protocol_publish can publish v1
	bc, err := bus.Open(context.Background(), bus.OpenOptions{CWD: cwd, Env: env, NeedProtocol: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protocol.InitKeys(bc.Config.Root(), nil); err != nil {
		t.Fatal(err)
	}
	gen, err := bc.Protocol.Registry().Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = bc.Close()

	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	prIn, pwIn := io.Pipe()
	prOut, pwOut := io.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ctx, prIn, pwOut)
		_ = pwOut.Close()
	}()

	msgsCh := make(chan map[string]any, 64)
	go func() {
		sc := bufio.NewScanner(prOut)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				msgsCh <- m
			}
		}
	}()

	sendRPC := func(obj any) {
		b, _ := json.Marshal(obj)
		_, _ = pwIn.Write(append(b, '\n'))
	}
	// A push may arrive before the RPC that triggered it has replied.
	// Collect both orders instead of dropping notifications in waitResp.
	seenURIs := map[string]bool{}
	observe := func(m map[string]any) {
		if m["method"] == "notifications/resources/updated" {
			if p, _ := m["params"].(map[string]any); p != nil {
				if u, _ := p["uri"].(string); u != "" {
					seenURIs[u] = true
				}
			}
		}
	}
	waitResp := func(id int) map[string]any {
		for {
			select {
			case m := <-msgsCh:
				observe(m)
				if fID, ok := m["id"].(float64); ok && int(fID) == id {
					return m
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for MCP id %d", id)
			}
		}
	}

	sendRPC(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25"}})
	waitResp(1)

	// Subscribe to BOTH agent-bus://protocol/active and agent-bus://inbox/unread
	sendRPC(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "resources/subscribe", "params": map[string]any{"uri": URIProtocolActive}})
	if r := waitResp(2); r["error"] != nil {
		t.Fatalf("subscribe protocol/active failed: %+v", r["error"])
	}
	sendRPC(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "resources/subscribe", "params": map[string]any{"uri": URIInboxUnread}})
	if r := waitResp(3); r["error"] != nil {
		t.Fatalf("subscribe inbox/unread failed: %+v", r["error"])
	}

	// Publish new protocol v1 -> expect notification for agent-bus://protocol/active
	b1 := protocol.BuiltinProtocol()
	b1.Title = "MCP Pushed V1"
	sendRPC(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "protocol_publish",
			"arguments": map[string]any{"bundle": b1, "expected_revision": gen.Revision},
		},
	})
	if r := waitResp(4); r["result"].(map[string]any)["isError"] != false {
		t.Fatalf("protocol_publish error: %+v", r)
	}

	// Send an inbound message to agent-alpha's mailbox from peer agent-beta -> expect inbox/unread notification
	peerEnv := map[string]string{
		"HOME":                 env["HOME"],
		"XDG_CONFIG_HOME":      env["XDG_CONFIG_HOME"],
		"XDG_STATE_HOME":       env["XDG_STATE_HOME"],
		"AGENT_BUS_CONFIG":     env["AGENT_BUS_CONFIG"],
		"AGENT_BUS_ROOT":       env["AGENT_BUS_ROOT"],
		"AGENT_BUS_AGENT":      "agent-beta",
		"AGENT_BUS_HOST":       "codex",
		"AGENT_BUS_SESSION_ID": "beta-sess",
	}
	bcBeta, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: peerEnv, Agent: "agent-beta", NeedProtocol: true})
	if err != nil {
		t.Fatal(err)
	}
	// Resolve alpha mailbox endpoint via bcAlpha
	bcAlpha, _ := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: env, NeedProtocol: true})
	alphaAddr := bcAlpha.Endpoint
	_ = bcAlpha.Close()
	if _, err := bcBeta.Send(ctx, bus.SendOptions{
		To: alphaAddr, Marker: "QUESTION", Subject: "PROJ-99 Wakeup", Body: "ping", Needs: "answer",
	}); err != nil {
		t.Fatal(err)
	}
	_ = bcBeta.Close()

	// Collect notifications until both URIs fire
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && (!seenURIs[URIProtocolActive] || !seenURIs[URIInboxUnread]) {
		select {
		case m := <-msgsCh:
			observe(m)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !seenURIs[URIProtocolActive] || !seenURIs[URIInboxUnread] {
		t.Fatalf("did not receive expected resource update notifications: %+v", seenURIs)
	}

	// Reading agent-bus://inbox/unread MUST be non-consuming (second read & inbox --peek still see it)
	sendRPC(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "resources/read", "params": map[string]any{"uri": URIInboxUnread}})
	r5 := waitResp(5)
	text5 := r5["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text5, "PROJ-99 Wakeup") {
		t.Fatalf("expected PROJ-99 Wakeup in unread resource, got %s", text5)
	}
	sendRPC(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": map[string]any{"name": "inbox", "arguments": map[string]any{"peek": true}}})
	r6 := waitResp(6)
	text6 := r6["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text6, "PROJ-99 Wakeup") {
		t.Fatalf("unread resource consumed inbox unexpectedly! got %s", text6)
	}

	_ = pwIn.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func callToolJSON(t *testing.T, srv *Server, env map[string]string, name string, args map[string]any) (rawText string, isErr bool, rpcErr map[string]any) {
	t.Helper()
	resp := srv.HandleRequest(context.Background(), RPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params:  map[string]any{"name": name, "arguments": args},
	}, env, nil)
	if em, ok := resp["error"].(map[string]any); ok && em != nil {
		return "", true, em
	}
	res := resp["result"].(map[string]any)
	isErr, _ = res["isError"].(bool)
	content := res["content"].([]map[string]any)
	text, _ := content[0]["text"].(string)
	return text, isErr, nil
}

func TestOperationalToolsListAndSchemas(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	resp := srv.HandleRequest(context.Background(), RPCRequest{JSONRPC: "2.0", ID: 1, Method: "tools/list"}, env, nil)
	tools := resp["result"].(map[string]any)["tools"].([]ToolDef)

	byName := make(map[string]ToolDef, len(tools))
	validTypes := []string{"string", "integer", "boolean", "array", "object"}
	for _, td := range tools {
		if td.Name == "" || td.Description == "" {
			t.Fatalf("tool missing name or description: %+v", td)
		}
		if _, dup := byName[td.Name]; dup {
			t.Fatalf("duplicate tool %q", td.Name)
		}
		byName[td.Name] = td

		if td.InputSchema["type"] != "object" {
			t.Fatalf("tool %s inputSchema type=%v, want object", td.Name, td.InputSchema["type"])
		}
		if td.InputSchema["additionalProperties"] != false {
			t.Fatalf("tool %s additionalProperties=%v, want false", td.Name, td.InputSchema["additionalProperties"])
		}
		props, _ := td.InputSchema["properties"].(map[string]any)
		for pk, pv := range props {
			pm, ok := pv.(map[string]any)
			if !ok {
				t.Fatalf("tool %s property %s schema is not a map", td.Name, pk)
			}
			pt, _ := pm["type"].(string)
			if !slices.Contains(validTypes, pt) {
				t.Fatalf("tool %s property %s has unsupported schema type %q", td.Name, pk, pt)
			}
		}
		if reqs, ok := td.InputSchema["required"].([]string); ok {
			for _, rk := range reqs {
				if _, exists := props[rk]; !exists {
					t.Fatalf("tool %s required field %q not in properties", td.Name, rk)
				}
			}
		}
		if _, err := json.Marshal(td); err != nil {
			t.Fatalf("tool %s JSON marshal failed: %v", td.Name, err)
		}
	}

	wantOps := []string{
		"records",
		"setup_status", "setup_configure", "config_explain",
		"service_control", "service_logs", "update_check", "update_apply",
		"wait", "retry", "retry_acks", "compact", "adapter_pause", "adapter_resume",
		"extension_health", "extension_run", "extension_dlq",
		"extension_install", "extension_installed", "extension_upgrade",
		"extension_uninstall", "extension_enable", "extension_disable",
		"extension_supervisor_status", "extension_restart", "extension_unquarantine",
		"extension_logs", "extension_update_config",
		"enroll_key", "enroll_request", "enroll_pending", "enroll_accept", "enroll_auto_status",
		"nats_provision", "nats_provision_mailbox", "nats_grants",
	}
	for _, n := range wantOps {
		if _, ok := byName[n]; !ok {
			t.Fatalf("missing operational MCP tool %q", n)
		}
	}

	// Human/CLI-gated enrollment tools must never be registered on MCP.
	for _, forbidden := range []string{"enroll_approve", "enroll_revoke", "enroll_auto_release"} {
		if _, ok := byName[forbidden]; ok {
			t.Fatalf("forbidden human-gated tool %q must not be exposed via MCP", forbidden)
		}
	}

	// Verify readOnlyHint annotations on read-only operational tools.
	for _, ro := range []string{
		"setup_status", "config_explain", "service_logs", "update_check",
		"wait", "extension_health", "extension_installed", "extension_supervisor_status", "extension_logs",
		"enroll_pending", "enroll_auto_status", "nats_grants",
	} {
		if byName[ro].Annotations["readOnlyHint"] != true {
			t.Fatalf("tool %q expected readOnlyHint=true, got %+v", ro, byName[ro].Annotations)
		}
	}
	if byName["enroll_key"].Annotations["readOnlyHint"] != false {
		t.Fatalf("enroll_key expected readOnlyHint=false, got %+v", byName["enroll_key"].Annotations)
	}
}

func TestReadyInstructionsExternalNATS(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	cfgBytes, _ := json.Marshal(map[string]any{
		"agent":  "agent-alpha",
		"root":   env["AGENT_BUS_ROOT"],
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":    "nats",
				"servers": []string{"tls://nats.example.internal:4222"},
			},
		},
	})
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	initResp := srv.HandleRequest(context.Background(), RPCRequest{
		JSONRPC: "2.0", ID: 1, Method: "initialize",
		Params: map[string]any{"protocolVersion": "2025-11-25"},
	}, env, nil)
	instr, _ := initResp["result"].(map[string]any)["instructions"].(string)
	if !strings.Contains(instr, "mode=external") || !strings.Contains(instr, "nats=tls://nats.example.internal:4222") {
		t.Fatalf("expected mode=external and nats URL in instructions, got: %q", instr)
	}
}

func TestDoctorWarningsNotIsErrorAndIdentityClearMeta(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	// Open multi-harness config without a static default agent produces exit=4 (warnings only).
	cfgBytes, _ := json.Marshal(map[string]any{
		"root":   root,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
	})
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	openEnv := map[string]string{}
	for k, v := range env {
		if k != "AGENT_BUS_AGENT" {
			openEnv[k] = v
		}
	}

	srv := NewServer(ServerOptions{CWD: cwd, Env: openEnv})
	txt, isErr, rpcErr := callToolJSON(t, srv, openEnv, "doctor", map[string]any{"offline": true})
	if rpcErr != nil {
		t.Fatalf("doctor rpcErr: %+v", rpcErr)
	}
	if isErr {
		t.Fatalf("doctor warnings-only must return isError=false, got isError=true body=%s", txt)
	}
	var rep bus.DoctorReport
	if err := json.Unmarshal([]byte(txt), &rep); err != nil {
		t.Fatalf("decode doctor report: %v", err)
	}
	if rep.Exit != 4 || rep.Warn == 0 || rep.Fail != 0 {
		t.Fatalf("expected warnings-only exit=4 warn>0 fail=0, got %+v", rep)
	}

	// Verify identity_ensure attaches metadata and clear_meta clears it cleanly.
	txt1, isErr, rpcErr := callToolJSON(t, srv, openEnv, "identity_ensure", map[string]any{
		"metadata": map[string]any{"role": "reviewer"},
	})
	if rpcErr != nil || isErr {
		t.Fatalf("identity_ensure attach failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt1)
	}
	var id1 map[string]any
	_ = json.Unmarshal([]byte(txt1), &id1)
	if m, _ := id1["metadata"].(map[string]any); m["role"] != "reviewer" {
		t.Fatalf("expected metadata role=reviewer, got %+v", id1)
	}

	txt2, isErr, rpcErr := callToolJSON(t, srv, openEnv, "identity_ensure", map[string]any{
		"clear_meta": true,
	})
	if rpcErr != nil || isErr {
		t.Fatalf("identity_ensure clear_meta failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt2)
	}
	var id2 map[string]any
	_ = json.Unmarshal([]byte(txt2), &id2)
	if m, _ := id2["metadata"].(map[string]any); len(m) != 0 {
		t.Fatalf("expected cleared metadata, got %+v", id2["metadata"])
	}
}

func TestRoomInviteMultipleAgentsAndSendMachineLine(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	// Create room
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "room_create", map[string]any{
		"room":    "design-sync",
		"purpose": "multi-agent invite test",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("room_create failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// Invite multiple agents via agents[]
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "room_invite", map[string]any{
		"room":   "design-sync",
		"agents": []any{"agent-beta", "agent-gamma"},
	})
	if rpcErr != nil || isErr {
		t.Fatalf("room_invite agents[] failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var invRes []map[string]any
	if err := json.Unmarshal([]byte(txt), &invRes); err != nil || len(invRes) != 2 {
		t.Fatalf("expected 2 invite results, got %s (err=%v)", txt, err)
	}

	// Backwards-compatible single agent still works
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "room_invite", map[string]any{
		"room":  "design-sync",
		"agent": "agent-delta",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("room_invite single agent failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// Missing both agent and agents errors cleanly
	_, isErr, _ = callToolJSON(t, srv, env, "room_invite", map[string]any{"room": "design-sync"})
	if !isErr {
		t.Fatalf("expected error when neither agent nor agents supplied")
	}

	// Send with machine-line helper arguments
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-beta",
		"marker":  "PROGRESS",
		"subject": "PROJ-42 build green",
		"body":    "All unit tests pass.",
		"key":     "PROJ-42",
		"state":   "pass",
		"pr":      17,
		"head":    "abcdef0123456789",
		"asof":    "100",
		"re":      "101",
		"jira":    "102",
		"turn":    "agent-beta",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("send with machine-line failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var sendOut map[string]any
	_ = json.Unmarshal([]byte(txt), &sendOut)
	envMap := sendOut["envelope"].(map[string]any)
	body, _ := envMap["body"].(string)
	parsed := envelope.ParseLine(body)
	if parsed == nil || parsed.Key != "PROJ-42" || parsed.State != "pass" || parsed.PR == nil || *parsed.PR != 17 || parsed.Head == nil || *parsed.Head != "abcdef012345" {
		t.Fatalf("unexpected parsed machine line from body %q: %+v", body, parsed)
	}
	if !strings.HasSuffix(body, "All unit tests pass.") {
		t.Fatalf("expected original body appended after machine line, got %q", body)
	}
}

func TestRecordsEndToEnd(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	// Send a recorded message with ticket key
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-beta",
		"marker":  "HANDOFF",
		"subject": "PROJ-77 release handoff",
		"body":    "Ready for review.",
		"record":  true,
	})
	if rpcErr != nil || isErr {
		t.Fatalf("send --record failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// List pending records filtered by issue
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "list",
		"status": "pending",
		"issue":  "PROJ-77",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("records list failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(txt), &list); err != nil || len(list) != 1 {
		t.Fatalf("expected 1 pending record, got %s", txt)
	}
	recID := list[0]["id"].(string)

	// Show record
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "show",
		"id":     recID,
	})
	if rpcErr != nil || isErr || !strings.Contains(txt, recID) {
		t.Fatalf("records show failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// Claim record
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "claim",
		"limit":  1,
	})
	if rpcErr != nil || isErr {
		t.Fatalf("records claim failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var claimed []map[string]any
	if err := json.Unmarshal([]byte(txt), &claimed); err != nil || len(claimed) != 1 {
		t.Fatalf("expected 1 claimed record, got %s", txt)
	}
	lease := claimed[0]["lease"].(string)
	if lease == "" {
		t.Fatalf("expected non-empty lease in claimed record: %+v", claimed[0])
	}

	// Stale lease rejected
	_, isErr, _ = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "done",
		"id":     recID,
		"lease":  "wrong-lease",
	})
	if !isErr {
		t.Fatalf("expected stale_lease error for mismatched lease")
	}

	// Mark done with matching lease + external ref
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "done",
		"id":     recID,
		"lease":  lease,
		"ref":    "https://tracker.example/issues/PROJ-77#comment-9",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("records done failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var doneDoc map[string]any
	_ = json.Unmarshal([]byte(txt), &doneDoc)
	if doneDoc["state"] != "done" || doneDoc["ref"] != "https://tracker.example/issues/PROJ-77#comment-9" {
		t.Fatalf("unexpected done record: %+v", doneDoc)
	}

	// Send second record and test next -> fail -> next -> skip
	_, isErr, _ = callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-beta",
		"marker":  "EVIDENCE",
		"subject": "No ticket record",
		"body":    "Diagnostic snapshot.",
		"record":  true,
	})
	if isErr {
		t.Fatalf("second recorded send failed")
	}
	txt, isErr, _ = callToolJSON(t, srv, env, "records", map[string]any{"action": "next"})
	if isErr {
		t.Fatalf("records next failed: %s", txt)
	}
	var nxt map[string]any
	_ = json.Unmarshal([]byte(txt), &nxt)
	id2 := nxt["id"].(string)
	lease2 := nxt["lease"].(string)

	_, isErr, _ = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "fail", "id": id2, "lease": lease2, "reason": "temporary outage",
	})
	if isErr {
		t.Fatalf("records fail errored unexpectedly")
	}
	txt, isErr, _ = callToolJSON(t, srv, env, "records", map[string]any{"action": "next"})
	if isErr {
		t.Fatalf("records next after fail errored: %s", txt)
	}
	_ = json.Unmarshal([]byte(txt), &nxt)
	txt, isErr, _ = callToolJSON(t, srv, env, "records", map[string]any{
		"action": "skip", "id": nxt["id"], "lease": nxt["lease"], "reason": "no ticket key",
	})
	if isErr || !strings.Contains(txt, `"skipped":true`) {
		t.Fatalf("records skip failed: isErr=%v txt=%s", isErr, txt)
	}
}

func TestSetupServiceUpdateCallbacksAndStatus(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)

	// Write onboarding.json and verify setup_status reads it cleanly.
	obBytes, _ := json.Marshal(map[string]any{
		"version":      version.Version,
		"wire_version": "2",
		"mode":         "local",
		"completed_at": "2026-01-01T00:00:00Z",
	})
	if err := os.WriteFile(filepath.Join(root, "onboarding.json"), obBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var calls []string
	srv := NewServer(ServerOptions{
		CWD: cwd,
		Env: env,
		SetupFn: func(_ context.Context, gotCWD string, _ map[string]string, args map[string]any) (any, error) {
			calls = append(calls, "setup:"+strVal(args["mode"]))
			return map[string]any{"ok": true, "mode": args["mode"], "cwd": gotCWD}, nil
		},
		ServiceControlFn: func(_ context.Context, _ string, _ map[string]string, args map[string]any) (any, error) {
			calls = append(calls, "service:"+strVal(args["action"]))
			return map[string]any{"ok": true, "action": args["action"]}, nil
		},
		ServiceLogsFn: func(_ context.Context, _ string, _ map[string]string, args map[string]any) (any, error) {
			calls = append(calls, "logs")
			return map[string]any{"lines": []string{"service ready"}, "limit": args["lines"]}, nil
		},
		UpdateCheckFn: func(_ context.Context, _ string, _ map[string]string, _ map[string]any) (any, error) {
			calls = append(calls, "update_check")
			return map[string]any{"update_available": false}, nil
		},
		UpdateApplyFn: func(_ context.Context, _ string, _ map[string]string, args map[string]any) (any, error) {
			calls = append(calls, "update_apply")
			return map[string]any{"applied": !boolArg(args["dry_run"]), "dry_run": boolArg(args["dry_run"])}, nil
		},
	})

	txt, isErr, rpcErr := callToolJSON(t, srv, env, "setup_status", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("setup_status failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var st map[string]any
	_ = json.Unmarshal([]byte(txt), &st)
	if st["onboarded"] != true || st["mode"] != "local" || st["ready"] != true || st["version"] != version.Version {
		t.Fatalf("unexpected setup_status: %+v", st)
	}
	if st["wire_codec"] != "auto" {
		t.Fatalf("expected setup_status wire_codec=auto, got %+v", st["wire_codec"])
	}
	gotWireVersions := strSliceFromAny(st["wire_versions"])
	if !slices.Equal(gotWireVersions, version.WireVersions) {
		t.Fatalf("setup_status wire_versions=%v, want %v", gotWireVersions, version.WireVersions)
	}

	// Invoke all callback-backed tools
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "setup_configure", map[string]any{
		"mode":          "external",
		"external_nats": "tls://nats.example.internal:4222",
		"token_env":     "NATS_AUTH_ENV",
		"wire_codec":    "protobuf-v2",
	})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"mode":"external"`) {
		t.Fatalf("setup_configure failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// Reject invalid wire_codec enum in setup_configure
	_, _, rpcErr = callToolJSON(t, srv, env, "setup_configure", map[string]any{
		"mode":       "local",
		"wire_codec": "msgpack",
	})
	if rpcErr == nil || rpcErr["code"] != buserr.MCPInvalidParams {
		t.Fatalf("expected -32602 for invalid setup_configure wire_codec, got %+v", rpcErr)
	}

	// Reject embedded credentials in external_nats
	badCredURL := "nats://" + "alice" + ":" + "notreal" + "@nats.example.internal:4222"
	_, isErr, _ = callToolJSON(t, srv, env, "setup_configure", map[string]any{
		"mode":          "external",
		"external_nats": badCredURL,
	})
	if !isErr {
		t.Fatalf("expected setup_configure to reject embedded URL credentials")
	}

	// Reject literal non-schema credential keys via additionalProperties=false
	_, _, rpcErr = callToolJSON(t, srv, env, "setup_configure", map[string]any{
		"mode":          "external",
		"pass" + "word": "literal-not-allowed",
	})
	if rpcErr == nil || rpcErr["code"] != buserr.MCPInvalidParams {
		t.Fatalf("expected -32602 for literal secret field, got %+v", rpcErr)
	}

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"service_control", map[string]any{"action": "restart", "port": 4222}},
		{"service_logs", map[string]any{"lines": 25}},
		{"update_check", map[string]any{}},
		{"update_apply", map[string]any{"dry_run": true, "force": false}},
	} {
		txt, isErr, rpcErr := callToolJSON(t, srv, env, tc.tool, tc.args)
		if rpcErr != nil || isErr {
			t.Fatalf("%s failed: isErr=%v rpcErr=%+v txt=%s", tc.tool, isErr, rpcErr, txt)
		}
	}
	wantCalls := []string{"setup:external", "service:restart", "logs", "update_check", "update_apply"}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("callback sequence mismatch: got %v want %v", calls, wantCalls)
	}

	// Nil callbacks return clear unavailable errors
	nilSrv := NewServer(ServerOptions{CWD: cwd, Env: env})
	for _, tool := range []string{"setup_configure", "service_logs", "update_check", "update_apply"} {
		txt, isErr, _ := callToolJSON(t, nilSrv, env, tool, map[string]any{})
		if !isErr || !strings.Contains(txt, "not enabled") {
			t.Fatalf("expected unavailable error for %s with nil callback, got isErr=%v txt=%s", tool, isErr, txt)
		}
	}
	txt, isErr, _ = callToolJSON(t, nilSrv, env, "service_control", map[string]any{"action": "start"})
	if !isErr || !strings.Contains(txt, "not enabled") {
		t.Fatalf("expected unavailable error for service_control with nil callback, got isErr=%v txt=%s", isErr, txt)
	}
}

func TestConfigExplainWaitRecoveryPauseCompact(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	// Write an untrusted .agent-bus.json in cwd to verify project_ignored reporting
	_ = os.WriteFile(filepath.Join(cwd, ".agent-bus.json"), []byte(`{"routes":["nats"],"poll_ms":2000}`), 0o600)

	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	// 1. config_explain
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "config_explain", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("config_explain failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var explained map[string]any
	_ = json.Unmarshal([]byte(txt), &explained)
	if explained["root"] != root {
		t.Fatalf("config_explain root mismatch: %+v", explained)
	}
	if explained["wire_codec"] != "auto" {
		t.Fatalf("config_explain wire_codec=%v, want auto", explained["wire_codec"])
	}
	if wv := strSliceFromAny(explained["wire_versions"]); !slices.Equal(wv, version.WireVersions) {
		t.Fatalf("config_explain wire_versions=%v, want %v", wv, version.WireVersions)
	}
	if pi, _ := explained["project_ignored"].([]any); len(pi) == 0 {
		t.Fatalf("expected project_ignored entries for untrusted .agent-bus.json, got %+v", explained)
	}

	// 2. wait timeout (clean timed_out=true, message=null, isError=false)
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "wait", map[string]any{"timeout_seconds": 0})
	if rpcErr != nil || isErr {
		t.Fatalf("wait timeout must not be an error: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var waitTO map[string]any
	_ = json.Unmarshal([]byte(txt), &waitTO)
	if waitTO["timed_out"] != true || waitTO["message"] != nil {
		t.Fatalf("expected timed_out=true and message=null, got %+v", waitTO)
	}

	// 3. wait match (delivers metadata without body)
	bcAlpha, err := bus.Open(context.Background(), bus.OpenOptions{CWD: cwd, Env: env, NeedProtocol: true})
	if err != nil {
		t.Fatal(err)
	}
	alphaAddr := bcAlpha.Endpoint
	_ = bcAlpha.Close()

	peerEnv := map[string]string{
		"HOME":                 env["HOME"],
		"XDG_CONFIG_HOME":      env["XDG_CONFIG_HOME"],
		"XDG_STATE_HOME":       env["XDG_STATE_HOME"],
		"AGENT_BUS_CONFIG":     env["AGENT_BUS_CONFIG"],
		"AGENT_BUS_ROOT":       env["AGENT_BUS_ROOT"],
		"AGENT_BUS_AGENT":      "agent-beta",
		"AGENT_BUS_HOST":       "codex",
		"AGENT_BUS_SESSION_ID": "beta-wait-sess",
	}
	go func() {
		time.Sleep(120 * time.Millisecond)
		bcBeta, oErr := bus.Open(context.Background(), bus.OpenOptions{CWD: cwd, Env: peerEnv, Agent: "agent-beta", NeedProtocol: true})
		if oErr != nil {
			return
		}
		_, _ = bcBeta.Send(context.Background(), bus.SendOptions{
			To: alphaAddr, Marker: "QUESTION", Subject: "PROJ-88 Wait Ping", Body: "secret-free body text", Needs: "answer",
		})
		_ = bcBeta.Close()
	}()

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "wait", map[string]any{
		"timeout_seconds": 3,
		"markers":         []any{"QUESTION"},
		"needs":           "answer",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("wait match failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var waitHit map[string]any
	_ = json.Unmarshal([]byte(txt), &waitHit)
	if waitHit["timed_out"] != false {
		t.Fatalf("expected timed_out=false, got %+v", waitHit)
	}
	msgMeta, _ := waitHit["message"].(map[string]any)
	if msgMeta == nil || msgMeta["subject"] != "PROJ-88 Wait Ping" || msgMeta["marker"] != "QUESTION" {
		t.Fatalf("unexpected wait metadata: %+v", msgMeta)
	}
	if _, hasBody := msgMeta["body"]; hasBody {
		t.Fatalf("wait metadata must omit body, got %+v", msgMeta)
	}

	// 4. adapter_pause / adapter_resume
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "adapter_pause", map[string]any{"adapter": "local", "reason": "maintenance"})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"paused":true`) {
		t.Fatalf("adapter_pause failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	_, isErr, _ = callToolJSON(t, srv, env, "send", map[string]any{
		"to": "agent-beta", "marker": "PROGRESS", "subject": "paused check",
	})
	if !isErr {
		t.Fatalf("expected send to fail while local adapter is paused")
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "adapter_resume", map[string]any{"adapter": "local"})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"paused":false`) {
		t.Fatalf("adapter_resume failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 5. retry / retry_acks
	_, isErr, _ = callToolJSON(t, srv, env, "retry", map[string]any{"submission_id": "missing-sub"})
	if !isErr {
		t.Fatalf("expected error retrying non-existent submission_id")
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "retry_acks", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("retry_acks failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 6. compact preview (default apply=false)
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "compact", map[string]any{"days": 7, "replay_days": 14})
	if rpcErr != nil || isErr {
		t.Fatalf("compact preview failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var cmp map[string]any
	_ = json.Unmarshal([]byte(txt), &cmp)
	if cmp["dry_run"] != true || cmp["applied"] != false || cmp["days"].(float64) != 7 || cmp["replay_days"].(float64) != 14 {
		t.Fatalf("unexpected compact preview result: %+v", cmp)
	}
}

func TestExtensionHealthRunAndDLQ(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	cfgBytes, _ := json.Marshal(map[string]any{
		"agent":  "agent-alpha",
		"root":   root,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
		"extensions": map[string]any{
			"demo": map[string]any{
				"type": "fake",
				"mode": "replicate",
			},
		},
		"protocol": map[string]any{
			"publishers": []string{"agent-alpha"},
		},
	})
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	txt, isErr, rpcErr := callToolJSON(t, srv, env, "extension_health", map[string]any{"name": "demo"})
	if rpcErr != nil || isErr {
		t.Fatalf("extension_health failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var h map[string]any
	_ = json.Unmarshal([]byte(txt), &h)
	if h["ok"] != true {
		t.Fatalf("expected extension_health ok=true, got %+v", h)
	}

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "extension_run", map[string]any{"name": "demo"})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"demo"`) {
		t.Fatalf("extension_run failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// Seed a dead-letter entry and test list -> replay -> purge
	store := extensions.NewFileExtensionStore(filepath.Join(root, "state"), false)
	seq := uint64(1)
	dlRec, err := extensions.NormalizeDeadLetter("demo", &extensions.BackboneEvent{
		Seq:  &seq,
		Kind: "post",
		TS:   "2026-01-01T00:00:00.000Z",
	}, buserr.New("network", "transient"), 1, "seq-1", "2026-01-01T00:00:01.000Z")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddDeadLetter(context.Background(), "demo", dlRec); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "extension_dlq", map[string]any{"action": "list", "name": "demo"})
	if rpcErr != nil || isErr {
		t.Fatalf("extension_dlq list failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var dlItems []map[string]any
	if err := json.Unmarshal([]byte(txt), &dlItems); err != nil || len(dlItems) != 1 {
		t.Fatalf("expected 1 DLQ item, got %s", txt)
	}

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "extension_dlq", map[string]any{"action": "replay", "name": "demo", "id": "seq-1"})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"replayed":1`) {
		t.Fatalf("extension_dlq replay failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// Re-seed and purge
	store = extensions.NewFileExtensionStore(filepath.Join(root, "state"), false)
	_, _ = store.AddDeadLetter(context.Background(), "demo", dlRec)
	_ = store.Close()

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "extension_dlq", map[string]any{"action": "purge", "name": "demo"})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"purged":1`) {
		t.Fatalf("extension_dlq purge failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
}

func TestEnrollSafeToolsFlow(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	env["AGENT_BUS_CREDENTIAL_DIR"] = filepath.Join(root, "creds")

	// Configure agent-alpha as an approver so we can drive the full out-of-band approve + accept cycle.
	cfgBytes, _ := json.Marshal(map[string]any{
		"agent":  "agent-alpha",
		"root":   root,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
		"registry": map[string]any{
			"approvers": []string{"agent-alpha"},
			"agents": map[string]any{
				"agent-alpha": map[string]any{"may_send": "*"},
			},
		},
	})
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	// 1. enroll_key returns ONLY public key and fingerprint (never private key)
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "enroll_key", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("enroll_key failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	if strings.Contains(txt, "PRIVATE KEY") || strings.Contains(txt, "private_key") {
		t.Fatalf("enroll_key must never expose private keys: %s", txt)
	}
	var keyOut map[string]any
	_ = json.Unmarshal([]byte(txt), &keyOut)
	approverFP, _ := keyOut["fingerprint"].(string)
	if len(strVal(keyOut["public_key"])) != 64 || approverFP == "" {
		t.Fatalf("unexpected enroll_key output: %+v", keyOut)
	}

	// 2. enroll_request for new agent-new produces valid agent-bus-enroll-request/2 line
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "enroll_request", map[string]any{
		"agent": "agent-new",
		"to":    "agent-alpha",
		"role":  "worker",
		"ttl":   "30m",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("enroll_request failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var reqOut map[string]any
	_ = json.Unmarshal([]byte(txt), &reqOut)
	reqLine := strVal(reqOut["request"])
	if !strings.HasPrefix(reqLine, "agent-bus-enroll-request/2 ") {
		t.Fatalf("expected agent-bus-enroll-request/2 prefix, got %q", reqLine)
	}
	parsedReq, err := enroll.DecodeRequest(reqLine)
	if err != nil || parsedReq.Agent != "agent-new" || parsedReq.To != "agent-alpha" {
		t.Fatalf("DecodeRequest failed: parsed=%+v err=%v", parsedReq, err)
	}
	reqWords := strVal(reqOut["words"])

	// 3. enroll_pending lists the local pending request
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "enroll_pending", map[string]any{"agent": "agent-new"})
	if rpcErr != nil || isErr {
		t.Fatalf("enroll_pending failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var pendOut map[string]any
	_ = json.Unmarshal([]byte(txt), &pendOut)
	if locals, _ := pendOut["local"].([]any); len(locals) != 1 {
		t.Fatalf("expected 1 local pending request, got %+v", pendOut)
	}

	// 4. Human/CLI approver issues a signed grant blob
	approverEnr, _, approverBC, err := openMCPEnroller(context.Background(), ServerOptions{CWD: cwd, Env: env}, env, "agent-alpha", false, true)
	if err != nil {
		t.Fatal(err)
	}
	postFalse := false
	grantRes, err := approverEnr.Approve(context.Background(), reqWords, enroll.ApproveOptions{
		Adapters:    []string{"local"},
		Role:        "worker",
		RequestBlob: &reqLine,
		Blob:        true,
		Post:        &postFalse,
	})
	_ = approverBC.Close()
	if err != nil {
		t.Fatalf("approver Approve failed: %v", err)
	}
	grantLine := strVal(grantRes["blob"])
	if !strings.HasPrefix(grantLine, "agent-bus-enroll-grant/2 ") {
		t.Fatalf("expected agent-bus-enroll-grant/2 line, got %q", grantLine)
	}

	// 5. enroll_accept rejects mismatched expected_approver_fingerprint
	_, isErr, _ = callToolJSON(t, srv, env, "enroll_accept", map[string]any{
		"agent":                         "agent-new",
		"grant":                         grantLine,
		"expected_approver_fingerprint": "wrong fingerprint words here",
	})
	if !isErr {
		t.Fatalf("expected enroll_accept to reject mismatched approver fingerprint")
	}

	// 6. enroll_accept verifies Ed25519 signature and unseals grant with matching fingerprint
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "enroll_accept", map[string]any{
		"agent":                         "agent-new",
		"grant":                         grantLine,
		"expected_approver_fingerprint": approverFP,
	})
	if rpcErr != nil || isErr {
		t.Fatalf("enroll_accept failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var accOut map[string]any
	_ = json.Unmarshal([]byte(txt), &accOut)
	if accOut["ok"] != true || accOut["agent"] != "agent-new" || accOut["approver"] != "agent-alpha" {
		t.Fatalf("unexpected enroll_accept output: %+v", accOut)
	}

	// 7. enroll_auto_status returns standing-approval status
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "enroll_auto_status", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("enroll_auto_status failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var autoSt map[string]any
	_ = json.Unmarshal([]byte(txt), &autoSt)
	if _, hasPaused := autoSt["paused"]; !hasPaused {
		t.Fatalf("expected paused key in enroll_auto_status: %+v", autoSt)
	}
}

func TestNatsGrantsAndProvisioning(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	// 1. Verify nats_grants across all 5 roles
	for _, tc := range []struct {
		args    map[string]any
		wantPub string
		wantSub string
	}{
		{
			args:    map[string]any{"role": "agent", "namespace": "team", "agent": "agent-alpha"},
			wantPub: "team.rpc." + natsutil.AgentToken("agent-alpha"),
			wantSub: "team.wake." + natsutil.AgentToken("agent-alpha"),
		},
		{
			args:    map[string]any{"role": "authority", "namespace": "team", "inbox_prefix": "_INBOX.auth"},
			wantPub: "$JS.API.STREAM.INFO.ABUS_team",
			wantSub: "team.rpc.*",
		},
		{
			args:    map[string]any{"role": "extension", "namespace": "team", "bridge": true, "agent": "agent-alpha"},
			wantPub: "$JS.API.STREAM.INFO.ABUS_team",
			wantSub: "team.events",
		},
		{
			args:    map[string]any{"role": "mailbox", "agent": "agent-alpha", "bucket": "CUSTOM_MB"},
			wantPub: "$KV." + natsutil.MailboxBuckets("CUSTOM_MB", "agent-alpha").Mailbox + ".>",
			wantSub: "_INBOX.agent-alpha.>",
		},
		{
			args:    map[string]any{"role": "directory", "bucket": "TEAM_IDS", "write": false, "inbox_prefix": "_INBOX.dir"},
			wantPub: "$JS.API.DIRECT.GET.KV_TEAM_IDS.>",
			wantSub: "_INBOX.dir.>",
		},
		{
			args:    map[string]any{"role": "reactions", "namespace": "team", "inbox_prefix": "_INBOX.react"},
			wantPub: "$KV.ABREACT_team.>",
			wantSub: "$KV.ABREACT_team.>",
		},
		{
			args:    map[string]any{"role": "reactions", "namespace": "team", "write": false, "inbox_prefix": "_INBOX.reactro"},
			wantPub: "$JS.API.DIRECT.GET.KV_ABREACT_team.>",
			wantSub: "_INBOX.reactro.>",
		},
		{
			args:    map[string]any{"role": "supervisor", "namespace": "team", "inbox_prefix": "_INBOX.sup"},
			wantPub: "$KV.ABEXT_STATE_team.>",
			wantSub: "team.ext.ctrl.*.*",
		},
		{
			args:    map[string]any{"role": "supervisor", "namespace": "team", "write": false, "inbox_prefix": "_INBOX.supro"},
			wantPub: "$JS.API.DIRECT.GET.KV_ABEXT_STATE_team.>",
			wantSub: "_INBOX.supro.>",
		},
	} {
		txt, isErr, rpcErr := callToolJSON(t, srv, env, "nats_grants", tc.args)
		if rpcErr != nil || isErr {
			t.Fatalf("nats_grants(%+v) failed: isErr=%v rpcErr=%+v txt=%s", tc.args, isErr, rpcErr, txt)
		}
		var out struct {
			Permissions natsutil.PermissionSet `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode nats_grants output: %v (%s)", err, txt)
		}
		if !slices.Contains(out.Permissions.Publish.Allow, tc.wantPub) || !slices.Contains(out.Permissions.Subscribe.Allow, tc.wantSub) {
			t.Fatalf("nats_grants(%+v) missing expected grants pub=%q sub=%q in %+v", tc.args, tc.wantPub, tc.wantSub, out.Permissions)
		}
	}

	// 1b. Auto-session identity (no static config.agent): nats_grants(role=agent|mailbox) without explicit agent arg
	// must automatically resolve the active session address instead of failing with "requires agent".
	autoCwd, _, autoEnv := setupMCPEnv(t)
	delete(autoEnv, "AGENT_BUS_AGENT")
	autoCfgBytes, _ := json.Marshal(map[string]any{
		"root":   autoEnv["AGENT_BUS_ROOT"],
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
	})
	if err := os.WriteFile(autoEnv["AGENT_BUS_CONFIG"], autoCfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	autoSrv := NewServer(ServerOptions{CWD: autoCwd, Env: autoEnv})
	for _, role := range []string{"agent", "mailbox"} {
		txt, isErr, rpcErr := callToolJSON(t, autoSrv, autoEnv, "nats_grants", map[string]any{"role": role})
		if rpcErr != nil || isErr {
			t.Fatalf("nats_grants(role=%s) with auto-session identity failed: isErr=%v rpcErr=%+v txt=%s", role, isErr, rpcErr, txt)
		}
		var out struct {
			Agent       string                 `json:"agent"`
			Permissions natsutil.PermissionSet `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode auto-session nats_grants(%s): %v (%s)", role, err, txt)
		}
		if out.Agent == "" || len(out.Permissions.Publish.Allow) == 0 {
			t.Fatalf("expected non-empty resolved agent and publish grants for role=%s, got %+v", role, out)
		}
	}

	// 2. Live nats_provision and nats_provision_mailbox against an ephemeral embedded JetStream server
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  filepath.Join(t.TempDir(), "js"),
		NoLog:     true,
		NoSigs:    true,
	})
	if err != nil {
		t.Fatalf("new embedded nats server: %v", err)
	}
	go ns.Start()
	defer ns.Shutdown()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatalf("embedded nats server not ready")
	}

	natsURL := fmt.Sprintf("nats://%s", ns.Addr().String())
	cfgBytes, _ := json.Marshal(map[string]any{
		"agent":  "agent-alpha",
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": "team",
			},
		},
	})
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	txt, isErr, rpcErr := callToolJSON(t, srv, env, "nats_provision", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("nats_provision failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var provOut map[string]any
	_ = json.Unmarshal([]byte(txt), &provOut)
	if provOut["event_stream"] != "ABUS_team" || provOut["nonce_stream"] != "ABNONCE_team" ||
		provOut["extension_registry_bucket"] != "ABEXT_REGISTRY_team" || provOut["extension_blobs_bucket"] != "ABEXT_BLOBS_team" ||
		provOut["extension_state_bucket"] != "ABEXT_STATE_team" || provOut["extension_leases_bucket"] != "ABEXT_LEASES_team" ||
		provOut["extension_checkpoint_bucket"] != "ABEXT_CHECKPOINT_team" || provOut["extension_dlq_bucket"] != "ABEXT_DLQ_team" {
		t.Fatalf("unexpected nats_provision result: %+v", provOut)
	}
	// Idempotent second call succeeds cleanly
	_, isErr, rpcErr = callToolJSON(t, srv, env, "nats_provision", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("idempotent nats_provision failed: isErr=%v rpcErr=%+v", isErr, rpcErr)
	}

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "nats_provision_mailbox", map[string]any{"agent": "agent-alpha"})
	if rpcErr != nil || isErr {
		t.Fatalf("nats_provision_mailbox failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	wantBuckets := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, "agent-alpha")
	if !strings.Contains(txt, wantBuckets.Mailbox) || !strings.Contains(txt, wantBuckets.Records) {
		t.Fatalf("unexpected nats_provision_mailbox output: %s", txt)
	}
}

func TestProtocolSwitchWireCodecAndRoutes(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	// Initialize publisher signing keys via protocol_init.
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "protocol_init", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_init failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 1. Switch fleet wire_codec to protobuf-v2 -> adds wire-protobuf-v2 capability.
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{
		"wire_codec": "protobuf-v2",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_switch wire_codec=protobuf-v2 failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var rec1 protocol.ActivationRecord
	if err := json.Unmarshal([]byte(txt), &rec1); err != nil {
		t.Fatalf("decode protocol_switch protobuf-v2 record: %v (%s)", err, txt)
	}
	if rec1.Bundle == nil || rec1.Bundle.WireCodec != protocol.WireCodecProtobufV2 {
		t.Fatalf("expected bundle wire_codec=%q, got %+v", protocol.WireCodecProtobufV2, rec1.Bundle)
	}
	if !slices.Contains(rec1.Bundle.Capabilities, protocol.CapWireProtobufV2) {
		t.Fatalf("expected capability %q in %v", protocol.CapWireProtobufV2, rec1.Bundle.Capabilities)
	}

	// 2. Switch fleet wire_codec to json-v1 -> removes wire-protobuf-v2 capability.
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{
		"wire_codec": "json-v1",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_switch wire_codec=json-v1 failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var rec2 protocol.ActivationRecord
	if err := json.Unmarshal([]byte(txt), &rec2); err != nil {
		t.Fatalf("decode protocol_switch json-v1 record: %v (%s)", err, txt)
	}
	if rec2.Bundle == nil || rec2.Bundle.WireCodec != protocol.WireCodecJSONV1 {
		t.Fatalf("expected bundle wire_codec=%q, got %+v", protocol.WireCodecJSONV1, rec2.Bundle)
	}
	if slices.Contains(rec2.Bundle.Capabilities, protocol.CapWireProtobufV2) {
		t.Fatalf("expected capability %q removed on json-v1, got %v", protocol.CapWireProtobufV2, rec2.Bundle.Capabilities)
	}

	// 3. Re-enable protobuf-v2 then clear_wire: true -> unsets wire_codec and removes capability.
	_, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{"wire_codec": "protobuf-v2"})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_switch re-enable protobuf-v2 failed: isErr=%v rpcErr=%+v", isErr, rpcErr)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{"clear_wire": true})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_switch clear_wire=true failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var rec3 protocol.ActivationRecord
	if err := json.Unmarshal([]byte(txt), &rec3); err != nil {
		t.Fatalf("decode protocol_switch clear_wire record: %v (%s)", err, txt)
	}
	if rec3.Bundle == nil || rec3.Bundle.WireCodec != "" {
		t.Fatalf("expected cleared bundle wire_codec, got %+v", rec3.Bundle)
	}
	if slices.Contains(rec3.Bundle.Capabilities, protocol.CapWireProtobufV2) {
		t.Fatalf("expected capability %q removed on clear_wire, got %v", protocol.CapWireProtobufV2, rec3.Bundle.Capabilities)
	}

	// 4. Schema rejects invalid wire_codec enum; handler rejects conflicting wire_codec + clear_wire.
	_, _, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{"wire_codec": "cbor-v9"})
	if rpcErr == nil || rpcErr["code"] != buserr.MCPInvalidParams {
		t.Fatalf("expected -32602 for invalid wire_codec, got %+v", rpcErr)
	}
	_, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{
		"wire_codec": "protobuf-v2",
		"clear_wire": true,
	})
	if rpcErr != nil || !isErr {
		t.Fatalf("expected usage error when passing both wire_codec and clear_wire")
	}

	// 5. Existing routes / clear route-switch behavior remains intact.
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{"routes": []any{"local"}})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_switch routes failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var recRoutes protocol.ActivationRecord
	_ = json.Unmarshal([]byte(txt), &recRoutes)
	if !slices.Equal(recRoutes.Bundle.Routes, []string{"local"}) {
		t.Fatalf("expected routes=[local], got %v", recRoutes.Bundle.Routes)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "protocol_switch", map[string]any{"clear": true})
	if rpcErr != nil || isErr {
		t.Fatalf("protocol_switch clear failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var recCleared protocol.ActivationRecord
	_ = json.Unmarshal([]byte(txt), &recCleared)
	if len(recCleared.Bundle.Routes) != 0 {
		t.Fatalf("expected cleared routes, got %v", recCleared.Bundle.Routes)
	}

	// 6. AGENT_BUS_WIRE_CODEC env override flows cleanly through config_explain and setup_status.
	overrideEnv := map[string]string{}
	for k, v := range env {
		overrideEnv[k] = v
	}
	overrideEnv["AGENT_BUS_WIRE_CODEC"] = "protobuf-v2"

	txt, isErr, rpcErr = callToolJSON(t, srv, overrideEnv, "config_explain", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("config_explain with AGENT_BUS_WIRE_CODEC failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var explained map[string]any
	_ = json.Unmarshal([]byte(txt), &explained)
	if explained["wire_codec"] != "protobuf-v2" {
		t.Fatalf("expected config_explain wire_codec=protobuf-v2, got %+v", explained["wire_codec"])
	}
	if wv := strSliceFromAny(explained["wire_versions"]); !slices.Equal(wv, version.WireVersions) {
		t.Fatalf("expected config_explain wire_versions=%v, got %v", version.WireVersions, wv)
	}

	txt, isErr, rpcErr = callToolJSON(t, srv, overrideEnv, "setup_status", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("setup_status with AGENT_BUS_WIRE_CODEC failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var st map[string]any
	_ = json.Unmarshal([]byte(txt), &st)
	if st["wire_codec"] != "protobuf-v2" {
		t.Fatalf("expected setup_status wire_codec=protobuf-v2, got %+v", st["wire_codec"])
	}
	if wv := strSliceFromAny(st["wire_versions"]); !slices.Equal(wv, version.WireVersions) {
		t.Fatalf("expected setup_status wire_versions=%v, got %v", version.WireVersions, wv)
	}
}

func TestMCPOperatorToolsPresenceAndRoomViewers(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "state")
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(home, 0o755)
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	_ = os.WriteFile(cfgPath, []byte(`{"root":"`+filepath.ToSlash(root)+`","routes":["local"],"adapters":{"local":{"dir":"`+filepath.ToSlash(filepath.Join(root, "local"))+`"}}}`), 0o600)

	gitCfgPath := filepath.Join(tmp, "gitconfig")
	if err := os.WriteFile(gitCfgPath, []byte("[user]\n\tname = Morgan Human\n\temail = morgan@example.com\n"), 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}

	env := map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"AGENT_BUS_CONFIG":    cfgPath,
		"GIT_CONFIG_GLOBAL":   gitCfgPath,
		"GIT_CONFIG_NOSYSTEM": "1",
	}

	srv := NewServer(ServerOptions{CWD: tmp, Env: env})

	// 1. identity_set_operator with from_git=true (email NOT shared by default).
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "identity_set_operator", map[string]any{"from_git": true})
	if rpcErr != nil || isErr {
		t.Fatalf("identity_set_operator failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var setOut map[string]any
	_ = json.Unmarshal([]byte(txt), &setOut)
	opOut, _ := setOut["operator"].(map[string]any)
	if opOut["handle"] != "morgan-human" || opOut["name"] != "Morgan Human" {
		t.Fatalf("unexpected operator from git: %+v", opOut)
	}
	if _, hasEmail := opOut["email"]; hasEmail {
		t.Fatalf("expected email omitted unless share_email=true, got %+v", opOut)
	}

	// 2. Ensure agent session + create room, then register operator session viewing the room.
	agentEnv := map[string]string{}
	for k, v := range env {
		agentEnv[k] = v
	}
	agentEnv["AGENT_BUS_AGENT"] = "mcp-agent-a"
	txt, isErr, rpcErr = callToolJSON(t, srv, agentEnv, "identity_ensure", map[string]any{})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"handle":"morgan-human"`) {
		t.Fatalf("expected agent identity_ensure to carry operator attribution: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, agentEnv, "room_create", map[string]any{"room": "mcp-ops", "purpose": "Operator presence test"})
	if rpcErr != nil || isErr {
		t.Fatalf("room_create failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	txt, isErr, rpcErr = callToolJSON(t, srv, env, "identity_set_presence", map[string]any{
		"actor_kind":   "operator",
		"presence":     "viewing",
		"viewing_room": "mcp-ops",
	})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"actor_kind":"operator"`) || !strings.Contains(txt, `"viewing_room":"mcp-ops"`) {
		t.Fatalf("identity_set_presence failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 3. room_viewers returns Morgan without adding to room members; identity_list filters by actor_kind/operator/viewing_room.
	txt, isErr, rpcErr = callToolJSON(t, srv, agentEnv, "room_viewers", map[string]any{"room": "mcp-ops"})
	if rpcErr != nil || isErr || !strings.Contains(txt, `"handle":"morgan-human"`) {
		t.Fatalf("room_viewers failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "identity_list", map[string]any{
		"actor_kind":   "operator",
		"operator":     "morgan-human",
		"viewing_room": "mcp-ops",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("identity_list filtered failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var listOut []map[string]any
	if err := json.Unmarshal([]byte(txt), &listOut); err != nil || len(listOut) != 1 || listOut[0]["actor_kind"] != "operator" {
		t.Fatalf("expected 1 operator entry from identity_list, got %s", txt)
	}
}

func TestMCPAdapterPauseResumeOverNatsWithoutConfiguredAgent(t *testing.T) {
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("nats NewServer: %v", err)
	}
	go ns.Start()
	defer ns.Shutdown()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats not ready")
	}

	authCtx, authCancel := context.WithCancel(context.Background())
	defer authCancel()
	authCC := natsutil.ClientConfig{Servers: []string{ns.ClientURL()}, Namespace: "mcppause", Provision: true}
	authJS, err := natsutil.OpenJetStream(authCtx, authCC, nil)
	if err != nil {
		t.Fatalf("open authority JS: %v", err)
	}
	defer authJS.Close()
	authDir, err := identity.OpenNatsDirectory(authCtx, authCC, nil)
	if err != nil {
		t.Fatalf("open authority dir: %v", err)
	}
	defer func() { _ = authDir.Close() }()
	readyCh := make(chan struct{})
	authSrv, err := authority.New(authJS, authority.Options{
		Client:    authCC,
		Directory: authDir,
		Provision: true,
		OnReady:   func() { close(readyCh) },
	})
	if err != nil {
		t.Fatalf("authority.New: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = authSrv.Serve(authCtx)
	}()
	select {
	case <-readyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("authority did not become ready")
	}
	defer func() {
		authCancel()
		<-serveDone
	}()

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	doc := map[string]any{
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{ns.ClientURL()},
				"namespace": "mcppause",
				"provision": true,
			},
		},
		"directory": map[string]any{
			"type":      "nats",
			"servers":   []string{ns.ClientURL()},
			"namespace": "mcppause",
			"provision": true,
		},
		"mailbox": map[string]any{
			"type":      "nats",
			"servers":   []string{ns.ClientURL()},
			"namespace": "mcppause",
			"provision": true,
		},
	}
	rawCfg, _ := json.MarshalIndent(doc, "", "  ")
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)

	// Explicitly omit AGENT_BUS_AGENT so mailbox bucket derives from session identity.
	env := map[string]string{
		"HOME":             home,
		"XDG_CONFIG_HOME":  filepath.Join(home, ".config"),
		"AGENT_BUS_CONFIG": cfgPath,
		"AGENT_BUS_HOST":   "codex",
	}
	srv := NewServer(ServerOptions{CWD: tmp, Env: env})

	txt, isErr, rpcErr := callToolJSON(t, srv, env, "identity_ensure", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("identity_ensure failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var idMap map[string]any
	_ = json.Unmarshal([]byte(txt), &idMap)
	selfAddr, _ := idMap["address"].(string)

	// 1. adapter_pause nats must block subsequent send and appear in status.
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "adapter_pause", map[string]any{"adapter": "nats", "reason": "mcp-kill-switch"})
	if rpcErr != nil || isErr {
		t.Fatalf("adapter_pause nats failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "send", map[string]any{
		"to":      selfAddr,
		"marker":  "PROGRESS",
		"subject": "blocked-mcp",
		"body":    "must not deliver",
	})
	if !isErr || !strings.Contains(txt, "route nats is paused") {
		t.Fatalf("expected MCP send while nats paused to return 'route nats is paused', isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 2. adapter_resume nats unblocks send.
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "adapter_resume", map[string]any{"adapter": "nats"})
	if rpcErr != nil || isErr {
		t.Fatalf("adapter_resume nats failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "send", map[string]any{
		"to":      selfAddr,
		"marker":  "PROGRESS",
		"subject": "unblocked-mcp",
		"body":    "succeeds after resume",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("expected MCP send after resume to succeed, isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 3. adapter_pause ALL / adapter_resume ALL works cleanly and surfaces structured paused.ALL metadata in status.
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "adapter_pause", map[string]any{"adapter": "ALL", "reason": "global-halt"})
	if rpcErr != nil || isErr {
		t.Fatalf("adapter_pause ALL failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "status", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("status after adapter_pause ALL failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	var stAll map[string]any
	_ = json.Unmarshal([]byte(txt), &stAll)
	if stAll["paused_all"] != true {
		t.Fatalf("expected status paused_all=true, got %s", txt)
	}
	if pMap, _ := stAll["paused"].(map[string]any); pMap == nil || pMap["ALL"] == nil {
		t.Fatalf("expected status paused.ALL metadata, got %s", txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "send", map[string]any{
		"to":      selfAddr,
		"marker":  "PROGRESS",
		"subject": "blocked-all-mcp",
		"body":    "must not deliver",
	})
	if !isErr || !strings.Contains(txt, "route nats is paused") {
		t.Fatalf("expected MCP send while ALL paused to fail with 'route nats is paused', isErr=%v txt=%s", isErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, env, "adapter_resume", map[string]any{"adapter": "ALL"})
	if rpcErr != nil || isErr {
		t.Fatalf("adapter_resume ALL failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}

	// 4. Read-only UI viewer calling status/room_list with no_register=true registers 0 directory sessions.
	viewerEnv := map[string]string{
		"HOME":             home,
		"XDG_CONFIG_HOME":  filepath.Join(home, ".config"),
		"AGENT_BUS_CONFIG": cfgPath,
		"AGENT_BUS_HOST":   "passive-ui",
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, viewerEnv, "status", map[string]any{"no_register": true})
	if rpcErr != nil || isErr {
		t.Fatalf("status(no_register=true) failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, viewerEnv, "room_list", map[string]any{"no_register": true})
	if rpcErr != nil || isErr {
		t.Fatalf("room_list(no_register=true) failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	txt, isErr, rpcErr = callToolJSON(t, srv, viewerEnv, "identity_list", map[string]any{})
	if rpcErr != nil || isErr {
		t.Fatalf("identity_list failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
	}
	if strings.Contains(txt, "passive-ui") {
		t.Fatalf("expected no_register=true viewer NOT to register in identity_list, got %s", txt)
	}
}

func TestMCPInboxChronologicalOrdering(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})

	t1, isErr, rpcErr := callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-alpha",
		"marker":  "PROGRESS",
		"subject": "mcp-ord-1",
		"body":    "Earlier info message",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("send 1 failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, t1)
	}
	var r1 map[string]any
	_ = json.Unmarshal([]byte(t1), &r1)
	idInfo, _ := r1["envelope"].(map[string]any)["id"].(string)

	t2, isErr, rpcErr := callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-alpha",
		"marker":  "QUESTION",
		"needs":   "answer",
		"subject": "mcp-ord-2",
		"body":    "Later actionable message",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("send 2 failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, t2)
	}
	var r2 map[string]any
	_ = json.Unmarshal([]byte(t2), &r2)
	idAct, _ := r2["envelope"].(map[string]any)["id"].(string)

	// Default priority order: QUESTION before PROGRESS
	priTxt, isErr, rpcErr := callToolJSON(t, srv, env, "inbox", map[string]any{"peek": true, "metadata_only": true})
	if rpcErr != nil || isErr {
		t.Fatalf("priority inbox failed: %s", priTxt)
	}
	var priRows []map[string]any
	_ = json.Unmarshal([]byte(priTxt), &priRows)
	if len(priRows) < 2 || priRows[0]["id"] != idAct || priRows[1]["id"] != idInfo {
		t.Fatalf("expected priority order [%s, %s], got %s", idAct, idInfo, priTxt)
	}

	// Chronological order: earlier PROGRESS before later QUESTION
	chrTxt, isErr, rpcErr := callToolJSON(t, srv, env, "inbox", map[string]any{"peek": true, "metadata_only": true, "chronological": true})
	if rpcErr != nil || isErr {
		t.Fatalf("chronological inbox failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, chrTxt)
	}
	var chrRows []map[string]any
	_ = json.Unmarshal([]byte(chrTxt), &chrRows)
	if len(chrRows) < 2 || chrRows[0]["id"] != idInfo || chrRows[1]["id"] != idAct {
		t.Fatalf("expected chronological order [%s, %s], got %s", idInfo, idAct, chrTxt)
	}

	// Use the console's JSON-RPC inputs. The tool schema validates both calls.
	_, isErr, rpcErr = callToolJSON(t, srv, env, "send", map[string]any{
		"to": "agent-alpha", "marker": "PROGRESS", "subject": "Latest update", "body": "New information",
	})
	if isErr || rpcErr != nil {
		t.Fatalf("send latest failed: %v", rpcErr)
	}
	txt, isErr, rpcErr := callToolJSON(t, srv, env, "inbox", map[string]any{
		"all": true, "peek": true, "latest": true, "limit": 2,
	})
	var page []envelope.Envelope
	if isErr || rpcErr != nil || json.Unmarshal([]byte(txt), &page) != nil || len(page) != 2 ||
		page[0].ID != idAct || page[1].Subject != "Latest update" {
		t.Fatalf("latest inbox page: %s %v", txt, rpcErr)
	}
}

func TestMCPExtensionSupervisorTools(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	defer ns.Shutdown()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats not ready")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := natsutil.ClientConfig{Servers: []string{ns.ClientURL()}, Namespace: "mcpsup", Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cc, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	if _, _, err := js.ProvisionNamespaceStreams(ctx, "mcpsup"); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ProvisionExtensionBuckets("mcpsup"); err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	rawCfg, _ := json.MarshalIndent(map[string]any{
		"agent":  "agent-alpha",
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{ns.ClientURL()},
				"namespace": "mcpsup",
				"provision": true,
			},
		},
	}, "", "  ")
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)
	env := map[string]string{
		"HOME":             home,
		"XDG_CONFIG_HOME":  filepath.Join(home, ".config"),
		"AGENT_BUS_CONFIG": cfgPath,
		"AGENT_BUS_ROOT":   root,
		"PATH":             os.Getenv("PATH"),
	}

	sup, err := extensions.NewExtensionSupervisor(ctx, extensions.SupervisorOptions{
		SupervisorID:       "mcp-sup-1",
		JS:                 js,
		NatsConfig:         cc,
		Env:                env,
		StateDir:           filepath.Join(root, "state"),
		LeaseTTL:           3 * time.Second,
		LeaseRenewInterval: 1 * time.Second,
		ReconcileInterval:  200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Close(context.Background()) }()

	// Seed a real JSON-RPC Node extension directly into ABEXT_REGISTRY_mcpsup + ABEXT_BLOBS_mcpsup.
	workerSrc := []byte(`
import readline from "node:readline";
process.stderr.write("mcp-sup-worker started safely\n");
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { tap: true, rooms: true } } }) + "\n");
  } else if (req.method === "shutdown") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
    process.exit(0);
  } else {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
  }
});
`)
	var tarBuf bytes.Buffer
	gz := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "scripts/ext.mjs", Mode: 0o644, Size: int64(len(workerSrc))})
	_, _ = tw.Write(workerSrc)
	_ = tw.Close()
	_ = gz.Close()
	tarBytes := tarBuf.Bytes()
	tarSum := fmt.Sprintf("%x", sha256.Sum256(tarBytes))
	epSum := fmt.Sprintf("%x", sha256.Sum256(workerSrc))

	pkgStore, err := extensions.NewNatsPackageStoreWithClient(js, "mcpsup")
	if err != nil {
		t.Fatal(err)
	}
	if err := pkgStore.PutPackage(ctx, &extensions.InstalledExtensionRecord{
		SchemaVersion:    2,
		Name:             "mcp-sup-ext",
		Version:          "0.1.0",
		Repository:       "example/mcp-sup-ext",
		ReleaseTag:       "v0.1.0",
		BlobKey:          extensions.PackageBlobKey("mcp-sup-ext", "0.1.0", tarSum),
		TarballSHA256:    tarSum,
		EntrypointSHA256: epSum,
		Enabled:          true,
		Mode:             extensions.ModeTap,
		Manifest: extensions.ExtensionManifest{
			SchemaVersion:   2,
			Name:            "mcp-sup-ext",
			Version:         "0.1.0",
			ProtocolVersion: extensions.SubprocessProtocolVersion,
			Repository:      "example/mcp-sup-ext",
			ReleaseTag:      "v0.1.0",
			Type:            "subprocess",
			DefaultMode:     extensions.ModeTap,
			Runtime: extensions.ExtensionRuntimeSpec{
				Kind:       "subprocess",
				Command:    "node",
				MinVersion: "18.0.0",
				Entrypoint: "scripts/ext.mjs",
			},
			Capabilities: extensions.Capabilities{Tap: true, Rooms: true},
			Artifact:     extensions.ExtensionArtifactSpec{Filename: "mcp-sup-ext.tar.gz", SHA256: tarSum, EntrypointSHA256: epSum},
		},
	}, tarBytes); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(ServerOptions{CWD: tmp, Env: env})

	// 1. Poll extension_supervisor_status until mcp-sup-ext reaches ready!
	deadline := time.Now().Add(10 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		txt, isErr, rpcErr := callToolJSON(t, srv, env, "extension_supervisor_status", map[string]any{})
		if rpcErr == nil && !isErr && strings.Contains(txt, `"fsm_state":"ready"`) && strings.Contains(txt, `"mcp-sup-1"`) {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("expected extension_supervisor_status to report mcp-sup-ext ready")
	}

	// 2. extension_logs fetches scrubbed stderr ring buffer via Control Bus RPC.
	logsTxt, isErr, rpcErr := callToolJSON(t, srv, env, "extension_logs", map[string]any{"name": "mcp-sup-ext", "lines": 20})
	if rpcErr != nil || isErr || !strings.Contains(logsTxt, "mcp-sup-worker started safely") {
		t.Fatalf("unexpected extension_logs output: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, logsTxt)
	}

	// 3. extension_update_config updates rooms/markers live in ABEXT_REGISTRY_mcpsup.
	updTxt, isErr, rpcErr := callToolJSON(t, srv, env, "extension_update_config", map[string]any{
		"name":    "mcp-sup-ext",
		"rooms":   []any{"ops-*"},
		"markers": []any{"HANDOFF"},
	})
	if rpcErr != nil || isErr || !strings.Contains(updTxt, "ops-*") || !strings.Contains(updTxt, "HANDOFF") {
		t.Fatalf("unexpected extension_update_config output: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, updTxt)
	}

	// 4. extension_restart & extension_unquarantine return ok=true via Control Bus RPC.
	rstTxt, isErr, rpcErr := callToolJSON(t, srv, env, "extension_restart", map[string]any{"name": "mcp-sup-ext"})
	if rpcErr != nil || isErr || !strings.Contains(rstTxt, `"action":"restart"`) {
		t.Fatalf("unexpected extension_restart output: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, rstTxt)
	}
	unqTxt, isErr, rpcErr := callToolJSON(t, srv, env, "extension_unquarantine", map[string]any{"name": "mcp-sup-ext"})
	if rpcErr != nil || isErr || !strings.Contains(unqTxt, `"action":"unquarantine"`) {
		t.Fatalf("unexpected extension_unquarantine output: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, unqTxt)
	}

	// 5. Remote client with empty state dir AND no node on PATH queries supervised extension health & JetStream DLQ!
	buckets, _ := natsutil.ExtensionPackageBuckets("mcpsup")
	kvStore, err := extensions.NewKVExtensionStore(ctx, extensions.KVStoreOptions{
		Client:       js,
		ClientConfig: cc,
		Env:          env,
		Bucket:       buckets.Checkpoint,
		DLQBucket:    buckets.DLQ,
		Prefix:       "ext",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kvStore.Close() }()
	seq7 := uint64(7)
	rec1, err := extensions.NormalizeDeadLetter("mcp-sup-ext", &extensions.BackboneEvent{Seq: &seq7, Kind: "post", Source: "nats"}, buserr.New("network", "transient_sink_error"), 1, "dlq-sup-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kvStore.AddDeadLetter(ctx, "mcp-sup-ext", rec1); err != nil {
		t.Fatal(err)
	}

	remoteRoot := filepath.Join(tmp, "remote-empty-root")
	remoteCfgPath := filepath.Join(tmp, "remote-config.json")
	remoteRawCfg, _ := json.MarshalIndent(map[string]any{
		"agent":  "agent-remote-ui",
		"root":   remoteRoot,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{ns.ClientURL()},
				"namespace": "mcpsup",
				"provision": false,
			},
		},
	}, "", "  ")
	_ = os.WriteFile(remoteCfgPath, remoteRawCfg, 0o600)
	remoteEnv := map[string]string{
		"HOME":             filepath.Join(tmp, "remote-home"),
		"XDG_CONFIG_HOME":  filepath.Join(tmp, "remote-home", ".config"),
		"AGENT_BUS_CONFIG": remoteCfgPath,
		"AGENT_BUS_ROOT":   remoteRoot,
		"PATH":             "/nonexistent-no-node-dir",
	}
	remoteSrv := NewServer(ServerOptions{CWD: tmp, Env: remoteEnv})

	// 5a. Remote extension_health MUST query the live ExtensionSupervisor Control Bus RPC (no local node needed!).
	hTxt, isErr, rpcErr := callToolJSON(t, remoteSrv, remoteEnv, "extension_health", map[string]any{"name": "mcp-sup-ext"})
	if rpcErr != nil || isErr {
		t.Fatalf("remote extension_health failed (must delegate to supervisor Control Bus RPC): isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, hTxt)
	}
	var hMap map[string]any
	_ = json.Unmarshal([]byte(hTxt), &hMap)
	if hMap["ok"] != true || hMap["source"] != "supervisor" || hMap["supervisor_id"] != "mcp-sup-1" {
		t.Fatalf("expected remote extension_health ok=true source=supervisor supervisor_id=mcp-sup-1, got %s", hTxt)
	}

	// 5b. Remote extension_dlq list (with NO name filter) MUST return the JetStream ABEXT_DLQ entry!
	dlqListTxt, isErr, rpcErr := callToolJSON(t, remoteSrv, remoteEnv, "extension_dlq", map[string]any{"action": "list"})
	if rpcErr != nil || isErr || !strings.Contains(dlqListTxt, "dlq-sup-1") {
		t.Fatalf("remote extension_dlq list missed JetStream ABEXT_DLQ entry: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, dlqListTxt)
	}

	// 5c. Remote extension_dlq replay MUST delegate via live supervisor Control Bus RPC (no local node needed!).
	replayTxt, isErr, rpcErr := callToolJSON(t, remoteSrv, remoteEnv, "extension_dlq", map[string]any{"action": "replay", "name": "mcp-sup-ext", "id": "dlq-sup-1"})
	if rpcErr != nil || isErr {
		t.Fatalf("remote extension_dlq replay failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, replayTxt)
	}

	// 5d. Seed another DLQ item and verify remote extension_dlq purge clears ABEXT_DLQ cleanly!
	seq8 := uint64(8)
	rec2, _ := extensions.NormalizeDeadLetter("mcp-sup-ext", &extensions.BackboneEvent{Seq: &seq8, Kind: "post", Source: "nats"}, buserr.New("network", "to_be_purged"), 1, "dlq-sup-2", "")
	_, _ = kvStore.AddDeadLetter(ctx, "mcp-sup-ext", rec2)
	purgeTxt, isErr, rpcErr := callToolJSON(t, remoteSrv, remoteEnv, "extension_dlq", map[string]any{"action": "purge", "name": "mcp-sup-ext"})
	if rpcErr != nil || isErr {
		t.Fatalf("remote extension_dlq purge failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, purgeTxt)
	}
	var purgeMap map[string]any
	_ = json.Unmarshal([]byte(purgeTxt), &purgeMap)
	if n, _ := purgeMap["purged"].(float64); n < 1 {
		t.Fatalf("expected remote extension_dlq purge >= 1, got %s", purgeTxt)
	}
	afterListTxt, _, _ := callToolJSON(t, remoteSrv, remoteEnv, "extension_dlq", map[string]any{"action": "list", "name": "mcp-sup-ext"})
	if strings.Contains(afterListTxt, "dlq-sup-2") {
		t.Fatalf("expected dlq-sup-2 purged from ABEXT_DLQ, still got %s", afterListTxt)
	}
}

func TestMCPReactionsSelfReplyAndNativeInstructions(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd})

	// 1. Initialize instructions MUST teach native threading (reply), reactions (react), and ISO 24495-1:2023 Plain English automatically.
	initResp := srv.HandleRequest(context.Background(), RPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params:  map[string]any{"protocolVersion": "2025-11-25"},
	}, env, nil)
	instr, _ := initResp["result"].(map[string]any)["instructions"].(string)
	for _, needle := range []string{"reply", "reply_to", "react", "unreact", "reactions", "eyes", "thumbsup", "white_check_mark", "ISO 24495-1:2023", "Plain English", "max 25 words"} {
		if !strings.Contains(instr, needle) {
			t.Fatalf("expected readyInstructions to include %q, got %q", needle, instr)
		}
	}

	// 1b. MCP send enforces ISO 24495-1:2023 Plain English and rejects bureaucratic jargon with plain_language_violation.
	badSendTxt, isErr, rpcErr := callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-beta",
		"marker":  "PROGRESS",
		"subject": "Status update",
		"body":    "We will utilize this endpoint in order to facilitate deployment prior to release.",
	})
	if rpcErr == nil && !isErr {
		t.Fatalf("expected MCP send jargon rejection, got success: %s", badSendTxt)
	}
	if !strings.Contains(badSendTxt, "ISO 24495-1:2023") && (rpcErr == nil || !strings.Contains(fmt.Sprint(rpcErr["message"]), "ISO 24495-1:2023")) {
		t.Fatalf("expected ISO 24495-1:2023 guidance in error, got txt=%s rpcErr=%+v", badSendTxt, rpcErr)
	}

	// 2. Verify reactions tool has readOnlyHint=true and send a top-level message.
	listResp := srv.HandleRequest(context.Background(), RPCRequest{JSONRPC: "2.0", ID: 2, Method: "tools/list"}, env, nil)
	tools := listResp["result"].(map[string]any)["tools"].([]ToolDef)
	foundReact, foundUnreact, foundReactions := false, false, false
	for _, td := range tools {
		switch td.Name {
		case "react":
			foundReact = true
		case "unreact":
			foundUnreact = true
		case "reactions":
			foundReactions = true
			if td.Annotations["readOnlyHint"] != true {
				t.Fatalf("reactions tool expected readOnlyHint=true, got %+v", td.Annotations)
			}
		}
	}
	if !foundReact || !foundUnreact || !foundReactions {
		t.Fatalf("expected react/unreact/reactions MCP tools registered (got %v/%v/%v)", foundReact, foundUnreact, foundReactions)
	}

	sendTxt, isErr, rpcErr := callToolJSON(t, srv, env, "send", map[string]any{
		"to":      "agent-beta",
		"marker":  "PROGRESS",
		"subject": "Thread root check",
		"body":    "Initial update",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("send failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, sendTxt)
	}
	var sendMap map[string]any
	_ = json.Unmarshal([]byte(sendTxt), &sendMap)
	rootEnv, _ := sendMap["envelope"].(map[string]any)
	rootID, _ := rootEnv["id"].(string)
	rootThread, _ := rootEnv["thread"].(string)
	if rootID == "" || rootThread == "" {
		t.Fatalf("expected root envelope id and thread, got %s", sendTxt)
	}

	// 3. Self-authored threaded reply via outbox fallback preserves thread + reply_to + recipient!
	replyTxt, isErr, rpcErr := callToolJSON(t, srv, env, "reply", map[string]any{
		"id":     rootID[:8],
		"body":   "Threaded follow-up on my own message",
		"marker": "PROGRESS",
		"refs":   []any{"doc:thread-check"},
	})
	if rpcErr != nil || isErr {
		t.Fatalf("self-reply failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, replyTxt)
	}
	var replyMap map[string]any
	_ = json.Unmarshal([]byte(replyTxt), &replyMap)
	rEnv, _ := replyMap["envelope"].(map[string]any)
	if rEnv["reply_to"] != rootID || rEnv["thread"] != rootThread || rEnv["to"] != "agent-beta" {
		t.Fatalf("expected reply to preserve reply_to=%s thread=%s to=agent-beta, got %+v", rootID, rootThread, rEnv)
	}

	// 4. React with Unicode + duplicate shortcode alias -> idempotent & zero inbox pollution!
	react1Txt, isErr, rpcErr := callToolJSON(t, srv, env, "react", map[string]any{"id": rootID[:8], "emoji": "👍"})
	if rpcErr != nil || isErr {
		t.Fatalf("react 1 failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, react1Txt)
	}
	var r1 map[string]any
	_ = json.Unmarshal([]byte(react1Txt), &r1)
	if r1["added"] != true || r1["emoji"] != "thumbsup" || r1["unicode"] != "👍" || r1["target_id"] != rootID {
		t.Fatalf("unexpected react 1 payload: %s", react1Txt)
	}

	reactDupTxt, isErr, rpcErr := callToolJSON(t, srv, env, "react", map[string]any{"id": rootID, "emoji": ":+1:"})
	if rpcErr != nil || isErr {
		t.Fatalf("react dup failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, reactDupTxt)
	}
	var rDup map[string]any
	_ = json.Unmarshal([]byte(reactDupTxt), &rDup)
	if rDup["added"] != false {
		t.Fatalf("expected duplicate react to be idempotent added=false, got %s", reactDupTxt)
	}

	// Verify passive read-only reactions query works and returns count=1.
	listTxt, isErr, rpcErr := callToolJSON(t, srv, env, "reactions", map[string]any{"id": rootID, "no_register": true})
	if rpcErr != nil || isErr || !strings.Contains(listTxt, `"emoji":"thumbsup"`) || !strings.Contains(listTxt, `"total":1`) {
		t.Fatalf("unexpected reactions list output: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, listTxt)
	}

	// Verify reactions NEVER pollute inbox unread!
	inboxTxt, isErr, rpcErr := callToolJSON(t, srv, env, "inbox", map[string]any{"peek": true})
	if rpcErr != nil || isErr || strings.TrimSpace(inboxTxt) != "[]" {
		t.Fatalf("expected reactions not to pollute inbox, got %s", inboxTxt)
	}

	// Unreact removes cleanly.
	unreactTxt, isErr, rpcErr := callToolJSON(t, srv, env, "unreact", map[string]any{"id": rootID, "emoji": "thumbsup"})
	if rpcErr != nil || isErr {
		t.Fatalf("unreact failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, unreactTxt)
	}
	var ur map[string]any
	_ = json.Unmarshal([]byte(unreactTxt), &ur)
	if ur["removed"] != true {
		t.Fatalf("expected removed=true, got %s", unreactTxt)
	}
}
