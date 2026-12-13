package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func runBin(t *testing.T, bin string, baseArgs []string, cwd string, env map[string]string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	all := append([]string{}, baseArgs...)
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, bin, all...)
	cmd.Dir = cwd
	envList := make([]string, 0, len(env)+2)
	if p := os.Getenv("PATH"); p != "" {
		envList = append(envList, "PATH="+p)
	}
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}
	cmd.Env = envList
	var outB, errB bytes.Buffer
	cmd.Stdout = &outB
	cmd.Stderr = &errB
	err := cmd.Run()
	return outB.String(), errB.String(), err
}

func buildGoBinary(t *testing.T, repoDir string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-bus")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/agent-bus")
	cmd.Dir = repoDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return bin
}

func startEmbeddedTestNats(t *testing.T) (string, func()) {
	t.Helper()
	opts := &natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	}
	s, err := natsserver.NewServer(opts)
	if err != nil {
		t.Fatalf("nats NewServer: %v", err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	return s.ClientURL(), s.Shutdown
}

func TestLiveGoNodeInteropFilesystemProtocolAndEnroll(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node required for interop check: %v", err)
	}
	repo := repoRootDir(t)
	nodeCLI := filepath.Join(repo, "scripts", "agent-bus")
	goBin := buildGoBinary(t, repo)

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	work := filepath.Join(tmp, "work")
	root := filepath.Join(tmp, "bus-root")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(root, 0o700)

	cfgObj := map[string]any{
		"agent":  "agent-alpha",
		"root":   root,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
		"protocol": map[string]any{
			"publishers": []string{"agent-alpha"},
		},
	}
	cfgBytes, _ := json.MarshalIndent(cfgObj, "", "  ")
	_ = os.WriteFile(cfgPath, cfgBytes, 0o600)

	envAlpha := map[string]string{
		"HOME":                       home,
		"XDG_CONFIG_HOME":            filepath.Join(home, ".config"),
		"XDG_STATE_HOME":             filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":           cfgPath,
		"AGENT_BUS_ROOT":             root,
		"AGENT_BUS_AGENT":            "agent-alpha",
		"AGENT_BUS_HOST":             "claude",
		"AGENT_BUS_SESSION_ID":       "node-alpha",
		"AGENT_BUS_CREDENTIAL_STORE": "file",
	}
	envBeta := map[string]string{
		"HOME":                       home,
		"XDG_CONFIG_HOME":            filepath.Join(home, ".config"),
		"XDG_STATE_HOME":             filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":           cfgPath,
		"AGENT_BUS_ROOT":             root,
		"AGENT_BUS_AGENT":            "agent-beta",
		"AGENT_BUS_HOST":             "codex",
		"AGENT_BUS_SESSION_ID":       "go-beta",
		"AGENT_BUS_CREDENTIAL_STORE": "file",
	}

	// 1. Node registers alpha & initializes + publishes signed protocol v1
	alphaEnsOut, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "identity", "ensure", "--json")
	if err != nil {
		t.Fatalf("node identity ensure: %v %s", err, errStr)
	}
	var alphaEns struct {
		Address string `json:"address"`
		Mailbox string `json:"mailbox"`
	}
	_ = json.Unmarshal([]byte(alphaEnsOut), &alphaEns)
	alphaAddr := alphaEns.Mailbox
	if alphaAddr == "" {
		alphaAddr = alphaEns.Address
	}
	if _, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "protocol", "init", "--json"); err != nil {
		t.Fatalf("node protocol init: %v %s", err, errStr)
	}
	protoMD := filepath.Join(tmp, "proto.md")
	_ = os.WriteFile(protoMD, []byte("# Team Protocol\n\nFollow rules.\n\n## Agent Bus rules\n\n```json\n{\"id\":\"agent-bus\",\"rules\":{\"PROGRESS\":{\"required\":[]}}}\n```\n"), 0o600)
	bundleJSON := filepath.Join(tmp, "bundle.json")
	compOut, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "protocol", "compile", "--source", "markdown", "--title", "Interop V1", "--in", protoMD, "--json")
	if err != nil {
		t.Fatalf("node protocol compile: %v %s", err, errStr)
	}
	var compMap map[string]any
	_ = json.Unmarshal([]byte(compOut), &compMap)
	bBytes, _ := json.Marshal(compMap["bundle"])
	_ = os.WriteFile(bundleJSON, bBytes, 0o600)

	showOut, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "protocol", "show", "--json")
	if err != nil {
		t.Fatalf("node protocol show: %v %s", err, errStr)
	}
	var showMap map[string]any
	_ = json.Unmarshal([]byte(showOut), &showMap)
	genRev, _ := showMap["revision"].(string)

	if _, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "protocol", "publish", "--expected", genRev, "--in", bundleJSON, "--json"); err != nil {
		t.Fatalf("node protocol publish: %v %s", err, errStr)
	}

	// 2. Go reads Node's signed protocol revision, reloads, sends to Node
	goShow, errStr, err := runBin(t, goBin, nil, work, envBeta, "protocol", "show", "--json")
	if err != nil {
		t.Fatalf("go protocol show: %v %s", err, errStr)
	}
	if !strings.Contains(goShow, "Interop V1") {
		t.Fatalf("go did not see Node's published protocol: %s", goShow)
	}
	if _, errStr, err := runBin(t, goBin, nil, work, envBeta, "identity", "ensure", "--meta", "role=backend", "--json"); err != nil {
		t.Fatalf("go identity ensure: %v %s", err, errStr)
	}
	if _, errStr, err := runBin(t, goBin, nil, work, envBeta, "protocol", "reload", "--json"); err != nil {
		t.Fatalf("go protocol reload: %v %s", err, errStr)
	}
	if _, errStr, err := runBin(t, goBin, nil, work, envBeta, "send", alphaAddr, "PROGRESS", "PROJ-42 Go to Node", "Hello from Go runtime", "--json"); err != nil {
		t.Fatalf("go send -> node: %v %s", err, errStr)
	}

	// 3. Node reloads, receives & verifies Go's signed envelope, and replies back to Go
	if _, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "protocol", "reload", "--json"); err != nil {
		t.Fatalf("node protocol reload: %v %s", err, errStr)
	}
	nodeInbox, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "inbox", "--all", "--json")
	if err != nil || !strings.Contains(nodeInbox, "PROJ-42 Go to Node") {
		t.Fatalf("node did not accept Go message: out=%s err=%s (%v)", nodeInbox, errStr, err)
	}
	var nodeRows []map[string]any
	_ = json.Unmarshal([]byte(nodeInbox), &nodeRows)
	msgID, _ := nodeRows[0]["id"].(string)
	if _, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "reply", msgID, "Verified in Node", "--json"); err != nil {
		t.Fatalf("node reply -> go: %v %s", err, errStr)
	}

	// Go verifies Node's signed reply
	goInbox, errStr, err := runBin(t, goBin, nil, work, envBeta, "inbox", "--json")
	if err != nil || !strings.Contains(goInbox, "Verified in Node") {
		t.Fatalf("go did not verify Node reply: out=%s err=%s (%v)", goInbox, errStr, err)
	}

	// 4. Live X25519 + HKDF-SHA256 + AES-256-GCM Enrollment Interop (Go request -> Node approve -> Go accept)
	homeGamma := filepath.Join(tmp, "home-gamma")
	cfgGamma := filepath.Join(homeGamma, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgGamma), 0o700)
	_ = os.WriteFile(cfgGamma, cfgBytes, 0o600)
	envGamma := map[string]string{
		"HOME":                       homeGamma,
		"XDG_CONFIG_HOME":            filepath.Join(homeGamma, ".config"),
		"XDG_STATE_HOME":             filepath.Join(homeGamma, ".local", "state"),
		"AGENT_BUS_CONFIG":           cfgGamma,
		"AGENT_BUS_ROOT":             root,
		"AGENT_BUS_AGENT":            "agent-gamma",
		"AGENT_BUS_HOST":             "antigravity",
		"AGENT_BUS_SESSION_ID":       "go-gamma",
		"AGENT_BUS_CREDENTIAL_STORE": "file",
	}
	// Make agent-alpha an approver in cfgPath + give local adapter
	cfgObj["registry"] = map[string]any{
		"approvers": []string{"agent-alpha"},
		"agents": map[string]any{
			"agent-alpha": map[string]any{"kind": "person", "may_send": "*"},
		},
	}
	cfgBytes2, _ := json.MarshalIndent(cfgObj, "", "  ")
	_ = os.WriteFile(cfgPath, cfgBytes2, 0o600)

	keyOut, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, "enroll", "key", "--json")
	if err != nil {
		t.Fatalf("node enroll key: %v %s", err, errStr)
	}
	var keyRes struct {
		PublicKey string `json:"public_key"`
	}
	_ = json.Unmarshal([]byte(keyOut), &keyRes)

	reqFile := filepath.Join(tmp, "enroll-req.txt")
	grantFile := filepath.Join(tmp, "enroll-grant.txt")
	reqOut, errStr, err := runBin(t, goBin, nil, work, envGamma, "enroll", "request", "--to", "agent-alpha", "--adapters", "local", "--approver-key", keyRes.PublicKey, "--out", reqFile, "--json")
	if err != nil {
		t.Fatalf("go enroll request: %v %s", err, errStr)
	}
	var reqRes map[string]any
	_ = json.Unmarshal([]byte(reqOut), &reqRes)
	words, _ := reqRes["words"].(string)

	wordArgs := append([]string{"enroll", "approve"}, strings.Fields(words)...)
	wordArgs = append(wordArgs, "--in", reqFile, "--out", grantFile, "--adapters", "local", "--json")
	if _, errStr, err := runBin(t, "node", []string{nodeCLI}, work, envAlpha, wordArgs...); err != nil {
		t.Fatalf("node enroll approve: %v %s", err, errStr)
	}

	accOut, errStr, err := runBin(t, goBin, nil, work, envGamma, "enroll", "accept", "--in", grantFile, "--approver-key", keyRes.PublicKey, "--json")
	if err != nil || !strings.Contains(accOut, `"approver": "agent-alpha"`) || !strings.Contains(accOut, `"local"`) {
		t.Fatalf("go enroll accept failed: out=%s err=%s (%v)", accOut, errStr, err)
	}
}

