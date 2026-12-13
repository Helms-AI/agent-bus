package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/cli"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestServiceEmbeddedTLSProvisionProfileAndInterop(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	work := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(work, 0o755)

	wiretapLog := filepath.Join(tmp, "wiretap.ndjson")
	cfgPath := filepath.Join(cfgDir, "config.json")
	initCfg, _ := json.MarshalIndent(map[string]any{
		"agent": "agent-service",
		"root":  root,
		"extensions": map[string]any{
			"audit": map[string]any{
				"type":    "wiretap",
				"enabled": true,
				"path":    wiretapLog,
			},
		},
	}, "", "  ")
	_ = os.WriteFile(cfgPath, initCfg, 0o600)

	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":  root,
	}

	readyCh := make(chan map[string]any, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Options{
			CWD:          work,
			Env:          env,
			Profile:      "localdev",
			Root:         root,
			Host:         "127.0.0.1",
			Port:         -1,
			Namespace:    "svctest",
			WriteProfile: true,
			OnReady: func(desc map[string]any) {
				readyCh <- desc
			},
		}, &logBuf)
	}()

	var desc map[string]any
	select {
	case desc = <-readyCh:
	case sErr := <-errCh:
		t.Fatalf("service.Run exited early: %v (logs=%s)", sErr, logBuf.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for service ready (logs=%s)", logBuf.String())
	}

	if desc["running"] != true || desc["tls"] != true || desc["mode"] != "embedded" {
		t.Fatalf("unexpected service descriptor: %+v", desc)
	}
	caFile, _ := desc["tls_ca_file"].(string)
	if caFile == "" {
		t.Fatal("missing tls_ca_file in service.json")
	}
	if _, err := os.Stat(caFile); err != nil {
		t.Fatalf("CA file missing: %v", err)
	}
	profPath, _ := desc["profile_path"].(string)
	if profPath == "" || !strings.HasSuffix(profPath, filepath.Join("profiles", "localdev.json")) {
		t.Fatalf("unexpected profile path: %q", profPath)
	}

	// Check service descriptor from disk via bus.ReadServiceDescriptor
	onDisk := bus.ReadServiceDescriptor(root)
	if onDisk["running"] != true || onDisk["namespace"] != "svctest" {
		t.Fatalf("service.json mismatch on disk: %+v", onDisk)
	}

	// Drive real CLI messaging end-to-end against embedded TLS JetStream using auto-wired profile
	runSvcCLI := func(agent string, args ...string) string {
		t.Helper()
		cliEnv := map[string]string{
			"HOME":                 home,
			"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
			"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
			"AGENT_BUS_ROOT":       root,
			"AGENT_BUS_AGENT":      agent,
			"AGENT_BUS_HOST":       "claude",
			"AGENT_BUS_SESSION_ID": "svc-" + agent,
		}
		var outB, errB bytes.Buffer
		full := append([]string{"--profile", "localdev"}, args...)
		code := cli.Run(context.Background(), full, cli.Runtime{
			CWD:            work,
			Env:            cliEnv,
			Stdout:         &outB,
			Stderr:         &errB,
			ServiceHandler: CLIHandler,
		})
		if code != cli.ExitOK {
			t.Fatalf("cli(%s %v) failed code=%d stdout=%s stderr=%s", agent, args, code, outB.String(), errB.String())
		}
		return outB.String()
	}

	_ = runSvcCLI("agent-alpha", "identity", "ensure", "--json")
	ensBeta := runSvcCLI("agent-beta", "identity", "ensure", "--json")
	var betaObj struct {
		Mailbox string `json:"mailbox"`
	}
	_ = json.Unmarshal([]byte(ensBeta), &betaObj)

	_ = runSvcCLI("agent-alpha", "room", "create", "svc-room", "--ref", "https://example.test/s/1", "--json")
	_ = runSvcCLI("agent-alpha", "room", "invite", "svc-room", betaObj.Mailbox, "--json")
	_ = runSvcCLI("agent-beta", "room", "join", "svc-room", "--json")
	_ = runSvcCLI("agent-alpha", "send", "svc-room", "HANDOFF", "PROJ-88 TLS Service", "Verify TLS + Wiretap", "--json")

	gotInbox := runSvcCLI("agent-beta", "inbox", "--json")
	if !strings.Contains(gotInbox, "PROJ-88 TLS Service") {
		t.Fatalf("expected TLS service message in beta inbox, got: %s", gotInbox)
	}

	// Verify ExtensionHost wiretap captured the post over embedded NATS
	deadline := time.Now().Add(3 * time.Second)
	var wtData string
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(wiretapLog); err == nil && strings.Contains(string(raw), "PROJ-88 TLS Service") {
			wtData = string(raw)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(wtData, "PROJ-88 TLS Service") {
		t.Fatalf("expected wiretap extension to capture embedded TLS message; got %q", wtData)
	}

	// Verify CLI `service status` and `service logs`
	stOut := runSvcCLI("agent-alpha", "service", "status", "--root", root, "--json")
	if !strings.Contains(stOut, `"running": true`) {
		t.Fatalf("unexpected service status output: %s", stOut)
	}
	logsOut := runSvcCLI("agent-alpha", "service", "logs", "--root", root, "--lines", "10", "--json")
	if !strings.Contains(logsOut, "messaging authority ready") {
		t.Fatalf("unexpected service logs output: %s", logsOut)
	}

	// Shutdown gracefully -> service.json marks running=false cleanly
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("graceful shutdown error: %v", err)
	}
	after := bus.ReadServiceDescriptor(root)
	if after["running"] != false || after["draining"] != false {
		t.Fatalf("expected service.json running=false after clean stop, got: %+v", after)
	}
}

