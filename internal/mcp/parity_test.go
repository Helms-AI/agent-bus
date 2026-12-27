package mcp

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/invitation"
)

// Discover accepted commands from dispatch, including aliases absent from --help.
// This never starts a service, opens a broker or executes an operator command.
func cliDispatch(t *testing.T, path, function, selector string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	verbs := make(map[string]bool)
	add := func(expr ast.Expr) {
		literal, ok := expr.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			t.Fatalf("unrecognized command in %s, update the parity check", function)
		}
		value, err := strconv.Unquote(literal.Value)
		if err != nil {
			t.Fatal(err)
		}
		verbs[value] = true
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != function {
			continue
		}
		for node := range ast.Preorder(fn.Body) {
			switch n := node.(type) {
			case *ast.SwitchStmt:
				if n.Tag != nil && types.ExprString(n.Tag) == selector {
					for _, clause := range n.Body.List {
						for _, expr := range clause.(*ast.CaseClause).List {
							add(expr)
						}
					}
				}
			case *ast.BinaryExpr:
				// Invite, config and the enrollment template use guard clauses.
				if (n.Op == token.EQL || n.Op == token.NEQ) && types.ExprString(n.X) == selector {
					add(n.Y)
				}
			}
		}
	}
	if len(verbs) == 0 {
		t.Fatalf("no commands discovered in %s.%s for %s", path, function, selector)
	}
	return slices.Sorted(maps.Keys(verbs))
}

func TestCLIParity(t *testing.T) {
	server := NewServer(ServerOptions{CWD: t.TempDir()})
	type dispatch struct{ path, function, selector string }
	groups := map[string]dispatch{
		"config":        {"../cli/commands_core.go", "cmdConfig", "rest[0]"},
		"invite":        {"../cli/commands_invite.go", "cmdInvite", "args[0]"},
		"live":          {"../cli/commands_live.go", "cmdLive", "verb"},
		"identity":      {"../cli/commands_identity.go", "cmdIdentity", "sub"},
		"room":          {"../cli/commands_room_records.go", "cmdRoom", "sub"},
		"records":       {"../cli/commands_room_records.go", "cmdRecords", "sub"},
		"protocol":      {"../cli/commands_protocol.go", "cmdProtocol", "sub"},
		"enroll":        {"../cli/commands_enroll.go", "cmdEnroll", "sub"},
		"extension":     {"../cli/commands_ext_nats.go", "cmdExtension", "sub"},
		"extension dlq": {"../cli/commands_ext_nats.go", "cmdExtension", "action"},
		"nats":          {"../cli/commands_ext_nats.go", "cmdNats", "sub"},
		"spi":           {"../cli/commands_spi.go", "cmdSPI", "sub"},
		"service":       {"../service/service.go", "CLIHandler", "sub"},
		"update":        {"../updater/updater.go", "CLIHandler", "sub"},
	}
	aliases := map[string]string{
		"pause": "adapter_pause", "resume": "adapter_resume", "setup": "setup_configure",
		"room info": "room_show", "watch": "wait", "identity presence": "identity_set_presence",
		"identity show": "identity_ensure", "identity status": "identity_ensure",
		"identity clear-meta": "identity_ensure", "extension config": "extension_update_config",
		"extension supervisor": "extension_supervisor_status", "enroll auto": "enroll_auto_pause",
	}
	verify := func(command, name, parameter, value string) {
		t.Helper()
		def, ok := server.Tools.Get(name)
		if !ok || def.Handler == nil {
			t.Errorf("CLI %q has no registered MCP handler %q", command, name)
			return
		}
		if parameter != "" {
			// Check the selector itself. Other inputs (e.g. record ID) are operation-specific.
			properties, _ := def.InputSchema["properties"].(map[string]any)
			prop, _ := properties[parameter].(map[string]any)
			options, _ := prop["enum"].([]string)
			if !slices.Contains(options, value) {
				t.Errorf("CLI %q requires %s.%s to accept %q", command, name, parameter, value)
			}
		}
	}
	queue := cliDispatch(t, "../cli/commands_core.go", "Run", "cmd")
	for len(queue) > 0 {
		command := queue[0]
		queue = queue[1:]
		if group, ok := groups[command]; ok {
			delete(groups, command)
			for _, verb := range cliDispatch(t, group.path, group.function, group.selector) {
				queue = append(queue, command+" "+verb)
			}
			continue
		}
		switch command {
		case "help":
			// MCP has native discovery through tools/list.
			if len(server.Tools.List()) == 0 {
				t.Error("empty tools/list")
			}
		case "host", "mcp", "identity export-binding", "enroll approve", "enroll revoke", "enroll auto-release",
			"enroll exec", "invite gateway", "live serve", "live allow", "live list", "live renew", "live revoke", "live migrate", "nats archived-room", "nats backup", "nats backup-key", "nats backups", "nats restore", "nats serve", "service run", "spi exec", "spi serve", "spi watch-events":
			verify(command, "operator_handoff", "operation", command)
		case "service install", "service start", "service stop", "service restart", "service uninstall":
			verify(command, "service_control", "action", strings.TrimPrefix(command, "service "))
		default:
			if action, ok := strings.CutPrefix(command, "records "); ok {
				if action == "get" {
					action = "show"
				}
				verify(command, "records", "action", action)
			} else if action, ok := strings.CutPrefix(command, "extension dlq "); ok {
				verify(command, "extension_dlq", "action", action)
			} else {
				tool := aliases[command]
				if tool == "" {
					tool = strings.NewReplacer("-", "_", " ", "_").Replace(command)
				}
				verify(command, tool, "", "")
			}
		}
	}
	if len(groups) != 0 {
		t.Errorf("unreachable CLI groups %v", slices.Sorted(maps.Keys(groups)))
	}
	for _, operation := range []string{"enroll approve --auto", "enroll auto --resume", "host gateway", "host pair"} {
		verify(operation, "operator_handoff", "operation", operation)
	}
	for _, uri := range []string{URIInboxUnread, URIInboxMentions} {
		if resource, ok := server.Resources.GetResource(uri); !ok || !resource.Subscribable || resource.Read == nil {
			t.Errorf("watch needs a readable subscription to %s", uri)
		}
	}
}

