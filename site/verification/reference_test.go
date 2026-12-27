package verification_test

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/mcp"
	"github.com/Helms-AI/agent-bus/internal/version"
)

type referenceRow struct{ label, details string }

// Group tables by first-column header. Keep escaped pipes in the details cell intact.
func referenceTables(doc string) map[string][]referenceRow {
	tables := make(map[string][]referenceRow)
	header := ""
	for line := range strings.Lines(doc) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			header = ""
			continue
		}
		left, right, _ := strings.Cut(strings.Trim(line, "|"), "|")
		label := strings.TrimSpace(left)
		if header == "" {
			header = label
		} else if !strings.HasPrefix(label, "---") {
			tables[header] = append(tables[header], referenceRow{label, strings.TrimSpace(right)})
		}
	}
	return tables
}

func checkCatalog(t *testing.T, kind string, documented, registered []string) {
	t.Helper()
	for _, name := range registered {
		if !slices.Contains(documented, name) {
			t.Errorf("missing %s %q in cli-and-mcp.md", kind, name)
		}
	}
	seen := make(map[string]bool)
	for _, name := range documented {
		if seen[name] || !slices.Contains(registered, name) {
			t.Errorf("duplicate or unregistered %s %q in cli-and-mcp.md", kind, name)
		}
		seen[name] = true
	}
}