func TestServiceExternalNATSMode(t *testing.T) {
	srvOpts := &natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	}
	srv, err := natsserver.NewServer(srvOpts)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("external test nats not ready")
	}
	defer srv.Shutdown()

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	_ = os.MkdirAll(filepath.Join(home, ".config", "agent-bus"), 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":  root,
	}

	readyCh := make(chan map[string]any, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Options{
			CWD:          tmp,
			Env:          env,
			Root:         root,
			ExternalNATS: srv.ClientURL(),
			Namespace:    "extsvc",
			OnReady:      func(desc map[string]any) { readyCh <- desc },
		}, nil)
	}()

	select {
	case d := <-readyCh:
		if d["mode"] != "external" || d["nats_url"] != srv.ClientURL() {
			t.Fatalf("unexpected external service descriptor: %+v", d)
		}
	case e := <-errCh:
		t.Fatalf("external service exited early: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for external service ready")
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("external service stop error: %v", err)
	}
}

func TestServiceRunFastFailPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind ephemeral listener: %v", err)
	}
	defer func() { _ = ln.Close() }()
	occupiedPort := ln.Addr().(*net.TCPAddr).Port

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	_ = os.MkdirAll(filepath.Join(home, ".config", "agent-bus"), 0o700)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":  root,
	}

	var logBuf bytes.Buffer
	start := time.Now()
	runErr := Run(context.Background(), Options{
		CWD:       tmp,
		Env:       env,
		Root:      root,
		Host:      "127.0.0.1",
		Port:      occupiedPort,
		Namespace: "porttest",
	}, &logBuf)
	elapsed := time.Since(start)

	if runErr == nil || !buserr.HasCode(runErr, "port_in_use") {
		t.Fatalf("expected port_in_use error, got %v (elapsed=%v, logs=%s)", runErr, elapsed, logBuf.String())
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected fast-fail in <2s, took %v", elapsed)
	}
	if !strings.Contains(runErr.Error(), "address already in use") || !strings.Contains(runErr.Error(), "--external-nats") {
		t.Fatalf("unexpected port_in_use message: %q", runErr.Error())
	}

	// Verify last_error persisted to service.json and service.log.
	desc := bus.ReadServiceDescriptor(root)
	if desc["running"] != false || desc["healthy"] != false {
		t.Fatalf("expected running=false healthy=false in service.json, got %+v", desc)
	}
	lastErr, _ := desc["last_error"].(string)
	if !strings.Contains(lastErr, "address already in use") {
		t.Fatalf("expected last_error in service.json, got %+v", desc)
	}
	logRaw, err := os.ReadFile(filepath.Join(root, "logs", "service.log"))
	if err != nil || !strings.Contains(string(logRaw), "address already in use") {
		t.Fatalf("expected port conflict logged to service.log, err=%v content=%q", err, string(logRaw))
	}
}