// The console test captures actual calls against this fixture. Validate their
// arguments just as the JSON-RPC boundary would, without invoking any writes.
func TestConsoleParity(t *testing.T) {
	type readRequest struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	}
	type consoleContract struct {
		Actions     map[string]string `json:"actions"`
		Reads       []readRequest     `json:"reads"`
		PasswordEnv string            `json:"password_env"`
		Invitation  json.RawMessage   `json:"invitation"`
	}
	data, err := os.ReadFile("testdata/console.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture consoleContract
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	server := NewServer(ServerOptions{CWD: t.TempDir()})
	for action, name := range fixture.Actions {
		if def, ok := server.Tools.Get(name); !ok || def.Handler == nil {
			t.Errorf("console action %q needs MCP tool %q", action, name)
		}
	}
	for _, read := range fixture.Reads {
		def, ok := server.Tools.Get(read.Name)
		if !ok || def.Handler == nil {
			t.Errorf("missing console query %s", read.Name)
			continue
		}
		args := make(map[string]any)
		if read.Args != nil {
			if err := json.Unmarshal(read.Args, &args); err != nil {
				t.Fatal(err)
			}
		}
		if err := validateSchema(def.InputSchema, args); err != nil {
			t.Errorf("console query %s: %v", read.Name, err)
		}
	}
	want, err := invitation.Parse(fixture.Invitation)
	if err != nil {
		t.Fatal(err)
	}
	text, failed, rpcErr := callToolJSON(t, server, nil, "invite_inspect", map[string]any{"invitation": string(fixture.Invitation)})
	var inspected inspectedInvitation
	if failed || json.Unmarshal([]byte(text), &inspected) != nil || inspected.Document != want || inspected.Trusted {
		t.Fatalf("cannot inspect the console invitation safely: %s %+v", text, rpcErr)
	}
	guest := t.TempDir()
	text, failed, rpcErr = callToolJSON(t, server, map[string]string{"HOME": guest}, "invite_join", map[string]any{
		"invitation": string(fixture.Invitation), "profile": "team", "trust_server": want.Server,
		"login": "reviewer", "password_env": fixture.PasswordEnv,
	})
	var joined joinedInvitation
	if failed || json.Unmarshal([]byte(text), &joined) != nil || !joined.ProfileCreated || joined.Connected || joined.RoomJoined {
		t.Fatalf("could not create an offline profile from the console invitation: %s %+v", text, rpcErr)
	}
	for _, name := range []string{"invite_prepare", "invite_send", "invite_check"} {
		if def, ok := server.Tools.Get(name); !ok || def.Handler == nil {
			t.Errorf("missing invitation tool %s", name)
		}
	}
}