func TestRuntimeReference(t *testing.T) {
	data, err := os.ReadFile("../../docs/reference/cli-and-mcp.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	tables := referenceTables(doc)
	server := mcp.NewServer(mcp.ServerOptions{CWD: t.TempDir()})
	var tools, resources, templates, catalog []string
	for _, tool := range server.Tools.List() {
		tools = append(tools, tool.Name)
	}
	for _, resource := range server.Resources.ListResources() {
		if !resource.Subscribable {
			t.Errorf("cli-and-mcp.md lists %q under subscribable resources", resource.URI)
		}
		resources = append(resources, resource.URI)
	}
	for _, template := range server.Resources.ListTemplates() {
		templates = append(templates, template.URITemplate)
	}
	labels := func(header string) []string {
		var names []string
		for _, row := range tables[header] {
			names = append(names, strings.Trim(row.label, "`"))
		}
		return names
	}
	checkCatalog(t, "resource", labels("URI"), resources)
	checkCatalog(t, "template", labels("URI Template"), templates)

	// Tool annotations also contain code spans (argument names and bootstrap-only tools).
	notes := regexp.MustCompile(`\([^()]*\)`)
	code := regexp.MustCompile("`([^`]+)`")
	count := regexp.MustCompile(`\((\d+)\)`)
	for _, row := range tables["Category"] {
		items := code.FindAllStringSubmatch(notes.ReplaceAllString(row.details, ""), -1)
		if m := count.FindStringSubmatch(row.label); m != nil && m[1] != strconv.Itoa(len(items)) {
			t.Errorf("cli-and-mcp.md: %s lists %d tools", row.label, len(items))
		}
		for _, item := range items {
			catalog = append(catalog, item[1])
		}
	}
	checkCatalog(t, "MCP tool", catalog, tools)
	// A CLI command alone does not establish an MCP tool of the same name.
	if strings.Contains(doc, "`invite gateway` is CLI-only") == slices.Contains(tools, "invite_gateway") {
		t.Error("document whether invite gateway has a matching MCP tool")
	}
	checkOperationSpec(t, doc, catalog)
	if !strings.Contains(doc, mcp.EnvReadOnly+"=1") {
		t.Errorf("missing MCP read-only setting %s", mcp.EnvReadOnly)
	}
	operator := version.Descriptor()
	checkCatalog(t, "operator feature", labels("Feature"), operator.OperatorFeatures)
	if !strings.Contains(doc, "operator contract "+operator.OperatorContract+")") {
		t.Errorf("missing operator contract %s in team heading", operator.OperatorContract)
	}
	checkTotals := func(label string, total int) {
		t.Helper()
		pattern := regexp.MustCompile(`(?i)\b(\d+)(?:\*\*)? (?:` + label + `)`)
		for _, m := range pattern.FindAllStringSubmatch(doc, -1) {
			if m[1] != strconv.Itoa(total) {
				t.Errorf("cli-and-mcp.md claims %q, registered %d", m[0], total)
			}
		}
	}
	checkTotals(`in-process MCP tools\b|live tools\b|tools\)`, len(tools))
	checkTotals(`subscribable resources\b`, len(resources))
	checkTotals(`URI templates\b`, len(templates))

	checkCLIHelp(t, doc, tables["Command"])
}

type operationCatalog struct {
	SpecVersion string             `json:"specVersion"`
	Operations  []catalogOperation `json:"operations"`
}

type catalogOperation struct {
	MCP         catalogTool  `json:"mcp"`
	InputSchema catalogInput `json:"inputSchema"`
}

type catalogInput struct {
	Properties map[string]catalogProperty `json:"properties"`
}

type catalogProperty struct {
	Enum []string `json:"enum"`
}

type catalogTool struct {
	Name string `json:"name"`
}

func checkOperationSpec(t *testing.T, doc string, tools []string) {
	t.Helper()
	data, err := os.ReadFile("../../operations.spec.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec operationCatalog
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	var names, handoffs []string
	for _, op := range spec.Operations {
		if op.MCP.Name == "operator_handoff" {
			for _, name := range op.InputSchema.Properties["operation"].Enum {
				if strings.HasPrefix(name, "live ") || strings.HasPrefix(name, "nats ") {
					handoffs = append(handoffs, name)
				}
			}
		}
		names = append(names, op.MCP.Name)
	}
	checkCatalog(t, "OperationSpec tool", tools, names)
	// These commands return operator instructions through one MCP tool.
	// Some NATS subcommands are absent from top-level CLI help.
	var documented []string
	for _, row := range referenceTables(doc)["Operator operation"] {
		documented = append(documented, strings.Trim(row.label, "`"))
	}
	if len(handoffs) == 0 {
		t.Fatal("missing live and NATS operator_handoff schema")
	}
	checkCatalog(t, "operator handoff", documented, handoffs)
	tag := regexp.MustCompile(`/releases/tag/(v[0-9]+\.[0-9]+\.[0-9]+)\)`).FindStringSubmatch(doc)
	if len(tag) != 2 || !strings.Contains(doc, "/blob/"+tag[1]+"/operations.spec.json)") ||
		!strings.Contains(doc, "OperationSpec "+spec.SpecVersion) {
		t.Error("link operations.spec.json at the documented release and name its schema version")
	}
}

func checkCLIHelp(t *testing.T, doc string, rows []referenceRow) {
	t.Helper()
	code := regexp.MustCompile("`([a-z][a-z0-9-]*(?: [a-z][a-z0-9-]*)?)`")
	commands := make(map[string]string)
	for _, row := range rows {
		for _, name := range code.FindAllStringSubmatch(row.label, -1) {
			commands[name[1]] += "\n" + row.details
		}
	}
	var help strings.Builder
	if cli.Run(t.Context(), []string{"--help"}, cli.Runtime{Stdout: &help, Env: map[string]string{}}) != cli.ExitOK {
		t.Fatal("agent-bus --help failed")
	}
	flags := regexp.MustCompile(`--[a-z][a-z0-9-]*\b`)
	checkGatewayOptions(t, commands["invite gateway"], flags)
	documented := flags.FindAllString(doc, -1)
	for _, flag := range flags.FindAllString(help.String(), -1) {
		if !slices.Contains(documented, flag) {
			t.Errorf("missing CLI option %q in cli-and-mcp.md", flag)
		}
	}
	// Options and indented prose can also contain pipes. Only inspect command
	// lines and their verb groups, e.g. "room <list|show|...>" or "host pair".
	for line := range strings.Lines(help.String()) {
		if !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "   ") || strings.HasPrefix(line, "  agent-bus ") {
			continue
		}
		syntax, _, _ := strings.Cut(strings.TrimSpace(line), " [")
		syntax, _, _ = strings.Cut(syntax, " --")
		for part := range strings.SplitSeq(strings.TrimSpace(syntax), " | ") {
			name, group, _ := strings.Cut(part, " ")
			details, listed := commands[name]
			if group == "" && !listed {
				t.Errorf("missing CLI command %q in cli-and-mcp.md", name)
			}
			for sub := range strings.SplitSeq(strings.Trim(group, "<>"), "|") {
				_, separateRow := commands[name+" "+sub]
				if sub != "" && !separateRow && !strings.Contains(details, "`"+sub+"`") && !strings.Contains(details, "`"+sub+" ") {
					t.Errorf("missing CLI subcommand %q in cli-and-mcp.md", name+" "+sub)
				}
			}
		}
	}
}

func checkGatewayOptions(t *testing.T, row string, flags *regexp.Regexp) {
	t.Helper()
	// The invitation gateway is dispatched but omitted from --help. Compare its
	// option names without starting a server or processing a real invitation.
	gateway, err := os.ReadFile("../../internal/cli/commands_invite_gateway.go")
	if err != nil {
		t.Fatal(err)
	}
	var options []string
	for _, flag := range regexp.MustCompile(`flags\.Strs?\("([a-z-]+)"\)`).FindAllSubmatch(gateway, -1) {
		options = append(options, "--"+string(flag[1]))
	}
	checkCatalog(t, "invite gateway flag", flags.FindAllString(row, -1), options)
	if !strings.Contains(row, invitation.InviteTargetContract) {
		t.Errorf("missing invite gateway contract %s", invitation.InviteTargetContract)
	}
}
