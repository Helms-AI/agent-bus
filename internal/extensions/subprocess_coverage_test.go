package extensions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// Re-exec the test binary as a real worker. Health acts as a barrier after
// notifications, so assertions never depend on pipe timing or sleeps.
type coverageWorkerFrame struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params struct {
		ID       string   `json:"id"`
		IDs      []string `json:"ids"`
		Reason   string   `json:"reason"`
		Backbone string   `json:"backbone"`
		Mode     string   `json:"mode"`
	} `json:"params"`
}

func TestSubprocessCoverageWorker(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--extension-fixture" {
		return
	}
	scenario := os.Args[len(os.Args)-1]
	scanner := bufio.NewScanner(os.Stdin)
	var acks, rejects []string
	polls, deliveries := 0, 0
	for scanner.Scan() {
		var req coverageWorkerFrame
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
		result := `null`
		switch req.Method {
		case "initialize":
			switch scenario {
			case "invalid":
				result = "false"
			case "empty":
				result = `{}`
			case "protocol":
				result = `{"protocol_version":9,"capabilities":{"replicate":true}}`
			case "capability":
				result = `{"capabilities":{"replicate":true}}`
			case "reject":
				fmt.Printf("{\"id\":%d,\"error\":{\"message\":\"initialization failed\"}}\n", req.ID)
				continue
			default:
				if req.Params.Mode != ModeBridge || req.Params.Backbone != "nats" {
					t.Fatal("missing initialization parameters")
				}
				fmt.Println("   \nnot a frame\n[]")
				fmt.Println(`{"id":9999,"result":{}}`)
				fmt.Println(`{"method":"inbound","params":{"id":"push"}}`)
				fmt.Println(`{"method":"inbound","params":{"id":"overflow"}}`)
				result = `{"protocol_version":1,"capabilities":{"replicate":true,"ingest":true},"supports_batch":true,"pollInbound":true}`
			}
		case "pollInbound":
			if scenario == "retry" {
				result = "false"
				break
			}
			polls++
			switch polls {
			case 1:
				result = `[{"id":"pull"}]`
			case 2:
				result = `{"items":[{"id":"nested"}]}`
			default:
				fmt.Printf("{\"id\":%d,\"error\":{\"message\":\"poll unavailable\",\"data\":{\"code\":\"poll_failed\"}}}\n", req.ID)
				continue
			}
		case "ackInbound":
			acks = append(acks, req.Params.IDs...)
			continue
		case "nackInbound":
			rejects = append(rejects, req.Params.ID+"="+req.Params.Reason)
			continue
		case "health":
			if scenario == "retry" {
				result = "{}"
				break
			}
			if scenario == "exit" {
				fmt.Fprintln(os.Stderr, "worker ended")
				os.Exit(7)
			}
			if scenario == "unhealthy" {
				fmt.Printf("{\"id\":%d,\"error\":{\"message\":\"waiting on upstream\"}}\n", req.ID)
				continue
			}
			result = fmt.Sprintf(`{"acked":%q,"rejected":%q}`, strings.Join(acks, ","), strings.Join(rejects, ","))
		case "event", "eventBatch":
			deliveries++
			if scenario == "retry" {
				if deliveries < 3 {
					code := "false"
					if deliveries == 2 {
						code = `""`
					}
					fmt.Printf(`{"id":%d,"error":{"message":"retry","data":{"code":%s}}}`+"\n", req.ID, code)
					continue
				}
				result = "true"
			}
		case "shutdown":
			// This worker has no per-request metadata to return.
		default:
			t.Fatalf("unexpected worker method %q", req.Method)
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n", req.ID, result)
		if req.Method == "shutdown" {
			return
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
}

func coverageSubprocess(t *testing.T, opts SubprocessOptions) *SubprocessExtension {
	t.Helper()
	ext, err := NewSubprocessExtension(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ext.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return ext
}

func coverageBridge(t *testing.T, scenario string) *SubprocessExtension {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return coverageSubprocess(t, SubprocessOptions{
		Command: exe, Args: []string{"-test.run=^TestSubprocessCoverageWorker$", "--", "--extension-fixture", scenario},
		Mode: ModeBridge, MaxInboundQueue: 1, Cwd: t.TempDir(),
		EnvVars: []string{"GORACE"}, Env: map[string]string{"GORACE": "atexit_sleep_ms=0"},
	})
}

func TestSubprocessCoverageLifecycle(t *testing.T) {
	ctx, ec := t.Context(), ExtensionContext{}
	ext := coverageBridge(t, "bridge")
	if ext.PID() != 0 || ext.ExitCh() != nil || len(ext.RecentStderr(1)) != 0 {
		t.Fatal("unexpected worker before start")
	}
	if err := ext.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	h, err := ext.Health(ctx)
	if err != nil || h["ok"] != false || h["code"] != "process_exited" || h["detail"] != "subprocess is not running" {
		t.Fatalf("before start: %v %v", h, err)
	}
	if err := ext.Start(ctx, ec); err != nil {
		t.Fatal(err)
	}
	pid, exited := ext.PID(), ext.ExitCh()
	if pid <= 0 || exited == nil || !ext.Capabilities().Ingest {
		t.Fatal("no active bridge")
	}
	if err := ext.Start(ctx, ec); err != nil || ext.PID() != pid || ext.ExitCh() != exited {
		t.Fatalf("second start replaced live worker: %v", err)
	}
	if err := ext.OnPause(ctx, ec); err != nil {
		t.Fatal(err)
	}
	if err := ext.OnResume(ctx, ec); err != nil {
		t.Fatal(err)
	}

	pushed, err := ext.PollInbound(ctx, ec)
	if err != nil || len(pushed.Items) != 2 || pushed.Items[0].ID != "push" || pushed.Items[1].ID != "pull" {
		t.Fatalf("bounded push + poll: %+v %v", pushed, err)
	}
	nested, err := ext.PollInbound(ctx, ec)
	if err != nil || len(nested.Items) != 1 || nested.Items[0].ID != "nested" {
		t.Fatalf("second poll: %+v %v", nested, err)
	}
	if got, err := ext.PollInbound(ctx, ec); got != nil || !buserr.HasCode(err, "poll_failed") {
		t.Fatalf("poll failure: %+v %v", got, err)
	}
	wrapped := InboundItem{ID: "wrapper", Envelope: &envelope.Envelope{ID: "original"}}
	if err := ext.AckInbound(ctx, []InboundItem{wrapped, pushed.Items[0], {}}, ec); err != nil {
		t.Fatal(err)
	}
	for _, item := range []InboundItem{wrapped, {}, nested.Items[0]} {
		var reason error
		if item.ID == "nested" {
			reason = errors.New("invalid input")
		}
		if err := ext.NackInbound(ctx, item, reason, ec); err != nil {
			t.Fatal(err)
		}
	}
	h, err = ext.Health(ctx)
	if err != nil || h["ok"] != true || h["acked"] != "original,push" || h["rejected"] != "original=rejected,nested=invalid input" {
		t.Fatalf("notification order: %v %v", h, err)
	}

	event := BackboneEvent{Kind: "runtime", ID: "first"}
	loop := BackboneEvent{Kind: "post", Envelope: &envelope.Envelope{Via: []string{ext.Name()}}}
	if got, err := ext.OnEvent(ctx, loop, ec); err != nil || got["reason"] != "loop" {
		t.Fatalf("loop: %v %v", got, err)
	}
	if got, err := ext.OnEvent(ctx, event, ec); err != nil || got["delivered"] != true {
		t.Fatalf("first event: %v %v", got, err)
	}
	if got, err := ext.OnEvent(ctx, event, ec); err != nil || got["duplicate"] != true {
		t.Fatalf("retry: %v %v", got, err)
	}
	batch := []BackboneEvent{loop, event, {Kind: "runtime", ID: "second"}}
	if got, err := ext.OnBatch(ctx, batch, ec); err != nil || got["delivered"] != 1 {
		t.Fatalf("batch: %v %v", got, err)
	}
	if got, err := ext.OnBatch(ctx, batch, ec); err != nil || got["delivered"] != 0 {
		t.Fatalf("batch retry: %v %v", got, err)
	}

	if err := ext.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	default:
		t.Fatal("Stop returned before exit")
	}
	if ext.PID() != 0 {
		t.Fatal("PID survived shutdown")
	}
	if _, err := ext.OnEvent(ctx, event, ec); !buserr.HasCode(err, "process_exited") {
		t.Fatalf("event after stop: %v", err)
	}
	if _, err := ext.OnBatch(ctx, batch, ec); !buserr.HasCode(err, "process_exited") {
		t.Fatalf("batch after stop: %v", err)
	}
	if err := ext.Start(ctx, ec); err != nil || ext.PID() == 0 || ext.ExitCh() == exited {
		t.Fatalf("restart failed: %v", err)
	}
}

func TestSubprocessCoverageInitialization(t *testing.T) {
	for _, tc := range []struct{ scenario, code string }{{"invalid", "bad_extension"}, {"empty", "bad_extension"}, {"protocol", "unsupported_protocol"}, {"capability", "bad_extension"}, {"reject", "extension_error"}} {
		t.Run(tc.scenario, func(t *testing.T) {
			ext := coverageBridge(t, tc.scenario)
			if err := ext.Start(t.Context(), ExtensionContext{}); !buserr.HasCode(err, tc.code) {
				t.Fatalf("wanted %s, got %v", tc.code, err)
			}
			if ext.PID() != 0 {
				t.Fatal("worker left running")
			}
			select {
			case <-ext.ExitCh():
			default:
				t.Fatal("failed worker was not reaped")
			}
		})
	}
}

func TestSubprocessCoverageHealthFailures(t *testing.T) {
	for _, tc := range []struct{ scenario, code, detail string }{{"exit", "process_exited", "exit status 7"}, {"unhealthy", "extension_error", "waiting on upstream"}} {
		t.Run(tc.scenario, func(t *testing.T) {
			ctx := t.Context()
			ext := coverageBridge(t, tc.scenario)
			if err := ext.Start(ctx, ExtensionContext{}); err != nil {
				t.Fatal(err)
			}
			h, err := ext.Health(ctx)
			detail, _ := h["detail"].(string)
			if err != nil || h["ok"] != false || h["code"] != tc.code || !strings.Contains(detail, tc.detail) {
				t.Fatalf("health response: %v %v", h, err)
			}
			if tc.scenario == "exit" {
				select {
				case <-ext.ExitCh():
				case <-time.After(3 * time.Second):
					t.Fatal("worker not reaped")
				}
				if !slices.Contains(ext.RecentStderr(0), "worker ended") {
					t.Fatal("missing worker diagnostic")
				}
				h, err = ext.Health(ctx)
				if err != nil || h["detail"] != "exit status 7" || ext.PID() != 0 {
					t.Fatalf("post-exit health: %v %v", h, err)
				}
			}
		})
	}
}

func TestSubprocessCoveragePinningAndConfig(t *testing.T) {
	root := t.TempDir()
	invalid := []SubprocessOptions{
		{Command: " "}, {Command: "node", EnvVars: []string{"1BAD"}}, {Command: "node", SHA256: "short"},
	}
	for _, opts := range invalid {
		if _, err := NewSubprocessExtension(opts); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("accepted invalid options: %v", err)
		}
	}
	script := filepath.Join(root, "worker.mjs")
	if err := os.WriteFile(script, []byte(testNodeWorkerScript), 0600); err != nil {
		t.Fatal(err)
	}
	digest := shaHex([]byte(testNodeWorkerScript))
	ext := coverageSubprocess(t, SubprocessOptions{Cwd: root, Command: "node", Args: []string{"", "--no-warnings", "worker.mjs"},
		SHA256: strings.ToUpper(digest), TimeoutMS: 2500, ShutdownTimeoutMS: 900, MaxFrameBytes: 8192, MaxInboundQueue: 10,
		Rooms: []string{"notes"}, Markers: []string{"info"}})
	target, err := ext.resolvePinTarget()
	if err != nil || target != script || verifySubprocessSHA256(target, ext.sha256Hex) != nil {
		t.Fatalf("script pin: %q %v", target, err)
	}
	if !slices.Equal(ext.MarkerFilters(), []string{"INFO"}) || !slices.Equal(ext.RoomFilters(), []string{"notes"}) || ext.Type() != "subprocess" ||
		ext.timeoutMS != 2500 || ext.shutdownTimeoutMS != 900 || ext.maxFrameBytes != 8192 || ext.maxInboundQueue != 10 {
		t.Fatal("lost configured limits or filters")
	}
	if err := os.WriteFile(script, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ext.Start(t.Context(), ExtensionContext{}); !buserr.HasCode(err, "digest_mismatch") || ext.ExitCh() != nil {
		t.Fatalf("changed script launched: %v", err)
	}
	noScript := coverageSubprocess(t, SubprocessOptions{Command: "node", Args: []string{"--version"}, SHA256: digest})
	if err := noScript.Start(t.Context(), ExtensionContext{}); !buserr.HasCode(err, "digest_mismatch") {
		t.Fatalf("interpreter pin: %v", err)
	}
	if err := verifySubprocessSHA256(root, digest); !buserr.HasCode(err, "digest_mismatch") {
		t.Fatalf("directory pin: %v", err)
	}
	missing := coverageSubprocess(t, SubprocessOptions{Command: "missing-runtime-fixture", Cwd: root})
	if path, err := missing.resolvePinTarget(); err != nil || path != filepath.Join(root, missing.command) {
		t.Fatalf("missing command path: %q %v", path, err)
	}
	if err := missing.Start(t.Context(), ExtensionContext{}); !buserr.HasCode(err, "process_exited") {
		t.Fatalf("missing executable: %v", err)
	}
	if runtime.GOOS != "windows" {
		native := coverageSubprocess(t, SubprocessOptions{Command: "cat"})
		resolved, err := exec.LookPath("cat")
		if err != nil {
			t.Fatal(err)
		}
		if path, err := native.resolvePinTarget(); err != nil || path != resolved {
			t.Fatalf("PATH pin: %q %v", path, err)
		}
	}
}

func TestSubprocessCoverageLogsAndFrameErrors(t *testing.T) {
	ext := coverageSubprocess(t, SubprocessOptions{Command: "fixture", MaxFrameBytes: 4096})
	ext.readStderr(strings.NewReader("old\n" + strings.Repeat("entry\n", maxStderrRingLines-1) + strings.Repeat("x", 600) + "\n"))
	lines := ext.RecentStderr(0)
	if len(lines) != maxStderrRingLines || lines[0] != "entry" || len(lines[len(lines)-1]) != 512 {
		t.Fatal("incorrect stderr limits")
	}
	lines[len(lines)-1] = "changed"
	if got := ext.RecentStderr(1); !slices.Equal(got, []string{strings.Repeat("x", 512)}) {
		t.Fatal("worker stderr mutated by caller")
	}
	if len(ext.RecentStderr(999)) != maxStderrRingLines {
		t.Fatal("large limit lost stderr")
	}
	for _, tc := range []struct {
		reader io.Reader
		code   string
	}{
		{strings.NewReader(strings.Repeat("x", 5000)), "frame_too_large"},
		{iotest.ErrReader(io.ErrUnexpectedEOF), "process_exited"},
	} {
		ch := make(chan rpcResponse, 1)
		ext.pending[1] = rpcPending{ch: ch}
		ext.readStdout(tc.reader)
		select {
		case res := <-ch:
			if !buserr.HasCode(res.err, tc.code) {
				t.Fatalf("read failure: %v", res.err)
			}
		default:
			t.Fatal("stranded waiter")
		}
		if len(ext.pending) != 0 {
			t.Fatal("pending requests after read failure")
		}
	}
	ext.readStdout(strings.NewReader(`{"method":"other"}
{"method":"inbound"}
{"method":"inbound","params":{"id":false}}
{"id":"unknown","result":true}
`))
	if len(ext.inboundQueue) != 0 {
		t.Fatal("malformed notification accepted")
	}
}

type coverageInput struct {
	bytes.Buffer
	failed bool
}

func (w *coverageInput) Write(p []byte) (int, error) {
	if w.failed {
		return 0, io.ErrClosedPipe
	}
	return w.Buffer.Write(p)
}
func (w *coverageInput) Close() error { return nil }

func TestSubprocessCoverageRPCFailures(t *testing.T) {
	ext := coverageSubprocess(t, SubprocessOptions{Command: "fixture"})
	ctx := t.Context()
	if _, err := ext.rpcCall(ctx, "event", nil, time.Second); !buserr.HasCode(err, "process_exited") {
		t.Fatalf("offline call: %v", err)
	}
	ext.rpcNotify("ackInbound", nil)
	input := &coverageInput{}
	ext.alive = true
	ext.stdin = input
	if _, err := ext.rpcCall(ctx, "event", make(chan int), time.Second); err == nil || len(ext.pending) != 0 {
		t.Fatal("invalid payload installed pending request")
	}
	ext.rpcNotify("ackInbound", make(chan int))
	if input.Len() != 0 {
		t.Fatal("invalid requests written")
	}
	input.failed = true
	if _, err := ext.rpcCall(ctx, "event", nil, time.Second); !buserr.HasCode(err, "process_exited") || len(ext.pending) != 0 {
		t.Fatalf("write failure: %v", err)
	}
	input.failed = false
	if _, err := ext.rpcCall(ctx, "event", nil, time.Millisecond); !buserr.HasCode(err, "timeout") || len(ext.pending) != 0 {
		t.Fatalf("timeout: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ext.rpcCall(canceled, "event", nil, time.Second); !buserr.HasCode(err, "aborted") {
		t.Fatalf("cancel: %v", err)
	}
	ext.rejectAllPending(io.EOF)
	if len(ext.pending) != 0 {
		t.Fatal("pending requests after disconnect")
	}
}

func TestSubprocessCoverageProcessCleanup(t *testing.T) {
	configureProcessGroup(nil)
	for _, stop := range []func(*exec.Cmd){terminateProcessGroup, killProcessGroup} {
		stop(nil)
		stop(&exec.Cmd{})
		for _, group := range []bool{false, true} {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSubprocessCoverageWorker$", "--", "--extension-fixture", "bridge")
			if group {
				configureProcessGroup(cmd)
			}
			// An open stdin keeps this worker waiting for its first frame.
			input, err := cmd.StdinPipe()
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				cancel()
				t.Fatal(err)
			}
			stop(cmd)
			err = cmd.Wait()
			_ = input.Close()
			timedOut := ctx.Err() != nil
			cancel()
			if timedOut || err == nil || cmd.ProcessState == nil || cmd.ProcessState.Success() {
				t.Fatalf("worker cleanup (group %t): %v", group, err)
			}
		}
	}
}

func TestSubprocessCoverageDriver(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := NewFilePackageStore(root)
	driver, err := ResolveRuntimeDriver(&InstalledExtensionRecord{})
	if err != nil || driver.Kind() != "subprocess" {
		t.Fatalf("default driver: %v", err)
	}
	rec, archive := packageStoreFixture(t, "worker", "1.0.0", testNodeWorkerScript)
	if ext, err := driver.Build(ctx, store, rec, root, nil); err == nil || ext != nil {
		t.Fatal("built without an archive")
	}
	if err := store.PutPackage(ctx, rec, archive); err != nil {
		t.Fatal(err)
	}
	rec.Manifest.Runtime.MinVersion = "9999.0.0"
	if ext, err := driver.Build(ctx, store, rec, root, nil); ext != nil || !buserr.HasCode(err, "runtime_incompatible") {
		t.Fatalf("incompatible command: %v", err)
	}
	rec.Manifest.Runtime.MinVersion = ""
	if err := os.WriteFile(filepath.Join(root, "extensions", "data"), []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	if ext, err := driver.Build(ctx, store, rec, root, nil); ext != nil || !buserr.HasCode(err, "io") {
		t.Fatalf("invalid data path: %v", err)
	}
	if runtime.GOOS != "windows" {
		probes := t.TempDir()
		for name, version := range map[string]string{"node": "preview", "python3": "3.13.1"} {
			if err := os.WriteFile(filepath.Join(probes, name), []byte("#!/bin/sh\necho "+version+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		caps := DetectRuntimeCapabilities(ctx, map[string]string{"PATH": probes})
		if len(caps) != 5 || !caps[1].Available || caps[1].Version != "preview" || !caps[2].Available || caps[2].Version != "3.13.1" {
			t.Fatalf("probe versions: %+v", caps)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		caps = DetectRuntimeCapabilities(canceled, map[string]string{"PATH": probes})
		if !caps[0].Available || caps[1].Version != "" || caps[2].Version != "" {
			t.Fatalf("aborted probes: %+v", caps)
		}
	}
}

func TestSubprocessCoverageFactory(t *testing.T) {
	deps := FactoryDeps{Agent: "owner"}
	if _, err := CreateExtension("unregistered", nil, deps); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unknown factory: %v", err)
	}
	if err := CheckExtension(nil); !buserr.HasCode(err, "bad_extension") {
		t.Fatalf("nil plugin: %v", err)
	}
	for _, mode := range []string{"", ModeTap} {
		cfg := map[string]any{"mode": mode, "enabled": false, "max_events": int64(5)}
		tap, err := CreateExtension("wiretap", cfg, deps)
		if err != nil || tap.Mode() != ModeTap || tap.Enabled() || tap.(*WiretapExtension).maxEvents != 5 {
			t.Fatalf("tap defaults: %v", err)
		}
		cfg["url"] = "https://events.example.test/receive"
		cfg["headers"] = map[string]string{"X-Format": "compact"}
		hook, err := CreateExtension("webhook", cfg, deps)
		want := ModeReplicate
		if mode != "" {
			want = mode
		}
		if err != nil || hook.Mode() != want || hook.Enabled() {
			t.Fatalf("webhook %q: %v", mode, err)
		}
	}
	for _, mode := range []string{"", ModeBridge} {
		cfg := map[string]any{"mode": mode, "max_adapters": 3, "users": map[string]any{"writer": "editor", "skipped": false}}
		want := deps.Agent
		if mode != "" {
			want = "editor"
			cfg["agent"] = want
		}
		slack, err := CreateExtension("slack", cfg, deps)
		if err != nil || slack.(*SlackExtension).agent != want || slack.(*SlackExtension).maxAdapters != 3 {
			t.Fatalf("agent selection: %v", err)
		}
		dummy, err := CreateExtension("fake", map[string]any{"mode": mode, "enabled": "not a boolean"}, deps)
		if err != nil || !dummy.Enabled() || dummy.Type() != "fake" {
			t.Fatalf("fake defaults: %v", err)
		}
	}
	// Exercise the real JSON boundary, including numeric limits and mixed arrays.
	var cfg map[string]any
	if err := json.Unmarshal([]byte(`{"type":"subprocess","command":"fixture","enabled":false,
 "capabilities":{"replicate":true,"rooms":true},"timeout_ms":867,"markers":["answer",42]}`), &cfg); err != nil {
		t.Fatal(err)
	}
	plug, err := CreateExtension("sample", cfg, deps)
	if err != nil || plug.Enabled() || plug.Mode() != ModeReplicate || !slices.Equal(plug.MarkerFilters(), []string{"ANSWER"}) ||
		plug.(*SubprocessExtension).timeoutMS != 867 || !plug.Capabilities().Rooms {
		t.Fatalf("subprocess options: %v", err)
	}
	for _, mode := range []string{ModeBridge, ModeReplicate, "other"} {
		cfg["mode"] = mode
		cfg["capabilities"] = map[string]any{"ingest": true}
		if _, err := CreateExtension("sample", cfg, deps); !buserr.HasCode(err, "bad_extension") {
			t.Fatalf("inconsistent %s capabilities: %v", mode, err)
		}
	}
}

func TestSubprocessCoverageViaAndSanitization(t *testing.T) {
	if HasVia(nil, "reader") || ScrubEnvelope(nil) != nil {
		t.Fatal("missing message acquired fields")
	}
	if _, err := StampVia(nil, "reader"); !buserr.HasCode(err, "invalid_envelope") {
		t.Fatalf("nil envelope: %v", err)
	}
	original := makeTestEnv(t, "sample", "writer", "reader", "Summary", "Text", "relay")
	if HasVia(original, "") {
		t.Fatal("blank hop matched")
	}
	stamped, err := StampVia(original, "", "relay", "review", "review")
	if err != nil || !slices.Equal(stamped.Via, []string{"relay", "review"}) || len(original.Via) != 1 {
		t.Fatalf("via clone: %v", err)
	}
	if _, err := StampVia(original, "invalid hop"); !buserr.HasCode(err, "bad_extension") {
		t.Fatalf("invalid hop: %v", err)
	}
	hops := make([]string, envelope.MaxViaCount)
	for i := range hops {
		hops[i] = fmt.Sprintf("hop%d", i)
	}
	if _, err := StampVia(original, hops...); !buserr.HasCode(err, "loop_limit") {
		t.Fatalf("via limit: %v", err)
	}

	original.Refs = []string{"   ", "ref file", strings.Repeat("r", envelope.MaxRefLength+1)}
	original.Thread = strings.Repeat("t", envelope.MaxThreadLength+2)
	cleaned := ScrubEnvelope(original, func(field string) string {
		switch field {
		case "Summary":
			return ""
		case "Text":
			return "two\x00parts"
		}
		return field
	})
	if cleaned.Subject != "[redacted]" || cleaned.Body != "twoparts" || len(cleaned.Thread) != envelope.MaxThreadLength ||
		!slices.Equal(cleaned.Refs, []string{"reffile", strings.Repeat("r", envelope.MaxRefLength)}) {
		t.Fatal("did not normalize fields before validation")
	}
	if original.Subject != "Summary" || len(original.Refs) != 3 {
		t.Fatal("mutated original envelope")
	}
	original.Thread = "  "
	if got := ScrubEnvelope(original, nil); got.Thread != "general" {
		t.Fatalf("empty thread: %q", got.Thread)
	}
	if got := cleanCtrlSpaces("a\tb\x7fc", 4); got != "a b " {
		t.Fatalf("control normalization: %q", got)
	}
	if got := cleanCtrlSpaces("a\nb", 0); got != "a b" {
		t.Fatalf("unbounded normalization: %q", got)
	}
}

func TestSubprocessCoverageRouting(t *testing.T) {
	room := "notes"
	for _, event := range []BackboneEvent{
		{Kind: "post", Envelope: &envelope.Envelope{Room: &room}},
		{Kind: "create", Room: map[string]any{"name": room}},
		{Kind: "update", Name: room}, {Kind: "members", Name: room}, {Kind: "archive", Name: room},
	} {
		got, ok := roomNameOf(event)
		if !ok || got != room {
			t.Fatalf("lost room for %q", event.Kind)
		}
	}
	for _, event := range []BackboneEvent{{Kind: "create", Room: map[string]any{"name": false}}, {Kind: "create"}, {Kind: "post"}, {Kind: "update"}, {Kind: "runtime", Name: room}} {
		if got, ok := roomNameOf(event); ok || got != "" {
			t.Fatalf("invented room for %q", event.Kind)
		}
	}
	for _, patterns := range [][]string{nil, {"*"}, {"notes"}, {"unrelated", "not*"}} {
		if !matchesGlobList(patterns, room) {
			t.Fatalf("missed %q with %v", room, patterns)
		}
	}
	if matchesGlobList([]string{"other*", "not"}, room) {
		t.Fatal("nonmatching filters admitted room")
	}
}

func TestSubprocessCoverageDeadLetters(t *testing.T) {
	if _, err := NormalizeDeadLetter("bad name", nil, nil, 0, "", ""); !buserr.HasCode(err, "bad_extension") {
		t.Fatalf("invalid extension: %v", err)
	}
	noEvent, err := NormalizeDeadLetter("sample", nil, nil, 0, "", "")
	if err != nil || noEvent.Event != nil || noEvent.Attempts != 1 || noEvent.Error["message"] != "extension error" ||
		!strings.HasPrefix(noEvent.ID, "dlq-") || MatchesDeadLetterKey(noEvent, "0") {
		t.Fatalf("missing event: %+v %v", noEvent, err)
	}
	seq := uint64(42)
	ev := BackboneEvent{Kind: "update", Name: "notes", Targets: []string{"reader"}, Seq: &seq, Changes: "new", Previous: "old", Ref: "draft"}
	letter, err := NormalizeDeadLetter("sample", &ev, errors.New("retry"), 2, "  manual  ", "fixed")
	if err != nil || letter.ID != "manual" || letter.At != "fixed" || letter.Attempts != 2 || !MatchesDeadLetterKey(letter, "42") ||
		!MatchesDeadLetterKey(letter, "manual") || MatchesDeadLetterKey(letter, "41") {
		t.Fatalf("letter key: %+v %v", letter, err)
	}
	cloned := cloneEventJSON(*letter.Event)
	ev.Targets[0] = "other"
	seq++
	if *letter.Seq != 42 || letter.Event.Targets[0] != "reader" || cloned["changes"] != "new" || cloned["previous"] != "old" || cloned["ref"] != "draft" {
		t.Fatal("letter lost initial state")
	}
	unsequenced, err := NormalizeDeadLetter("sample", &BackboneEvent{Kind: "runtime"}, buserr.New("failed", "retry"), 1, "", "")
	if err != nil || unsequenced.Seq != nil || unsequenced.Error["code"] != "failed" {
		t.Fatalf("unsequenced event: %v %v", unsequenced, err)
	}
}

func TestSubprocessCoverageRetryAndFallback(t *testing.T) {
	ext := coverageBridge(t, "retry")
	ctx, ec := t.Context(), ExtensionContext{}
	if err := ext.Start(ctx, ec); err != nil {
		t.Fatal(err)
	}
	event := BackboneEvent{Kind: "runtime", ID: "retry"}
	for range 2 {
		if result, err := ext.OnEvent(ctx, event, ec); result != nil || !buserr.HasCode(err, "extension_error") {
			t.Fatalf("unexpected retry result: %v %v", result, err)
		}
	}
	if result, err := ext.OnEvent(ctx, event, ec); err != nil || result["delivered"] != true {
		t.Fatalf("failed event not retried: %v %v", result, err)
	}
	if result, err := ext.OnBatch(ctx, []BackboneEvent{event, {Kind: "runtime", ID: "fresh"}}, ec); err != nil || result["delivered"] != 1 {
		t.Fatalf("non-object batch response: %v %v", result, err)
	}
	result, err := ext.PollInbound(ctx, ec)
	if err != nil || len(result.Items) != 1 || result.Items[0].ID != "push" {
		t.Fatalf("unrecognized poll shape lost queued messages: %+v %v", result, err)
	}
	if err := ext.AckInbound(ctx, nil, ec); err != nil {
		t.Fatal(err)
	}
	if health, err := ext.Health(ctx); err != nil || health["ok"] != true || health["mode"] != ModeBridge {
		t.Fatalf("missing default health: %v %v", health, err)
	}
	if err := ext.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if result, err := ext.PollInbound(ctx, ec); err != nil || len(result.Items) != 0 {
		t.Fatalf("offline poll: %+v %v", result, err)
	}
}
