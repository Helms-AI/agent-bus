package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func runCLITest(t *testing.T, cwd string, env map[string]string, stdinText string, args ...string) (int, string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code := Run(context.Background(), args, Runtime{
		CWD:    cwd,
		Env:    env,
		Stdout: &outBuf,
		Stderr: &errBuf,
		Stdin:  strings.NewReader(stdinText),
	})
	return code, outBuf.String(), errBuf.String()
}

func TestCLIEndToEndCommandsAndExitCodes(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(cfgDir, 0o700)

	envAlpha := map[string]string{
		"HOME":                  home,
		"XDG_CONFIG_HOME":       filepath.Join(home, ".config"),
		"XDG_STATE_HOME":        filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":      filepath.Join(cfgDir, "config.json"),
		"AGENT_BUS_ROOT":        root,
		"AGENT_BUS_AGENT":       "agent-alpha",
		"AGENT_BUS_HOST":        "claude",
		"AGENT_BUS_SESSION_ID":  "cli-alpha",
		"AGENT_BUS_VERSION":     "0123456789ab",
	}
	envBeta := map[string]string{
		"HOME":                  home,
		"XDG_CONFIG_HOME":       filepath.Join(home, ".config"),
		"XDG_STATE_HOME":        filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":      filepath.Join(cfgDir, "config.json"),
		"AGENT_BUS_ROOT":        root,
		"AGENT_BUS_AGENT":       "agent-beta",
		"AGENT_BUS_HOST":        "codex",
		"AGENT_BUS_SESSION_ID":  "cli-beta",
		"AGENT_BUS_VERSION":     "0123456789ab",
	}

	// 1. --version --json
	code, out, errOut := runCLITest(t, repo, envAlpha, "", "--version", "--json")
	if code != ExitOK {
		t.Fatalf("--version exit %d: %s", code, errOut)
	}
	var ver map[string]any
	if err := json.Unmarshal([]byte(out), &ver); err != nil {
		t.Fatalf("version json: %v (%s)", err, out)
	}
	if ver["version"] == "" || ver["wire_version"] == "" {
		t.Fatalf("missing version/wire_version: %+v", ver)
	}

	// 2. Unknown command -> ExitUsage (2)
	code, _, _ = runCLITest(t, repo, envAlpha, "", "not-a-command")
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage (2), got %d", code)
	}

	// 3. init -> doctor -> config explain -> status
	code, _, errOut = runCLITest(t, repo, envAlpha, "", "init", "--agent", "agent-alpha", "--root", root, "--json")
	if code != ExitOK {
		t.Fatalf("init exit %d: %s", code, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "doctor", "--offline", "--json")
	if code != ExitOK {
		t.Fatalf("doctor exit %d: %s %s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "config", "explain", "--json")
	if code != ExitOK || !strings.Contains(out, root) {
		t.Fatalf("config explain exit=%d out=%s err=%s", code, out, errOut)
	}

	// 4. identity show --meta role=architect -> identity list --meta role=architect
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "identity", "ensure", "--meta", "role=architect", "--json")
	if code != ExitOK || !strings.Contains(out, `"architect"`) {
		t.Fatalf("identity ensure exit=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "identity", "list", "--meta", "role=architect", "--json")
	if code != ExitOK || !strings.Contains(out, "agent-alpha") {
		t.Fatalf("identity list exit=%d out=%s err=%s", code, out, errOut)
	}

	// 5. Register beta, create private room with refs, invite, join
	code, _, errOut = runCLITest(t, repo, envBeta, "", "identity", "ensure", "--meta", "role=backend", "--json")
	if code != ExitOK {
		t.Fatalf("beta ensure: %s", errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "room", "create", "proj-work", "--private", "--ref", "https://example.test/spec/1", "--json")
	if code != ExitOK || !strings.Contains(out, "https://example.test/spec/1") {
		t.Fatalf("room create exit=%d out=%s err=%s", code, out, errOut)
	}
	code, _, errOut = runCLITest(t, repo, envAlpha, "", "room", "invite", "proj-work", "agent-beta", "--json")
	if code != ExitOK {
		t.Fatalf("room invite: %s", errOut)
	}
	code, _, errOut = runCLITest(t, repo, envBeta, "", "room", "join", "proj-work", "--json")
	if code != ExitOK {
		t.Fatalf("room join: %s", errOut)
	}

	// 6. Send machine line + --record + needs=answer -> inbox -> reply -> ack -> records next|done -> compact
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "send", "proj-work", "HANDOFF", "PROJ-11 Implement", "Do work safely", "--key", "PROJ-11", "--state", "queued", "--needs", "answer", "--record", "--json")
	if code != ExitOK {
		t.Fatalf("send exit=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envBeta, "", "inbox", "--marker", "HANDOFF", "--peek", "--json")
	if code != ExitOK || !strings.Contains(out, "PROJ-11 Implement") {
		t.Fatalf("beta inbox exit=%d out=%s err=%s", code, out, errOut)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 inbox row, got %s (%v)", out, err)
	}
	msgID, _ := rows[0]["id"].(string)

	code, _, errOut = runCLITest(t, repo, envBeta, "", "reply", msgID, "Done on feature branch", "--json")
	if code != ExitOK {
		t.Fatalf("reply exit=%d: %s", code, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "inbox", "--json")
	if code != ExitOK || !strings.Contains(out, "Done on feature branch") {
		t.Fatalf("alpha inbox reply exit=%d out=%s err=%s", code, out, errOut)
	}

	// Records queue claim + done
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "records", "next", "--json")
	if code != ExitOK || !strings.Contains(out, msgID) {
		t.Fatalf("records next exit=%d out=%s err=%s", code, out, errOut)
	}
	var recNext map[string]any
	_ = json.Unmarshal([]byte(out), &recNext)
	lease, _ := recNext["lease"].(string)
	code, _, errOut = runCLITest(t, repo, envAlpha, "", "records", "done", msgID, "--lease", lease, "--json")
	if code != ExitOK {
		t.Fatalf("records done exit=%d: %s", code, errOut)
	}

	// 7. Secret rejection + scrubbing check (mock GitHub-shaped token never leaks into stderr JSON)
	fakeTok := "ghp_" + strings.Repeat("A", 36)
	code, _, errOut = runCLITest(t, repo, envAlpha, "", "send", "agent-beta", "PROGRESS", "PROJ-11 leak check", "token "+fakeTok, "--json")
	if code == ExitOK {
		t.Fatal("expected secret_detected error on send")
	}
	if strings.Contains(errOut, fakeTok) {
		t.Fatalf("CLI stderr leaked secret! %s", errOut)
	}

	// 8. Replying to HANDOFF (cursor 2) must NOT silently drop Beta's earlier unhandled INVITE (cursor 1);
	//    after acking the remaining INVITE, wait --timeout 0 returns ExitTimeout (3).
	code, out, errOut = runCLITest(t, repo, envBeta, "", "inbox", "--marker", "INVITE", "--peek", "--json")
	if code != ExitOK || !strings.Contains(out, `"INVITE"`) {
		t.Fatalf("expected earlier unhandled INVITE preserved after out-of-order reply, code=%d out=%s err=%s", code, out, errOut)
	}
	code, _, errOut = runCLITest(t, repo, envBeta, "", "ack", "--all", "--no-reply", "--json")
	if code != ExitOK {
		t.Fatalf("ack remaining beta inbox exit=%d: %s", code, errOut)
	}
	code, _, errOut = runCLITest(t, repo, envBeta, "", "wait", "--timeout", "0", "--json")
	if code != ExitTimeout {
		t.Fatalf("expected ExitTimeout (3), got %d (%s)", code, errOut)
	}

	// 9. compact --dry-run
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "compact", "--days", "1", "--dry-run", "--json")
	if code != ExitOK || !strings.Contains(out, `"dry_run": true`) {
		t.Fatalf("compact exit=%d out=%s err=%s", code, out, errOut)
	}

	// 10. Regression checks: INVITE forwards room refs[], requests tracks unanswered needs=answer,
	//     inbox auto-closes ANSWER replies to own sends, and room archive delivers ROOM-ARCHIVED.
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "room", "create", "proj-qa", "--private", "--ref", "doc:agent-bus/smoke-test", "--json")
	if code != ExitOK {
		t.Fatalf("room create proj-qa exit=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "room", "invite", "proj-qa", "agent-beta", "--json")
	if code != ExitOK {
		t.Fatalf("room invite proj-qa exit=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envBeta, "", "inbox", "--marker", "INVITE", "--room", "proj-qa", "--peek", "--json")
	if code != ExitOK {
		t.Fatalf("beta inbox INVITE exit=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, `"doc:agent-bus/smoke-test"`) || !strings.Contains(out, `"room:proj-qa"`) {
		t.Fatalf("expected INVITE envelope to forward room refs, got %s", out)
	}
	code, _, errOut = runCLITest(t, repo, envBeta, "", "room", "join", "proj-qa", "--json")
	if code != ExitOK {
		t.Fatalf("room join proj-qa: %s", errOut)
	}

	code, out, errOut = runCLITest(t, repo, envAlpha, "", "send", "proj-qa", "QUESTION", "Need answer in room", "Question body", "--needs", "answer", "--thread", "qa-req-thr", "--json")
	if code != ExitOK {
		t.Fatalf("send QUESTION exit=%d out=%s err=%s", code, out, errOut)
	}
	var sentQA struct {
		Envelope struct {
			ID string `json:"id"`
		} `json:"envelope"`
	}
	if err := json.Unmarshal([]byte(out), &sentQA); err != nil || sentQA.Envelope.ID == "" {
		t.Fatalf("parse sent QUESTION: %v (%s)", err, out)
	}

	code, out, errOut = runCLITest(t, repo, envAlpha, "", "requests", "--json")
	if code != ExitOK || !strings.Contains(out, sentQA.Envelope.ID) {
		t.Fatalf("expected requests to list unanswered QUESTION %s, exit=%d out=%s err=%s", sentQA.Envelope.ID, code, out, errOut)
	}

	code, _, errOut = runCLITest(t, repo, envBeta, "", "reply", sentQA.Envelope.ID, "Here is the answer", "--json")
	if code != ExitOK {
		t.Fatalf("reply QUESTION: %s", errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "requests", "--json")
	if code != ExitOK || strings.Contains(out, sentQA.Envelope.ID) {
		t.Fatalf("expected answered QUESTION %s cleared from requests, exit=%d out=%s err=%s", sentQA.Envelope.ID, code, out, errOut)
	}

	// Reading ANSWER via inbox auto-closes it so subsequent unread inbox is empty.
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "inbox", "--thread", "qa-req-thr", "--json")
	if code != ExitOK || !strings.Contains(out, `"handled": true`) || !strings.Contains(out, `"closed": true`) {
		t.Fatalf("expected inbox to auto-close ANSWER to own send, exit=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAlpha, "", "inbox", "--thread", "qa-req-thr", "--json")
	if code != ExitOK || strings.TrimSpace(out) != "[]" {
		t.Fatalf("expected empty unread inbox after auto-close, exit=%d out=%s err=%s", code, out, errOut)
	}

	// Archiving proj-qa delivers ROOM-ARCHIVED to beta's inbox.
	code, _, errOut = runCLITest(t, repo, envAlpha, "", "room", "archive", "proj-qa", "--json")
	if code != ExitOK {
		t.Fatalf("room archive proj-qa: %s", errOut)
	}
	code, out, errOut = runCLITest(t, repo, envBeta, "", "inbox", "--marker", "ROOM-ARCHIVED", "--room", "proj-qa", "--peek", "--json")
	if code != ExitOK || !strings.Contains(out, `"ROOM-ARCHIVED"`) {
		t.Fatalf("expected beta to receive ROOM-ARCHIVED notice, exit=%d out=%s err=%s", code, out, errOut)
	}
}

func TestCLIOperatorLifecycleAttributionPresenceAndViewers(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "state")
	repo := filepath.Join(tmp, "repo")
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(home, 0o755)

	// Isolated git config so InferOperatorFromGit is deterministic and never touches host git config.
	gitCfgPath := filepath.Join(tmp, "gitconfig")
	if err := os.WriteFile(gitCfgPath, []byte("[user]\n\tname = Jordan Operator\n\temail = jordan@example.com\n"), 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}

	userCfg := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(userCfg), 0o700)
	_ = os.WriteFile(userCfg, []byte(fmt.Sprintf(`{"root":%q,"routes":["local"],"adapters":{"local":{"dir":%q}}}`, root, filepath.Join(root, "local"))), 0o600)

	baseEnv := map[string]string{
		"HOME":               home,
		"XDG_CONFIG_HOME":    filepath.Join(home, ".config"),
		"GIT_CONFIG_GLOBAL":  gitCfgPath,
		"GIT_CONFIG_NOSYSTEM": "1",
	}

	// 1. --as-operator without configured operator fails with operator_required.
	code, _, errOut := runCLITest(t, repo, baseEnv, "", "identity", "show", "--as-operator", "--json")
	if code == ExitOK || !strings.Contains(errOut, "operator_required") {
		t.Fatalf("expected operator_required before set-operator, code=%d err=%s", code, errOut)
	}

	// 2. Interactive `identity set-operator` pre-fills git name/handle and defaults email opt-in to N.
	code, out, errOut := runCLITest(t, repo, baseEnv, "\n\n\n", "identity", "set-operator", "--json")
	if code != ExitOK {
		t.Fatalf("interactive set-operator failed code=%d out=%s err=%s", code, out, errOut)
	}
	var setRes map[string]any
	if err := json.Unmarshal([]byte(out), &setRes); err != nil {
		t.Fatalf("parse set-operator output: %v (%s)", err, out)
	}
	opMap, _ := setRes["operator"].(map[string]any)
	if opMap["name"] != "Jordan Operator" || opMap["handle"] != "jordan-operator" {
		t.Fatalf("expected git prefilled name/handle, got %+v", opMap)
	}
	if _, hasEmail := opMap["email"]; hasEmail {
		t.Fatalf("expected git email NOT shared when user accepts default [y/N], got %+v", opMap)
	}

	// 3. Explicit --from-git --share-email opts into sharing git email cleanly.
	code, out, errOut = runCLITest(t, repo, baseEnv, "", "identity", "set-operator", "--from-git", "--share-email", "--json")
	if code != ExitOK || !strings.Contains(out, "jordan@example.com") {
		t.Fatalf("expected --from-git --share-email to include email, code=%d out=%s err=%s", code, out, errOut)
	}

	// 4. Agent session automatically inherits supervising operator attribution; standalone operator is kind=operator.
	envAgent := map[string]string{}
	for k, v := range baseEnv {
		envAgent[k] = v
	}
	envAgent["AGENT_BUS_AGENT"] = "codex-worker"
	code, out, errOut = runCLITest(t, repo, envAgent, "", "identity", "show", "--json")
	if code != ExitOK || !strings.Contains(out, `"actor_kind": "agent"`) || !strings.Contains(out, `"handle": "jordan-operator"`) {
		t.Fatalf("expected agent session to carry signed operator attribution, code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLITest(t, repo, envAgent, "", "identity", "show", "--as-operator", "--json")
	if code != ExitOK || !strings.Contains(out, `"actor_kind": "operator"`) || !strings.Contains(out, `"alias": "jordan-operator"`) {
		t.Fatalf("expected --as-operator session distinct from configured agent, code=%d out=%s err=%s", code, out, errOut)
	}
	var opSess map[string]any
	_ = json.Unmarshal([]byte(out), &opSess)
	if opSess["principal"] != nil && opSess["principal"] != "" {
		t.Fatalf("expected --as-operator without --agent not to inherit agent principal, got %+v", opSess["principal"])
	}

	// 5. Create room as agent, set operator presence viewing that room, verify room viewers + identity list filtering + show preservation.
	code, _, errOut = runCLITest(t, repo, envAgent, "", "room", "create", "ops-room", "--purpose", "Live ops", "--json")
	if code != ExitOK {
		t.Fatalf("room create ops-room: %s", errOut)
	}
	code, out, errOut = runCLITest(t, repo, baseEnv, "", "identity", "presence", "--as-operator", "--viewing-room", "ops-room", "--json")
	if code != ExitOK || !strings.Contains(out, `"presence": "viewing"`) || !strings.Contains(out, `"viewing_room": "ops-room"`) {
		t.Fatalf("identity presence viewing failed code=%d out=%s err=%s", code, out, errOut)
	}
	// Subsequent identity show --as-operator must preserve viewing presence.
	code, out, errOut = runCLITest(t, repo, baseEnv, "", "identity", "show", "--as-operator", "--json")
	if code != ExitOK || !strings.Contains(out, `"presence": "viewing"`) || !strings.Contains(out, `"viewing_room": "ops-room"`) {
		t.Fatalf("expected viewing presence preserved on show, code=%d out=%s err=%s", code, out, errOut)
	}
	// room viewers and room show list Jordan as viewer without adding to members.
	code, out, errOut = runCLITest(t, repo, envAgent, "", "room", "viewers", "ops-room", "--json")
	if code != ExitOK || !strings.Contains(out, `"jordan-operator"`) {
		t.Fatalf("expected jordan-operator in room viewers, code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAgent, "", "room", "show", "ops-room", "--json")
	if code != ExitOK || !strings.Contains(out, `"viewers"`) || !strings.Contains(out, `"jordan-operator"`) {
		t.Fatalf("expected viewers in room show, code=%d out=%s err=%s", code, out, errOut)
	}
	// identity list --kind operator --operator jordan-operator --viewing-room ops-room filters strictly to the operator.
	code, out, errOut = runCLITest(t, repo, baseEnv, "", "identity", "list", "--kind", "operator", "--operator", "jordan-operator", "--viewing-room", "ops-room", "--json")
	if code != ExitOK {
		t.Fatalf("identity list filtered failed code=%d err=%s", code, errOut)
	}
	var listed []map[string]any
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 1 || listed[0]["actor_kind"] != "operator" {
		t.Fatalf("expected exactly 1 matching operator row, got %s", out)
	}

	// 6. Clear viewing presence removes operator from room viewers.
	code, out, errOut = runCLITest(t, repo, baseEnv, "", "identity", "presence", "--as-operator", "--clear-viewing", "--json")
	if code != ExitOK || !strings.Contains(out, `"presence": "active"`) {
		t.Fatalf("clear-viewing failed code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLITest(t, repo, envAgent, "", "room", "viewers", "ops-room", "--json")
	if code != ExitOK || strings.TrimSpace(out) != "[]" {
		t.Fatalf("expected empty room viewers after clear-viewing, code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestCLIBoolFlagSetCoversAllBoolFlagsWithoutStringClashes(t *testing.T) {
	// 1. Regression checks for --active, --clear-wire, and --markdown value parsing.
	pos, flags, err := parseCLIArgs([]string{"identity", "list", "--active", "--json"})
	if err != nil {
		t.Fatalf("parse identity list --active --json: %v", err)
	}
	if len(pos) != 2 || !flags.Bool("active") || !flags.Bool("json") {
		t.Fatalf("expected --active and --json parsed as booleans, pos=%v bools=%v values=%v", pos, flags.Bools, flags.Values)
	}

	pos, flags, err = parseCLIArgs([]string{"protocol", "switch", "--clear-wire", "--json"})
	if err != nil {
		t.Fatalf("parse protocol switch --clear-wire --json: %v", err)
	}
	if len(pos) != 2 || !flags.Bool("clear-wire") || !flags.Bool("json") {
		t.Fatalf("expected --clear-wire and --json parsed as booleans, pos=%v bools=%v values=%v", pos, flags.Bools, flags.Values)
	}

	pos, flags, err = parseCLIArgs([]string{"protocol", "compile", "--markdown", "spec.md", "--title", "Spec", "--json"})
	if err != nil {
		t.Fatalf("parse protocol compile --markdown: %v", err)
	}
	if len(pos) != 2 || flags.Str("markdown") != "spec.md" || flags.Str("title") != "Spec" || !flags.Bool("json") {
		t.Fatalf("expected --markdown to take string value spec.md, pos=%v bools=%v values=%v", pos, flags.Bools, flags.Values)
	}

	// 2. End-to-end CLI identity list --active --json returns valid JSON array.
	tmp := t.TempDir()
	root := filepath.Join(tmp, "state")
	repo := filepath.Join(tmp, "repo")
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(home, 0o755)
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	_ = os.WriteFile(cfgPath, []byte(fmt.Sprintf(`{"root":%q,"routes":["local"],"adapters":{"local":{"dir":%q}}}`, root, filepath.Join(root, "local"))), 0o600)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"AGENT_BUS_AGENT": "flag-tester",
	}
	code, _, errOut := runCLITest(t, repo, env, "", "identity", "ensure", "--json")
	if code != ExitOK {
		t.Fatalf("identity ensure failed: %s", errOut)
	}
	code, out, errOut := runCLITest(t, repo, env, "", "identity", "list", "--active", "--json")
	if code != ExitOK {
		t.Fatalf("identity list --active --json failed code=%d err=%s", code, errOut)
	}
	var listed []map[string]any
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 1 || listed[0]["lease_active"] != true {
		t.Fatalf("expected valid JSON array with 1 active session, got: %s (err=%v)", out, err)
	}

	// 3. Static invariant: every flags.Bool("x") across CLI/service/updater must be in boolFlagSet,
	//    and no value flag (Str/Strs/CSV/PositiveInt/NonnegInt/PositiveFloat) may be in boolFlagSet.
	repoRoot := repoRootDir(t)
	boolCallRe := regexp.MustCompile(`flags\.Bool\("([^"]+)"\)`)
	valCallRe := regexp.MustCompile(`flags\.(?:Str|Strs|CSV|PositiveInt|NonnegInt|PositiveFloat)\("([^"]+)"\)`)
	for _, relDir := range []string{"internal/cli", "internal/service", "internal/updater"} {
		entries, err := os.ReadDir(filepath.Join(repoRoot, relDir))
		if err != nil {
			t.Fatalf("readdir %s: %v", relDir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(repoRoot, relDir, ent.Name()))
			if err != nil {
				t.Fatalf("read %s/%s: %v", relDir, ent.Name(), err)
			}
			for _, m := range boolCallRe.FindAllStringSubmatch(string(raw), -1) {
				if !boolFlagSet[m[1]] {
					t.Errorf("%s/%s uses flags.Bool(%q) which is missing from boolFlagSet", relDir, ent.Name(), m[1])
				}
			}
			for _, m := range valCallRe.FindAllStringSubmatch(string(raw), -1) {
				if boolFlagSet[m[1]] {
					t.Errorf("%s/%s uses value flag %q which is mistakenly registered in boolFlagSet", relDir, ent.Name(), m[1])
				}
			}
		}
	}
}

func TestCLIStatusPausedAllMetadataAndNoRegisterReadOnlyMode(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "state")
	repo := filepath.Join(tmp, "repo")
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(home, 0o755)
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	_ = os.WriteFile(cfgPath, []byte(fmt.Sprintf(`{"root":%q,"routes":["local"],"adapters":{"local":{"dir":%q}}}`, root, filepath.Join(root, "local"))), 0o600)

	// 1. Read-only status & room list with --no-register or AGENT_BUS_NO_REGISTER=1 must NOT register a directory session row.
	roEnv := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"AGENT_BUS_HOST":  "toc-ui",
	}
	code, out, errOut := runCLITest(t, repo, roEnv, "", "status", "--no-register", "--json")
	if code != ExitOK {
		t.Fatalf("status --no-register failed code=%d err=%s", code, errOut)
	}
	var st0 map[string]any
	if err := json.Unmarshal([]byte(out), &st0); err != nil {
		t.Fatalf("parse status JSON: %v (%s)", err, out)
	}
	if st0["paused_all"] != false {
		t.Fatalf("expected paused_all=false initially, got %+v", st0["paused_all"])
	}
	if _, hasIdent := st0["identity"]; hasIdent {
		t.Fatalf("expected no identity registered under --no-register, got %+v", st0["identity"])
	}
	code, out, errOut = runCLITest(t, repo, roEnv, "", "status", "--no-register", "--transport-only", "--json")
	var transport map[string]json.RawMessage
	if code != ExitOK || json.Unmarshal([]byte(out), &transport) != nil || transport["adapters"] == nil ||
		transport["extensions"] != nil || transport["identity"] != nil {
		t.Fatalf("unexpected transport status %s %s", out, errOut)
	}

	roEnvFlag := map[string]string{
		"HOME":                  home,
		"XDG_CONFIG_HOME":       filepath.Join(home, ".config"),
		"AGENT_BUS_HOST":        "toc-ui",
		"AGENT_BUS_NO_REGISTER": "1",
	}
	code, _, errOut = runCLITest(t, repo, roEnvFlag, "", "room", "list", "--json")
	if code != ExitOK {
		t.Fatalf("room list with AGENT_BUS_NO_REGISTER=1 failed code=%d err=%s", code, errOut)
	}
	code, listOut, errOut := runCLITest(t, repo, roEnv, "", "identity", "list", "--json")
	if code != ExitOK {
		t.Fatalf("identity list failed code=%d err=%s", code, errOut)
	}
	var peers []map[string]any
	if err := json.Unmarshal([]byte(listOut), &peers); err != nil || len(peers) != 0 {
		t.Fatalf("expected 0 directory sessions after --no-register / AGENT_BUS_NO_REGISTER=1 queries, got %s (err=%v)", listOut, err)
	}

	// 2. pause ALL --reason records structured paused.ALL + paused_all=true + adapter metadata in status --json.
	activeEnv := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"AGENT_BUS_HOST":  "claude",
	}
	code, _, errOut = runCLITest(t, repo, activeEnv, "", "pause", "ALL", "--reason", "maintenance-window", "--json")
	if code != ExitOK {
		t.Fatalf("pause ALL failed code=%d err=%s", code, errOut)
	}
	code, out, errOut = runCLITest(t, repo, activeEnv, "", "status", "--json")
	if code != ExitOK {
		t.Fatalf("status after pause ALL failed code=%d err=%s", code, errOut)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("parse status JSON: %v", err)
	}
	if st["paused_all"] != true {
		t.Fatalf("expected paused_all=true, got %+v", st["paused_all"])
	}
	pausedMap, _ := st["paused"].(map[string]any)
	allRec, _ := pausedMap["ALL"].(map[string]any)
	if allRec == nil || allRec["reason"] != "maintenance-window" || allRec["paused_at"] == "" || allRec["paused_by"] == "" {
		t.Fatalf("expected structured paused.ALL metadata, got %+v", pausedMap)
	}
	adaptersMap, _ := st["adapters"].(map[string]any)
	localAd, _ := adaptersMap["local"].(map[string]any)
	if localAd["paused"] != true || localAd["paused_by_all"] != true || localAd["pause_reason"] != "maintenance-window" || localAd["paused_at"] == "" {
		t.Fatalf("expected adapters.local pause metadata inherited from ALL, got %+v", localAd)
	}

	// 3. resume ALL clears paused_all and empties paused map cleanly.
	code, _, errOut = runCLITest(t, repo, activeEnv, "", "resume", "ALL", "--json")
	if code != ExitOK {
		t.Fatalf("resume ALL failed code=%d err=%s", code, errOut)
	}
	code, out, errOut = runCLITest(t, repo, activeEnv, "", "status", "--json")
	if code != ExitOK {
		t.Fatalf("status after resume ALL failed code=%d err=%s", code, errOut)
	}
	var stAfter map[string]any
	_ = json.Unmarshal([]byte(out), &stAfter)
	if stAfter["paused_all"] != false {
		t.Fatalf("expected paused_all=false after resume ALL, got %+v", stAfter["paused_all"])
	}
	if pm, _ := stAfter["paused"].(map[string]any); len(pm) != 0 {
		t.Fatalf("expected empty paused map after resume ALL, got %+v", pm)
	}
}

func TestInboxChronologicalClearRefsAndAckPartialExitCode(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(cfgDir, 0o700)
	cfgPath := filepath.Join(cfgDir, "config.json")
	writeCfg := func(betaMaySend any) {
		doc := map[string]any{
			"root":   root,
			"routes": []string{"local"},
			"adapters": map[string]any{
				"local": map[string]any{"type": "local"},
			},
			"registry": map[string]any{
				"agents": map[string]any{
					"agent-alpha": map[string]any{"may_send": "*"},
					"agent-beta":  map[string]any{"may_send": betaMaySend},
				},
			},
		}
		b, _ := json.MarshalIndent(doc, "", "  ")
		_ = os.WriteFile(cfgPath, append(b, '\n'), 0o600)
	}
	writeCfg("*")

	envAlpha := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG": cfgPath,
		"AGENT_BUS_ROOT":   root,
		"AGENT_BUS_AGENT":  "agent-alpha",
	}
	envBeta := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG": cfgPath,
		"AGENT_BUS_ROOT":   root,
		"AGENT_BUS_AGENT":  "agent-beta",
	}

	// 1. --clear-refs must work both at end of argv AND before --json without eating --json!
	code, _, errOut := runCLITest(t, repo, envAlpha, "", "room", "create", "refs-room", "--public", "--ref", "doc:alpha/one", "--json")
	if code != ExitOK {
		t.Fatalf("room create failed code=%d err=%s", code, errOut)
	}
	code, out, errOut := runCLITest(t, repo, envAlpha, "", "room", "update", "refs-room", "--clear-refs", "--json")
	if code != ExitOK {
		t.Fatalf("room update --clear-refs --json failed code=%d err=%s", code, errOut)
	}
	var upd map[string]any
	if err := json.Unmarshal([]byte(out), &upd); err != nil {
		t.Fatalf("expected JSON output from room update --clear-refs --json (did --clear-refs eat --json?), got %q: %v", out, err)
	}
	code, _, errOut = runCLITest(t, repo, envAlpha, "", "room", "update", "refs-room", "--clear-refs")
	if code != ExitOK {
		t.Fatalf("room update --clear-refs (trailing flag) failed code=%d err=%s", code, errOut)
	}

	// 2. inbox --chronological preserves arrival order while default inbox prioritizes QUESTION ahead of PROGRESS!
	code, out1, errOut := runCLITest(t, repo, envAlpha, "", "send", "--to", "agent-beta", "--marker", "PROGRESS", "--subject", "ord-1", "--body", "Earlier info", "--json")
	if code != ExitOK {
		t.Fatalf("send PROGRESS failed: %s", errOut)
	}
	var r1 map[string]any
	_ = json.Unmarshal([]byte(out1), &r1)
	idInfo, _ := r1["envelope"].(map[string]any)["id"].(string)

	code, out2, errOut := runCLITest(t, repo, envAlpha, "", "send", "--to", "agent-beta", "--marker", "QUESTION", "--needs", "answer", "--subject", "ord-2", "--body", "Later actionable", "--json")
	if code != ExitOK {
		t.Fatalf("send QUESTION failed: %s", errOut)
	}
	var r2 map[string]any
	_ = json.Unmarshal([]byte(out2), &r2)
	idAct, _ := r2["envelope"].(map[string]any)["id"].(string)

	code, priOut, errOut := runCLITest(t, repo, envBeta, "", "inbox", "--peek", "--metadata-only", "--json")
	if code != ExitOK {
		t.Fatalf("priority inbox failed: %s", errOut)
	}
	var priRows []map[string]any
	_ = json.Unmarshal([]byte(priOut), &priRows)
	if len(priRows) < 2 || priRows[0]["id"] != idAct || priRows[1]["id"] != idInfo {
		t.Fatalf("expected priority order [%s, %s], got %+v", idAct, idInfo, priRows)
	}

	code, chrOut, errOut := runCLITest(t, repo, envBeta, "", "inbox", "--peek", "--chronological", "--metadata-only", "--json")
	if code != ExitOK {
		t.Fatalf("chronological inbox failed: %s", errOut)
	}
	var chrRows []map[string]any
	_ = json.Unmarshal([]byte(chrOut), &chrRows)
	if len(chrRows) < 2 || chrRows[0]["id"] != idInfo || chrRows[1]["id"] != idAct {
		t.Fatalf("expected chronological order [%s, %s], got %+v", idInfo, idAct, chrRows)
	}
	if _, hasBody := chrRows[0]["body"]; hasBody {
		t.Fatalf("expected --metadata-only preserved alongside --chronological, got body field in %+v", chrRows[0])
	}

	// 3. ack on needs=ack message when outbound ACK send fails must return ExitPartial (3) and queue for retry-acks!
	code, out3, errOut := runCLITest(t, repo, envAlpha, "", "send", "--to", "agent-beta", "--marker", "HANDOFF", "--needs", "ack", "--subject", "ack-retry", "--body", "Please ACK", "--json")
	if code != ExitOK {
		t.Fatalf("send HANDOFF failed: %s", errOut)
	}
	var r3 map[string]any
	_ = json.Unmarshal([]byte(out3), &r3)
	idAckTarget, _ := r3["envelope"].(map[string]any)["id"].(string)

	code, latest, errOut := runCLITest(t, repo, envBeta, "", "inbox", "--all", "--peek", "--latest", "--limit", "2", "--json")
	type inboxRow struct {
		ID string `json:"id"`
	}
	var page []inboxRow
	if code != ExitOK || json.Unmarshal([]byte(latest), &page) != nil || len(page) != 2 || page[0].ID != idAct || page[1].ID != idAckTarget {
		t.Fatalf("latest inbox page: %s %s", latest, errOut)
	}
	code, _, _ = runCLITest(t, repo, envBeta, "", "inbox", "--latest", "--limit", "2", "--json")
	if code != ExitUsage {
		t.Fatalf("latest without peek returned exit %d, want usage error", code)
	}

	// Temporarily forbid beta from sending ACK so FlushAcks fails and retains the queued ACK intent.
	writeCfg([]string{"PROGRESS"})
	code, ackOut, errOut := runCLITest(t, repo, envBeta, "", "ack", idAckTarget, "--json")
	if code != ExitPartial {
		t.Fatalf("expected ExitPartial (%d) when ack reply fails, got code=%d out=%s err=%s", ExitPartial, code, ackOut, errOut)
	}
	// Restore beta may_send="*" and flush via retry-acks!
	writeCfg("*")
	code, retryOut, errOut := runCLITest(t, repo, envBeta, "", "retry-acks", "--json")
	if code != ExitOK {
		t.Fatalf("retry-acks failed code=%d out=%s err=%s", code, retryOut, errOut)
	}
	var retryRes map[string]any
	_ = json.Unmarshal([]byte(retryOut), &retryRes)
	sentList, _ := retryRes["sent"].([]any)
	if len(sentList) != 1 {
		t.Fatalf("expected 1 flushed ACK from retry-acks, got %s", retryOut)
	}
}

func TestConfigExplainJSONParityAndUsageText(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	repo := filepath.Join(base, "repo")
	_ = os.MkdirAll(repo, 0o755)
	cfgPath := filepath.Join(base, "config.json")
	cfgDoc := map[string]any{
		"agent":      "agent-alpha",
		"root":       root,
		"routes":     []string{"local"},
		"wire_codec": "auto",
		"adapters":   map[string]any{"local": map[string]any{"type": "local"}},
	}
	rawCfg, _ := json.Marshal(cfgDoc)
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)
	// Write an untrusted project .agent-bus.json trying to override privileged keys + set valid poll_ms.
	_ = os.WriteFile(filepath.Join(repo, ".agent-bus.json"), []byte(`{"poll_ms":2500,"routes":["evil"],"wire_codec":"json-v1"}`), 0o600)

	env := map[string]string{
		"HOME":             base,
		"AGENT_BUS_CONFIG": cfgPath,
	}
	code, out, errOut := runCLITest(t, repo, env, "", "config", "explain", "--json")
	if code != ExitOK {
		t.Fatalf("config explain failed code=%d err=%s", code, errOut)
	}
	var explain map[string]any
	if err := json.Unmarshal([]byte(out), &explain); err != nil {
		t.Fatalf("parse config explain JSON: %v\n%s", err, out)
	}
	if explain["root"] != root {
		t.Fatalf("expected top-level root=%q, got %+v", root, explain["root"])
	}
	routes, ok := explain["routes"].([]any)
	if !ok || len(routes) != 1 || routes[0] != "local" {
		t.Fatalf("expected top-level routes=[local], got %+v", explain["routes"])
	}
	if explain["wire_codec"] != "auto" {
		t.Fatalf("expected top-level wire_codec=auto, got %+v", explain["wire_codec"])
	}
	if explain["backbone"] == nil {
		t.Fatalf("expected top-level backbone summary, got %+v", explain)
	}
	eff, _ := explain["effective"].(map[string]any)
	if eff == nil || eff["poll_ms"] != float64(2500) {
		t.Fatalf("expected effective.poll_ms=2500, got %+v", eff)
	}

	// Verify --help usage text documents all v2.5.x extension supervisor subcommands.
	code, helpOut, _ := runCLITest(t, repo, env, "", "--help")
	if code != ExitOK {
		t.Fatalf("--help exit=%d", code)
	}
	for _, sub := range []string{"supervisor", "restart", "unquarantine", "logs", "config"} {
		if !strings.Contains(helpOut, sub) {
			t.Fatalf("--help missing extension subcommand %q:\n%s", sub, helpOut)
		}
	}
}