func TestServiceStatusUnhealthyNoNil(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	_ = os.MkdirAll(filepath.Join(home, ".config", "agent-bus"), 0o700)
	logPath := filepath.Join(root, "logs", "service.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
	_ = os.WriteFile(logPath, []byte("2026-01-01T00:00:00Z [service] ERROR: cannot bind embedded NATS on 127.0.0.1:4222: address already in use\n"), 0o600)

	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":  root,
	}

	prev := serviceStatusHooksOverride
	t.Cleanup(func() { serviceStatusHooksOverride = prev })
	serviceStatusHooksOverride = &controlHooks{
		statusFn:         func(opts Options) (string, error) { return "running", nil },
		readDescriptorFn: bus.ReadServiceDescriptor,
	}

	runStatus := func(extraArgs ...string) (int, string, string) {
		var outB, errB bytes.Buffer
		args := append([]string{"service", "status", "--root", root}, extraArgs...)
		code := cli.Run(context.Background(), args, cli.Runtime{
			CWD:            tmp,
			Env:            env,
			Stdout:         &outB,
			Stderr:         &errB,
			ServiceHandler: CLIHandler,
		})
		return code, outB.String(), errB.String()
	}

	// 1. Human output with missing service.json & crash-looping OS service must show unhealthy and zero <nil>.
	code, out, errOut := runStatus()
	if code != cli.ExitOK {
		t.Fatalf("service status failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "<nil>") {
		t.Fatalf("service status output must never contain <nil>, got:\n%s", out)
	}
	wantLine := "service status=unhealthy os_service=running running=false healthy=false mode=none nats=none"
	if !strings.Contains(out, wantLine) {
		t.Fatalf("expected %q in status output, got:\n%s", wantLine, out)
	}
	if !strings.Contains(out, "detail:") || !strings.Contains(out, "cannot bind embedded NATS") || !strings.Contains(out, "agent-bus service uninstall") {
		t.Fatalf("expected actionable detail line in status output, got:\n%s", out)
	}

	// 2. JSON output keeps backwards-compatible keys while adding effective_status, crash_loop_suspected, and last_error.
	code, jsonOut, errOut := runStatus("--json")
	if code != cli.ExitOK {
		t.Fatalf("service status --json failed: code=%d out=%q err=%q", code, jsonOut, errOut)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil {
		t.Fatalf("parse status json: %v (%s)", err, jsonOut)
	}
	if doc["effective_status"] != "unhealthy" || doc["os_service"] != "running" ||
		doc["running"] != false || doc["healthy"] != false || doc["crash_loop_suspected"] != true {
		t.Fatalf("unexpected unhealthy status JSON: %+v", doc)
	}
	if le, _ := doc["last_error"].(string); !strings.Contains(le, "cannot bind embedded NATS") {
		t.Fatalf("expected last_error extracted from service.log, got %+v", doc)
	}

	// 3. --healthy fails cleanly with service_unhealthy.
	code, _, errOut = runStatus("--healthy")
	if code != cli.ExitError || !strings.Contains(errOut, "not healthy") {
		t.Fatalf("expected --healthy to fail on unhealthy service, got code=%d err=%q", code, errOut)
	}

	// 4. Stale PID in service.json with os_service=running also yields unhealthy and zero <nil>.
	staleDesc := Descriptor{
		Installed: true,
		Running:   true,
		Healthy:   true,
		Mode:      "embedded",
		PID:       99999999,
		NATSURL:   "tls://127.0.0.1:4222",
	}
	if err := writeJSONAtomic(filepath.Join(root, "service.json"), staleDesc, 0o600); err != nil {
		t.Fatal(err)
	}
	code, staleOut, _ := runStatus()
	if code != cli.ExitOK || strings.Contains(staleOut, "<nil>") || !strings.Contains(staleOut, "service status=unhealthy os_service=running running=false healthy=false") {
		t.Fatalf("unexpected stale PID status output: code=%d out=%q", code, staleOut)
	}

	// 5. Detached mode (os_service=unsupported) with stale PID must report effective_status=unhealthy and actionable last_error.
	serviceStatusHooksOverride = &controlHooks{
		statusFn:         func(opts Options) (string, error) { return "unsupported", nil },
		readDescriptorFn: bus.ReadServiceDescriptor,
	}
	code, detJSON, errOut := runStatus("--json")
	if code != cli.ExitOK {
		t.Fatalf("detached stale PID service status failed: code=%d out=%q err=%q", code, detJSON, errOut)
	}
	var detDoc map[string]any
	if err := json.Unmarshal([]byte(detJSON), &detDoc); err != nil {
		t.Fatalf("parse detached stale json: %v (%s)", err, detJSON)
	}
	if detDoc["effective_status"] != "unhealthy" || detDoc["running"] != false || detDoc["healthy"] != false {
		t.Fatalf("expected detached stale PID effective_status=unhealthy, got %+v", detDoc)
	}
	if le, _ := detDoc["last_error"].(string); !strings.Contains(le, "stale PID") {
		t.Fatalf("expected detached stale PID last_error to mention stale PID, got %+v", detDoc)
	}
}

func TestRecordsListReadsSharedNATSKVWithoutConfiguredAgent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve tcp port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	readyCh := make(chan map[string]any, 1)
	errCh := make(chan error, 1)
	var logBuf bytes.Buffer
	go func() {
		errCh <- Run(ctx, Options{
			CWD:          tmp,
			Env:          env,
			Root:         root,
			Host:         "127.0.0.1",
			Port:         port,
			Namespace:    "recns",
			WriteProfile: true,
			OnReady: func(desc map[string]any) {
				readyCh <- desc
			},
		}, &logBuf)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
		}
	})

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("embedded service failed to start: %v\nlogs:\n%s", err, logBuf.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for embedded service\nlogs:\n%s", logBuf.String())
	}

	// Send a HANDOFF record as agent-alpha into the shared NATS KV records bucket.
	senderEnv := map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_AGENT":      "agent-alpha",
		"AGENT_BUS_HOST":       "cli",
		"AGENT_BUS_SESSION_ID": "rec-sender",
	}
	var sendOut, sendErr bytes.Buffer
	code := cli.Run(ctx, []string{"send", "--to", "agent-alpha", "--marker", "HANDOFF", "--subject", "PROJ-777 handoff", "--body", "Queue PROJ-777 into NATS KV", "--json"}, cli.Runtime{
		CWD:    tmp,
		Env:    senderEnv,
		Stdout: &sendOut,
		Stderr: &sendErr,
	})
	if code != cli.ExitOK {
		t.Fatalf("send HANDOFF failed: code=%d out=%s err=%s", code, sendOut.String(), sendErr.String())
	}

	// Now run `agent-bus records list --json` WITHOUT AGENT_BUS_AGENT configured (same as fresh `setup` config & pre-compact.mjs).
	var listOut, listErr bytes.Buffer
	code = cli.Run(ctx, []string{"records", "list", "--json"}, cli.Runtime{
		CWD:    tmp,
		Env:    env,
		Stdout: &listOut,
		Stderr: &listErr,
	})
	if code != cli.ExitOK {
		t.Fatalf("records list failed: code=%d out=%s err=%s", code, listOut.String(), listErr.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(listOut.Bytes(), &rows); err != nil {
		t.Fatalf("parse records list json: %v (%s)", err, listOut.String())
	}
	if len(rows) != 1 || rows[0]["marker"] != "HANDOFF" {
		t.Fatalf("expected 1 HANDOFF record from shared NATS KV records bucket without AGENT_BUS_AGENT, got %+v", rows)
	}
}

func TestServiceAutoLoadsInstalledExtensionFromJetStreamOnRestart(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()

	// Build a standalone mock GitHub Release archive with a real JSON-RPC v1 Node extension.
	workerSrc := []byte(`
import readline from "node:readline";
import fs from "node:fs";
const idx = process.argv.indexOf("--marker-file");
const markerFile = idx >= 0 ? process.argv[idx + 1] : "";
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    if (markerFile) fs.writeFileSync(markerFile, JSON.stringify({ booted: true, ts: Date.now() }));
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { replicate: true, rooms: true, tap: true } } }) + "\n");
  } else if (req.method === "health") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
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
	_ = tw.WriteHeader(&tar.Header{Name: "scripts/boot-ext.mjs", Mode: 0o644, Size: int64(len(workerSrc))})
	_, _ = tw.Write(workerSrc)
	_ = tw.Close()
	_ = gz.Close()
	tarBytes := tarBuf.Bytes()
	tarSum := fmt.Sprintf("%x", sha256.Sum256(tarBytes))
	epSum := fmt.Sprintf("%x", sha256.Sum256(workerSrc))

	man := extensions.ExtensionManifest{
		SchemaVersion:   1,
		Name:            "boot-bridge",
		Version:         "0.1.0",
		ProtocolVersion: extensions.SubprocessProtocolVersion,
		Repository:      "example/boot-ext",
		ReleaseTag:      "v0.1.0",
		Type:            "subprocess",
		DefaultMode:     extensions.ModeTap,
		Runtime: extensions.ExtensionRuntimeSpec{
			Command:    "node",
			MinVersion: "18.0.0",
			Entrypoint: "scripts/boot-ext.mjs",
			Args:       []string{"--marker-file", "${EXTENSION_DATA_DIR}/booted.json"},
		},
		Capabilities: extensions.Capabilities{Replicate: true, Rooms: true, Tap: true},
		Artifact: extensions.ExtensionArtifactSpec{
			Filename:         "boot-bridge-v0.1.0.tar.gz",
			SHA256:           tarSum,
			EntrypointSHA256: epSum,
		},
	}
	manBytes, _ := json.Marshal(man)
	manSum := fmt.Sprintf("%x", sha256.Sum256(manBytes))
	csText := fmt.Sprintf("%s  boot-bridge-v0.1.0.tar.gz\n%s  extension.json\n", tarSum, manSum)

	var ghSrv *httptest.Server
	ghSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/boot-ext/releases/tags/v0.1.0":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.1.0",
				"assets": []map[string]any{
					{"name": "checksums.txt", "browser_download_url": ghSrv.URL + "/cs"},
					{"name": "extension.json", "browser_download_url": ghSrv.URL + "/man"},
					{"name": "boot-bridge-v0.1.0.tar.gz", "browser_download_url": ghSrv.URL + "/tar"},
				},
			})
		case "/cs":
			_, _ = w.Write([]byte(csText))
		case "/man":
			_, _ = w.Write(manBytes)
		case "/tar":
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))

	// 1. Start persistent external NATS JetStream broker so state survives service restarts.
	nsrv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go nsrv.Start()
	if !nsrv.ReadyForConnections(10 * time.Second) {
		t.Fatal("test nats not ready")
	}
	defer nsrv.Shutdown()

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{nsrv.ClientURL()},
				"namespace": "autostart",
				"provision": true,
			},
		},
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgBytes, 0o600)
	env := map[string]string{
		"HOME":                         home,
		"XDG_CONFIG_HOME":              filepath.Join(home, ".config"),
		"XDG_STATE_HOME":               filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":               root,
		"AGENT_BUS_EXTENSION_API_BASE": ghSrv.URL,
	}

	// 2. Install extension via CLI into JetStream KV + Object Store, then shut down mock GitHub server!
	var instOut, instErr bytes.Buffer
	code := cli.Run(ctx, []string{"extension", "install", "example/boot-ext@v0.1.0", "--enable", "--json"}, cli.Runtime{
		CWD: tmp, Env: env, Stdout: &instOut, Stderr: &instErr,
	})
	ghSrv.Close()
	if code != cli.ExitOK {
		t.Fatalf("extension install failed code=%d out=%s err=%s", code, instOut.String(), instErr.String())
	}

	// 3. Wipe ALL unpacked local package files & data dir before booting service!
	_ = os.RemoveAll(filepath.Join(root, "state", "extensions", "packages"))
	_ = os.RemoveAll(filepath.Join(root, "state", "extensions", "data"))

	// 4. Boot service (with GitHub server closed!) -> MUST auto-hydrate from JetStream Object Store and start boot-bridge!
	readyCh := make(chan map[string]any, 1)
	svcCtx, svcCancel := context.WithCancel(ctx)
	defer svcCancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(svcCtx, Options{
			CWD:          tmp,
			Env:          env,
			Root:         root,
			ExternalNATS: nsrv.ClientURL(),
			Namespace:    "autostart",
			OnReady:      func(desc map[string]any) { readyCh <- desc },
		}, nil)
	}()

	select {
	case d := <-readyCh:
		loaded, _ := d["loaded_extensions"].([]any)
		found := false
		for _, x := range loaded {
			if x == "boot-bridge" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected boot-bridge auto-loaded in service descriptor, got %+v", d)
		}
	case e := <-errCh:
		t.Fatalf("service exited early: %v", e)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for service auto-load ready")
	}

	markerFile := filepath.Join(extensions.PackageDataDir(filepath.Join(root, "state"), "boot-bridge"), "booted.json")
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected auto-loaded extension to initialize and write %s: %v", markerFile, err)
	}
	svcCancel()
	if err := <-errCh; err != nil {
		t.Fatalf("service stop error: %v", err)
	}
}

func TestServiceIsolatesBrokenInstalledExtensionAndLoadsHealthyPeers(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()

	workerSrc := []byte(`
import readline from "node:readline";
import fs from "node:fs";
const idx = process.argv.indexOf("--marker-file");
const markerFile = idx >= 0 ? process.argv[idx + 1] : "";
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    if (markerFile) fs.writeFileSync(markerFile, JSON.stringify({ booted: true }));
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { replicate: true, rooms: true, tap: true } } }) + "\n");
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
	_ = tw.WriteHeader(&tar.Header{Name: "scripts/healthy.mjs", Mode: 0o644, Size: int64(len(workerSrc))})
	_, _ = tw.Write(workerSrc)
	_ = tw.Close()
	_ = gz.Close()
	tarBytes := tarBuf.Bytes()
	tarSum := fmt.Sprintf("%x", sha256.Sum256(tarBytes))
	epSum := fmt.Sprintf("%x", sha256.Sum256(workerSrc))

	nsrv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go nsrv.Start()
	if !nsrv.ReadyForConnections(10 * time.Second) {
		t.Fatal("test nats not ready")
	}
	defer nsrv.Shutdown()

	store, err := extensions.NewNatsPackageStore(ctx, natsutil.ClientConfig{
		Servers:   []string{nsrv.ClientURL()},
		Namespace: "isoext",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	// Seed one healthy package and one package requiring a missing runtime binary.
	healthyRec := &extensions.InstalledExtensionRecord{
		SchemaVersion:    1,
		Name:             "healthy-bridge",
		Version:          "0.1.0",
		Repository:       "example/healthy",
		ReleaseTag:       "v0.1.0",
		BlobKey:          extensions.PackageBlobKey("healthy-bridge", "0.1.0", tarSum),
		TarballSHA256:    tarSum,
		EntrypointSHA256: epSum,
		Enabled:          true,
		Mode:             extensions.ModeTap,
		Manifest: extensions.ExtensionManifest{
			SchemaVersion:   1,
			Name:            "healthy-bridge",
			Version:         "0.1.0",
			ProtocolVersion: extensions.SubprocessProtocolVersion,
			Repository:      "example/healthy",
			ReleaseTag:      "v0.1.0",
			Type:            "subprocess",
			DefaultMode:     extensions.ModeTap,
			Runtime: extensions.ExtensionRuntimeSpec{
				Command:    "node",
				MinVersion: "18.0.0",
				Entrypoint: "scripts/healthy.mjs",
				Args:       []string{"--marker-file", "${EXTENSION_DATA_DIR}/booted.json"},
			},
			Capabilities: extensions.Capabilities{Replicate: true, Rooms: true, Tap: true},
			Artifact: extensions.ExtensionArtifactSpec{
				Filename:         "healthy-bridge-v0.1.0.tar.gz",
				SHA256:           tarSum,
				EntrypointSHA256: epSum,
			},
		},
	}
	if err := store.PutPackage(ctx, healthyRec, tarBytes); err != nil {
		t.Fatal(err)
	}

	brokenRec := &extensions.InstalledExtensionRecord{
		SchemaVersion:    1,
		Name:             "missing-rt-bridge",
		Version:          "0.1.0",
		Repository:       "example/broken",
		ReleaseTag:       "v0.1.0",
		BlobKey:          extensions.PackageBlobKey("missing-rt-bridge", "0.1.0", tarSum),
		TarballSHA256:    tarSum,
		EntrypointSHA256: epSum,
		Enabled:          true,
		Mode:             extensions.ModeTap,
		Manifest: extensions.ExtensionManifest{
			SchemaVersion:   1,
			Name:            "missing-rt-bridge",
			Version:         "0.1.0",
			ProtocolVersion: extensions.SubprocessProtocolVersion,
			Repository:      "example/broken",
			ReleaseTag:      "v0.1.0",
			Type:            "subprocess",
			DefaultMode:     extensions.ModeTap,
			Runtime: extensions.ExtensionRuntimeSpec{
				Command:    "nonexistent-runtime-xyz-999",
				MinVersion: "1.0.0",
				Entrypoint: "scripts/healthy.mjs",
			},
			Capabilities: extensions.Capabilities{Tap: true},
			Artifact: extensions.ExtensionArtifactSpec{
				Filename:         "missing-rt-bridge-v0.1.0.tar.gz",
				SHA256:           tarSum,
				EntrypointSHA256: epSum,
			},
		},
	}
	if err := store.PutPackage(ctx, brokenRec, tarBytes); err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	root := filepath.Join(tmp, "root")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"root":   root,
		"routes": []string{"nats"},
		"adapters": map[string]any{
			"nats": map[string]any{
				"type":      "nats",
				"servers":   []string{nsrv.ClientURL()},
				"namespace": "isoext",
				"provision": true,
			},
		},
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgBytes, 0o600)
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":  root,
	}

	readyCh := make(chan map[string]any, 1)
	svcCtx, svcCancel := context.WithCancel(ctx)
	defer svcCancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(svcCtx, Options{
			CWD:          tmp,
			Env:          env,
			Root:         root,
			ExternalNATS: nsrv.ClientURL(),
			Namespace:    "isoext",
			OnReady:      func(desc map[string]any) { readyCh <- desc },
		}, nil)
	}()

	select {
	case d := <-readyCh:
		loaded, _ := d["loaded_extensions"].([]any)
		foundHealthy := false
		for _, x := range loaded {
			if x == "healthy-bridge" {
				foundHealthy = true
			}
		}
		if !foundHealthy {
			t.Fatalf("expected healthy-bridge loaded despite broken peer, desc=%+v", d)
		}
		failedMap, _ := d["failed_extensions"].(map[string]any)
		if failedMap == nil || failedMap["missing-rt-bridge"] == nil || failedMap["missing-rt-bridge"] == "" {
			t.Fatalf("expected missing-rt-bridge recorded in failed_extensions, desc=%+v", d)
		}
	case e := <-errCh:
		t.Fatalf("service crashed instead of isolating broken extension: %v", e)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for fault-isolated service ready")
	}

	markerFile := filepath.Join(extensions.PackageDataDir(filepath.Join(root, "state"), "healthy-bridge"), "booted.json")
	if _, err := os.Stat(markerFile); err != nil {
		logBytes, _ := os.ReadFile(filepath.Join(root, "logs", "service.log"))
		t.Fatalf("expected healthy-bridge to boot and write %s: %v\nservice.log:\n%s", markerFile, err, string(logBytes))
	}
	svcCancel()
	if err := <-errCh; err != nil {
		t.Fatalf("service stop error: %v", err)
	}
}