func TestLiveGoNodeBidirectionalNatsAuthorityInterop(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node required for interop check: %v", err)
	}
	repo := repoRootDir(t)
	nodeCLI := filepath.Join(repo, "scripts", "agent-bus")
	goBin := buildGoBinary(t, repo)

	url, shutdown := startEmbeddedTestNats(t)
	defer shutdown()

	runScenario := func(name, authRuntime string) {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			home := filepath.Join(tmp, "home")
			work := filepath.Join(tmp, "work")
			root := filepath.Join(tmp, "root")
			cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
			_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
			_ = os.MkdirAll(work, 0o755)
			_ = os.MkdirAll(root, 0o700)

			ns := "interop_" + authRuntime
			cfgObj := map[string]any{
				"agent":  "agent-auth",
				"root":   root,
				"routes": []string{"nats"},
				"adapters": map[string]any{
					"nats": map[string]any{
						"type":      "nats",
						"servers":   []string{url},
						"namespace": ns,
						"provision": true,
					},
				},
			}
			cb, _ := json.MarshalIndent(cfgObj, "", "  ")
			_ = os.WriteFile(cfgPath, cb, 0o600)

			baseEnv := func(agent string) map[string]string {
				return map[string]string{
					"HOME":                  home,
					"XDG_CONFIG_HOME":       filepath.Join(home, ".config"),
					"XDG_STATE_HOME":        filepath.Join(home, ".local", "state"),
					"AGENT_BUS_CONFIG":      cfgPath,
					"AGENT_BUS_ROOT":        root,
					"AGENT_BUS_AGENT":       agent,
					"AGENT_BUS_HOST":        "claude",
					"AGENT_BUS_SESSION_ID":  "sess-" + agent,
				}
			}

			// Provision streams first
			if _, errStr, err := runBin(t, goBin, nil, work, baseEnv("agent-auth"), "nats", "provision", "--json"); err != nil {
				t.Fatalf("nats provision: %v %s", err, errStr)
			}

			// Start NATS authority under chosen runtime (Go or Node)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var authCmd *exec.Cmd
			if authRuntime == "go" {
				authCmd = exec.CommandContext(ctx, goBin, "nats", "serve", "nats")
			} else {
				authCmd = exec.CommandContext(ctx, "node", nodeCLI, "nats", "serve", "nats")
			}
			authCmd.Dir = work
			envList := []string{"PATH=" + os.Getenv("PATH")}
			for k, v := range baseEnv("agent-auth") {
				envList = append(envList, k+"="+v)
			}
			authCmd.Env = envList
			var authErr syncBuffer
			authCmd.Stderr = &authErr
			if err := authCmd.Start(); err != nil {
				t.Fatalf("start %s authority: %v", authRuntime, err)
			}
			defer func() {
				cancel()
				_ = authCmd.Wait()
			}()

			// Wait briefly for authority RPC subscriptions via live NATS list RPC (`room sync`)
			var clientA, clientB string
			var argsA, argsB []string
			if authRuntime == "go" {
				clientA, argsA = "node", []string{nodeCLI}
				clientB, argsB = goBin, nil
			} else {
				clientA, argsA = goBin, nil
				clientB, argsB = "node", []string{nodeCLI}
			}

			var ready bool
			for i := 0; i < 60; i++ {
				if _, _, err := runBin(t, clientA, argsA, work, baseEnv("agent-one"), "room", "sync", "--json"); err == nil {
					ready = true
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !ready {
				t.Fatalf("%s authority did not become ready: stderr=%s", authRuntime, authErr.String())
			}

			if _, errStr, err := runBin(t, clientA, argsA, work, baseEnv("agent-one"), "identity", "ensure", "--json"); err != nil {
				t.Fatalf("clientA ensure: %v %s", err, errStr)
			}
			ensBOut, errStr, err := runBin(t, clientB, argsB, work, baseEnv("agent-two"), "identity", "ensure", "--json")
			if err != nil {
				t.Fatalf("clientB ensure: %v %s", err, errStr)
			}
			var ensB struct {
				Mailbox string `json:"mailbox"`
				Address string `json:"address"`
			}
			_ = json.Unmarshal([]byte(ensBOut), &ensB)
			targetB := ensB.Mailbox
			if targetB == "" {
				targetB = ensB.Address
			}
			if targetB == "" {
				targetB = "agent-two"
			}
			if _, errStr, err := runBin(t, clientA, argsA, work, baseEnv("agent-one"), "room", "create", "nats-room", "--ref", "https://example.test/r/1", "--json"); err != nil {
				t.Fatalf("clientA room create: %v %s (authErr=%s)", err, errStr, authErr.String())
			}
			if _, errStr, err := runBin(t, clientB, argsB, work, baseEnv("agent-two"), "room", "list", "--json"); err != nil {
				t.Fatalf("clientB room list: %v %s", err, errStr)
			}
			if out, errStr, err := runBin(t, clientA, argsA, work, baseEnv("agent-one"), "room", "invite", "nats-room", targetB, "--json"); err != nil {
				t.Fatalf("clientA invite: %v out=%s err=%s", err, out, errStr)
			}
			if _, errStr, err := runBin(t, clientB, argsB, work, baseEnv("agent-two"), "room", "join", "nats-room", "--json"); err != nil {
				t.Fatalf("clientB join: %v %s", err, errStr)
			}
			subj := fmt.Sprintf("PROJ-77 %s authority", authRuntime)
			if _, errStr, err := runBin(t, clientA, argsA, work, baseEnv("agent-one"), "send", "nats-room", "HANDOFF", subj, "wire check", "--json"); err != nil {
				t.Fatalf("clientA send: %v %s", err, errStr)
			}
			got, errStr, err := runBin(t, clientB, argsB, work, baseEnv("agent-two"), "inbox", "--json")
			if err != nil || !strings.Contains(got, subj) {
				t.Fatalf("clientB inbox missing %q: out=%s err=%s (%v)", subj, got, errStr, err)
			}
		})
	}

	runScenario("GoAuthority_NodeAndGoClients", "go")
	runScenario("NodeAuthority_GoAndNodeClients", "node")
}

func TestNatsPauseResumeKillSwitchWithoutConfiguredAgent(t *testing.T) {
	natsURL, shutdown := startEmbeddedTestNats(t)
	defer shutdown()

	// Start in-process NATS authority so sends after resume deliver end-to-end.
	authCtx, authCancel := context.WithCancel(context.Background())
	defer authCancel()
	authCC := natsutil.ClientConfig{Servers: []string{natsURL}, Namespace: "pausetest", Provision: true}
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
	work := filepath.Join(tmp, "work")
	homeA := filepath.Join(tmp, "home-a")
	homeB := filepath.Join(tmp, "home-b")
	rootA := filepath.Join(tmp, "root-a")
	rootB := filepath.Join(tmp, "root-b")
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(filepath.Join(homeA, ".config", "agent-bus"), 0o700)
	_ = os.MkdirAll(filepath.Join(homeB, ".config", "agent-bus"), 0o700)

	mkCfg := func(root string) []byte {
		doc := map[string]any{
			"root":   root,
			"routes": []string{"nats"},
			"adapters": map[string]any{
				"nats": map[string]any{
					"type":      "nats",
					"servers":   []string{natsURL},
					"namespace": "pausetest",
					"provision": true,
				},
			},
			"directory": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": "pausetest",
				"provision": true,
			},
			"mailbox": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": "pausetest",
				"provision": true,
			},
		}
		b, _ := json.MarshalIndent(doc, "", "  ")
		return b
	}
	cfgA := filepath.Join(homeA, ".config", "agent-bus", "config.json")
	cfgB := filepath.Join(homeB, ".config", "agent-bus", "config.json")
	_ = os.WriteFile(cfgA, mkCfg(rootA), 0o600)
	_ = os.WriteFile(cfgB, mkCfg(rootB), 0o600)

	// Explicitly leave AGENT_BUS_AGENT unset so endpoint resolves from session identity.
	envA := map[string]string{
		"HOME":             homeA,
		"XDG_CONFIG_HOME":  filepath.Join(homeA, ".config"),
		"AGENT_BUS_CONFIG": cfgA,
		"AGENT_BUS_HOST":   "claude",
	}
	envB := map[string]string{
		"HOME":             homeB,
		"XDG_CONFIG_HOME":  filepath.Join(homeB, ".config"),
		"AGENT_BUS_CONFIG": cfgB,
		"AGENT_BUS_HOST":   "codex",
	}

	code, outA, errA := runCLITest(t, work, envA, "", "identity", "ensure", "--json")
	if code != ExitOK {
		t.Fatalf("identity ensure A failed: %s", errA)
	}
	code, outB, errB := runCLITest(t, work, envB, "", "identity", "ensure", "--json")
	if code != ExitOK {
		t.Fatalf("identity ensure B failed: %s", errB)
	}
	var idA, idB map[string]any
	_ = json.Unmarshal([]byte(outA), &idA)
	_ = json.Unmarshal([]byte(outB), &idB)
	addrB, _ := idB["address"].(string)
	if addrB == "" {
		t.Fatalf("missing address B: %s", outB)
	}

	// 1. Pause nats on A and verify status reports paused=true and send fails with paused error.
	code, _, errOut := runCLITest(t, work, envA, "", "pause", "nats", "--reason", "kill-switch-test", "--json")
	if code != ExitOK {
		t.Fatalf("pause nats failed code=%d err=%s", code, errOut)
	}
	code, stOut, errOut := runCLITest(t, work, envA, "", "status", "--json")
	if code != ExitOK {
		t.Fatalf("status failed code=%d err=%s", code, errOut)
	}
	var st map[string]any
	_ = json.Unmarshal([]byte(stOut), &st)
	adaptersMap, _ := st["adapters"].(map[string]any)
	natsInfo, _ := adaptersMap["nats"].(map[string]any)
	if natsInfo["paused"] != true {
		t.Fatalf("expected status adapters.nats.paused=true, got %s", stOut)
	}
	code, sendOut, errOut := runCLITest(t, work, envA, "", "send", "--to", addrB, "--marker", "PROGRESS", "--subject", "blocked", "--body", "must not deliver", "--json")
	if code == ExitOK || !strings.Contains(errOut, "route nats is paused") {
		t.Fatalf("expected send while nats paused to fail with 'route nats is paused', got code=%d out=%s err=%s", code, sendOut, errOut)
	}

	// 2. Resume nats and verify send succeeds cleanly.
	code, _, errOut = runCLITest(t, work, envA, "", "resume", "nats", "--json")
	if code != ExitOK {
		t.Fatalf("resume nats failed code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLITest(t, work, envA, "", "send", "--to", addrB, "--marker", "PROGRESS", "--subject", "resumed", "--body", "sent after resume", "--json")
	if code != ExitOK {
		t.Fatalf("send after resume failed code=%d err=%s", code, errOut)
	}

	// 3. pause ALL / resume ALL also blocks and unblocks cleanly.
	code, _, errOut = runCLITest(t, work, envA, "", "pause", "ALL", "--json")
	if code != ExitOK {
		t.Fatalf("pause ALL failed code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLITest(t, work, envA, "", "send", "--to", addrB, "--marker", "PROGRESS", "--subject", "blocked-all", "--body", "must not deliver", "--json")
	if code == ExitOK || !strings.Contains(errOut, "route nats is paused") {
		t.Fatalf("expected send while ALL paused to fail with 'route nats is paused', code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLITest(t, work, envA, "", "resume", "ALL", "--json")
	if code != ExitOK {
		t.Fatalf("resume ALL failed code=%d err=%s", code, errOut)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}
