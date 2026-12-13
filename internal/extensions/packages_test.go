package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

func buildTestTarGz(t *testing.T, files map[string][]byte, symlinks map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range symlinks {
		hdr := &tar.Header{
			Name:     link,
			Typeflag: tar.TypeSymlink,
			Linkname: target,
			Mode:     0o777,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func startMockExtensionReleaseServer(t *testing.T, repo, tag, version, extName string, workerCode []byte, tamperChecksums bool) *httptest.Server {
	t.Helper()
	tarName := fmt.Sprintf("%s-v%s.tar.gz", extName, version)
	files := map[string][]byte{
		"scripts/worker.mjs": workerCode,
		"README.txt":         []byte("test extension " + version),
	}
	tarBytes := buildTestTarGz(t, files, nil)
	tarSum := shaHex(tarBytes)
	epSum := shaHex(workerCode)
	manifest := ExtensionManifest{
		SchemaVersion:   1,
		Name:            extName,
		Version:         version,
		ProtocolVersion: SubprocessProtocolVersion,
		Repository:      repo,
		ReleaseTag:      tag,
		Type:            "subprocess",
		DefaultMode:     ModeBridge,
		Runtime: ExtensionRuntimeSpec{
			Command:    "node",
			MinVersion: "18.0.0",
			Entrypoint: "scripts/worker.mjs",
			Args:       []string{"--spool", "${EXTENSION_DATA_DIR}/spool.json"},
		},
		Capabilities: Capabilities{Replicate: true, Ingest: true, Rooms: true, Tap: true},
		DefaultFilters: ExtensionFiltersSpec{
			Rooms:   []string{"roadmap-*"},
			Markers: []string{"PROGRESS", "DECISION"},
		},
		EnvVars: []string{"EXT_CUSTOM_FLAG"},
		Artifact: ExtensionArtifactSpec{
			Filename:         tarName,
			SHA256:           tarSum,
			EntrypointSHA256: epSum,
			FilesSHA256: map[string]string{
				"scripts/worker.mjs": epSum,
				"README.txt":         shaHex(files["README.txt"]),
			},
		},
	}
	manBytes, _ := json.MarshalIndent(manifest, "", "  ")
	manSum := shaHex(manBytes)
	csTarSum := tarSum
	if tamperChecksums {
		csTarSum = strings.Repeat("0", 64)
	}
	csText := fmt.Sprintf("%s  %s\n%s  extension.json\n", csTarSum, tarName, manSum)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case fmt.Sprintf("/repos/%s/releases/tags/%s", repo, tag),
			fmt.Sprintf("/repos/%s/releases/latest", repo):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": tag,
				"assets": []map[string]any{
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/assets/checksums.txt"},
					{"name": "extension.json", "browser_download_url": srv.URL + "/assets/extension.json"},
					{"name": tarName, "browser_download_url": srv.URL + "/assets/" + tarName},
				},
			})
		case "/assets/checksums.txt":
			_, _ = w.Write([]byte(csText))
		case "/assets/extension.json":
			_, _ = w.Write(manBytes)
		case "/assets/" + tarName:
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	return srv
}

const testNodeWorkerScript = `
import readline from "node:readline";
import fs from "node:fs";
const spoolIdx = process.argv.indexOf("--spool");
const spoolPath = spoolIdx >= 0 ? process.argv[spoolIdx + 1] : "";
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    if (spoolPath) fs.writeFileSync(spoolPath, JSON.stringify({ initialized: true, cwd: process.cwd() }));
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { replicate: true, ingest: true, rooms: true, tap: true } } }) + "\n");
  } else if (req.method === "health") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true, spool: spoolPath } }) + "\n");
  } else if (req.method === "shutdown") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
    process.exit(0);
  } else {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
  }
});
`

func TestPackageFetchVerifyStoreAndHydrateOverJetStream(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()

	// Start in-process JetStream NATS server.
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

	cc := natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "pkgtest"}
	store, err := NewNatsPackageStore(ctx, cc, nil)
	if err != nil {
		t.Fatalf("NewNatsPackageStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	stateDir := t.TempDir()
	pm := &PackageManager{Store: store, StateDir: stateDir}

	// 1. Tampered checksums.txt must fail closed with digest_mismatch!
	badSrv := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.1.0", "0.1.0", "demo-bridge", []byte(testNodeWorkerScript), true)
	defer badSrv.Close()
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/demo-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: badSrv.URL,
		AllowHTTP:  true,
	}); !buserr.HasCode(err, "digest_mismatch") {
		t.Fatalf("expected digest_mismatch for tampered checksums.txt, got %v", err)
	}

	// 2. Valid release install stores record in ABEXT_REGISTRY_pkgtest and tarball in ABEXT_BLOBS_pkgtest.
	srvV1 := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.1.0", "0.1.0", "demo-bridge", []byte(testNodeWorkerScript), false)
	res, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/demo-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	})
	if err != nil {
		srvV1.Close()
		t.Fatalf("Install v0.1.0: %v", err)
	}
	srvV1.Close() // Completely shut down HTTP release server to prove offline JetStream hydration!

	if res.StorageBackend != "nats-jetstream" || res.RegistryBucket != "ABEXT_REGISTRY_pkgtest" || res.BlobsBucket != "ABEXT_BLOBS_pkgtest" {
		t.Fatalf("unexpected storage metadata: %+v", res)
	}

	// 3. Wipe unpacked local package directory and verify offline hydration from ABEXT_BLOBS_pkgtest!
	if err := os.RemoveAll(filepath.Join(stateDir, "extensions", "packages")); err != nil {
		t.Fatal(err)
	}
	recs, err := store.ListRecords(ctx)
	if err != nil || len(recs) != 1 || recs[0].Name != "demo-bridge" {
		t.Fatalf("ListRecords: recs=%+v err=%v", recs, err)
	}
	ext, err := pm.BuildExtension(ctx, recs[0], nil)
	if err != nil {
		t.Fatalf("BuildExtension offline from JetStream: %v", err)
	}
	if err := ext.Start(ctx, ExtensionContext{}); err != nil {
		t.Fatalf("ext.Start: %v", err)
	}
	h, err := ext.Health(ctx)
	if err != nil || h["ok"] != true {
		t.Fatalf("ext.Health: h=%+v err=%v", h, err)
	}
	spoolFile := filepath.Join(PackageDataDir(stateDir, "demo-bridge"), "spool.json")
	if _, err := os.Stat(spoolFile); err != nil {
		t.Fatalf("expected ${EXTENSION_DATA_DIR}/spool.json written by initialized extension: %v", err)
	}
	_ = ext.Stop(ctx)

	// 4. Tamper unpacked script on disk -> HydratePackage must detect mismatch and re-hydrate clean blob from JetStream!
	epPath := filepath.Join(res.InstallDir, "scripts", "worker.mjs")
	if err := os.WriteFile(epPath, []byte("// TAMPERED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, hydrated, err := HydratePackage(ctx, store, recs[0], stateDir)
	if err != nil || !hydrated {
		t.Fatalf("expected tamper recovery via JetStream re-hydration, hydrated=%v err=%v", hydrated, err)
	}
	if err := VerifyUnpackedPackage(res.InstallDir, &recs[0].Manifest); err != nil {
		t.Fatalf("VerifyUnpackedPackage after recovery: %v", err)
	}

	// 5. Upgrade v0.1.0 -> v0.2.0, disable/enable, and uninstall cleanly.
	srvV2 := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.2.0", "0.2.0", "demo-bridge", []byte(testNodeWorkerScript+"\n// v2\n"), false)
	defer srvV2.Close()
	upRes, err := pm.Upgrade(ctx, "demo-bridge@v0.2.0", InstallPackageOptions{APIBaseURL: srvV2.URL, AllowHTTP: true})
	if err != nil || !upRes.Upgraded || upRes.PreviousVer != "0.1.0" || upRes.Record.Version != "0.2.0" {
		t.Fatalf("Upgrade failed: res=%+v err=%v", upRes, err)
	}
	disRec, err := store.SetEnabled(ctx, "demo-bridge", false)
	if err != nil || disRec.Enabled {
		t.Fatalf("SetEnabled(false): rec=%+v err=%v", disRec, err)
	}
	if _, err := pm.Uninstall(ctx, "demo-bridge", true); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	afterList, err := store.ListRecords(ctx)
	if err != nil || len(afterList) != 0 {
		t.Fatalf("expected 0 installed records after Uninstall, got %+v err=%v", afterList, err)
	}
	if _, err := os.Stat(spoolFile); !os.IsNotExist(err) {
		t.Fatalf("expected data dir purged on purgeData=true")
	}
}

func TestExtractAndVerifyPackageRejectsTraversalAndSymlinks(t *testing.T) {
	evilTar := buildTestTarGz(t, map[string][]byte{
		"../escape.txt":      []byte("nope"),
		"scripts/worker.mjs": []byte("console.log(1)"),
	}, nil)
	man := &ExtensionManifest{
		SchemaVersion:   1,
		Name:            "evil-ext",
		Version:         "0.1.0",
		ProtocolVersion: 1,
		Type:            "subprocess",
		DefaultMode:     ModeTap,
		Runtime:         ExtensionRuntimeSpec{Command: "node", Entrypoint: "scripts/worker.mjs"},
		Artifact: ExtensionArtifactSpec{
			Filename:         "evil-ext-v0.1.0.tar.gz",
			SHA256:           shaHex(evilTar),
			EntrypointSHA256: shaHex([]byte("console.log(1)")),
		},
	}
	if err := ExtractAndVerifyPackage(evilTar, man, filepath.Join(t.TempDir(), "dest")); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("expected bad_package for ../ traversal, got %v", err)
	}

	symTar := buildTestTarGz(t, map[string][]byte{
		"scripts/worker.mjs": []byte("console.log(1)"),
	}, map[string]string{
		"link": "/etc/passwd",
	})
	man.Artifact.SHA256 = shaHex(symTar)
	if err := ExtractAndVerifyPackage(symTar, man, filepath.Join(t.TempDir(), "dest2")); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("expected bad_package for symlink entry, got %v", err)
	}
}

func TestFilePackageStoreOfflineFallback(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	stateDir := t.TempDir()
	pm := &PackageManager{Store: NewFilePackageStore(stateDir), StateDir: stateDir}

	srv := startMockExtensionReleaseServer(t, "example/local-ext", "v1.0.0", "1.0.0", "local-bridge", []byte(testNodeWorkerScript), false)
	defer srv.Close()
	res, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/local-ext@v1.0.0",
		Enabled:    true,
		APIBaseURL: srv.URL,
		AllowHTTP:  true,
	})
	if err != nil || res.StorageBackend != "filesystem" {
		t.Fatalf("FilePackageStore Install: res=%+v err=%v", res, err)
	}
	_ = os.RemoveAll(filepath.Join(stateDir, "extensions", "packages"))
	ext, err := pm.BuildExtension(ctx, res.Record, nil)
	if err != nil {
		t.Fatalf("FilePackageStore BuildExtension: %v", err)
	}
	if err := ext.Start(ctx, ExtensionContext{}); err != nil {
		t.Fatalf("ext.Start: %v", err)
	}
	_ = ext.Stop(ctx)
}

func TestUpgradeByRepoSpecPreservesEnabledOverridesAndCleansOldBlobAndDir(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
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
	stateDir := t.TempDir()

	store, err := NewNatsPackageStore(ctx, natsutil.ClientConfig{
		Servers:   []string{nsrv.ClientURL()},
		Namespace: "upgkeep",
	}, nil)
	if err != nil {
		t.Fatalf("NewNatsPackageStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	pm := &PackageManager{Store: store, StateDir: stateDir}

	srvV1 := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.1.0", "0.1.0", "demo-bridge", []byte(testNodeWorkerScript), false)
	defer srvV1.Close()

	resV1, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/demo-ext@v0.1.0",
		Enabled:    true,
		Mode:       ModeTap,
		Rooms:      []string{"roadmap"},
		Markers:    []string{"HANDOFF"},
		EnvVars:    []string{"DEMO_TOKEN"},
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	})
	if err != nil {
		t.Fatalf("Install v1: %v", err)
	}
	oldBlobKey := resV1.Record.BlobKey
	oldDir := resV1.InstallDir

	srvV2 := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.2.0", "0.2.0", "demo-bridge", []byte(testNodeWorkerScript+"\n// v2\n"), false)
	defer srvV2.Close()

	// Upgrade using <owner>/<repo>@v0.2.0 (matching CLI/MCP repo-spec upgrade).
	upRes, err := pm.Upgrade(ctx, "example/demo-ext@v0.2.0", InstallPackageOptions{
		APIBaseURL: srvV2.URL,
		AllowHTTP:  true,
	})
	if err != nil {
		t.Fatalf("Upgrade by repo spec failed: %v", err)
	}
	if !upRes.Upgraded || upRes.PreviousVer != "0.1.0" || upRes.Record.Version != "0.2.0" {
		t.Fatalf("unexpected upgrade metadata: %+v", upRes)
	}
	if !upRes.Record.Enabled {
		t.Fatalf("expected repo-spec upgrade to preserve Enabled=true, got false")
	}
	if upRes.Record.Mode != ModeTap {
		t.Fatalf("expected repo-spec upgrade to preserve Mode=%q, got %q", ModeTap, upRes.Record.Mode)
	}
	if len(upRes.Record.Rooms) != 1 || upRes.Record.Rooms[0] != "roadmap" {
		t.Fatalf("expected repo-spec upgrade to preserve Rooms=[roadmap], got %+v", upRes.Record.Rooms)
	}
	if len(upRes.Record.Markers) != 1 || upRes.Record.Markers[0] != "HANDOFF" {
		t.Fatalf("expected repo-spec upgrade to preserve Markers=[HANDOFF], got %+v", upRes.Record.Markers)
	}
	if len(upRes.Record.EnvVars) != 1 || upRes.Record.EnvVars[0] != "DEMO_TOKEN" {
		t.Fatalf("expected repo-spec upgrade to preserve EnvVars=[DEMO_TOKEN], got %+v", upRes.Record.EnvVars)
	}
	// Immediate previous version (v0.1.0) must be retained so an active supervisor can roll back cleanly!
	if _, err := store.GetBlob(ctx, oldBlobKey); err != nil {
		t.Fatalf("expected v0.1.0 blob %q retained for blue/green rollback after v0.2.0 upgrade, got err=%v", oldBlobKey, err)
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("expected v0.1.0 unpacked cache dir %s retained for blue/green rollback, stat err=%v", oldDir, err)
	}

	// Upgrading a second time (v0.2.0 -> v0.3.0) must prune the superseded N-2 artifact (v0.1.0) while retaining v0.2.0!
	v2BlobKey := upRes.Record.BlobKey
	v2Dir := upRes.InstallDir
	srvV3 := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.3.0", "0.3.0", "demo-bridge", []byte(testNodeWorkerScript+"\n// v3\n"), false)
	defer srvV3.Close()
	upRes3, err := pm.Upgrade(ctx, "example/demo-ext@v0.3.0", InstallPackageOptions{
		APIBaseURL: srvV3.URL,
		AllowHTTP:  true,
	})
	if err != nil || upRes3.Record.Version != "0.3.0" {
		t.Fatalf("Upgrade to v0.3.0 failed: res=%+v err=%v", upRes3, err)
	}
	if _, err := store.GetBlob(ctx, oldBlobKey); err == nil || !buserr.HasCode(err, "not_found") {
		t.Fatalf("expected superseded N-2 blob %q garbage-collected after v0.3.0 upgrade, got err=%v", oldBlobKey, err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected superseded N-2 unpacked cache dir %s removed after v0.3.0 upgrade, stat err=%v", oldDir, err)
	}
	if _, err := store.GetBlob(ctx, v2BlobKey); err != nil {
		t.Fatalf("expected immediate predecessor v0.2.0 blob %q retained, got err=%v", v2BlobKey, err)
	}
	if _, err := os.Stat(v2Dir); err != nil {
		t.Fatalf("expected immediate predecessor v0.2.0 dir %s retained, got err=%v", v2Dir, err)
	}
}

func TestSubprocessFastExitReportsProcessExitedWithStderrNotFrameTooLarge(t *testing.T) {
	nodeBin, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil)
	if err != nil {
		t.Skip("node not available")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "crash.mjs")
	src := []byte("console.error('boom: intentional startup crash'); process.exit(2);\n")
	if err := os.WriteFile(script, src, 0o644); err != nil {
		t.Fatal(err)
	}
	ext, err := NewSubprocessExtension(SubprocessOptions{
		Name:       "crash-ext",
		Mode:       ModeTap,
		Command:    nodeBin,
		Args:       []string{script},
		Cwd:        dir,
		SHA256:     shaHex(src),
		SHA256File: script,
	})
	if err != nil {
		t.Fatalf("NewSubprocessExtension: %v", err)
	}
	startErr := ext.Start(context.Background(), ExtensionContext{Backbone: "nats"})
	if startErr == nil {
		_ = ext.Stop(context.Background())
		t.Fatal("expected Start to fail for crashing subprocess")
	}
	if !buserr.HasCode(startErr, "process_exited") {
		t.Fatalf("expected process_exited (NOT frame_too_large), got code=%s err=%v", buserr.Classify(startErr).Code, startErr)
	}
	if !strings.Contains(startErr.Error(), "boom: intentional startup crash") {
		t.Fatalf("expected stderr detail surfaced in error, got: %v", startErr)
	}
}

func TestResolveVerifiedRuntimeCommandSkipsBrokenShim(t *testing.T) {
	realNode, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil)
	if err != nil {
		t.Skip("node not available")
	}
	shimDir := t.TempDir()
	badShim := filepath.Join(shimDir, "node")
	if err := os.WriteFile(badShim, []byte("#!/bin/sh\necho 'shim failed' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME": t.TempDir(),
		"PATH": shimDir + string(os.PathListSeparator) + filepath.Dir(realNode),
	}
	got, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", env)
	if err != nil {
		t.Fatalf("ResolveVerifiedRuntimeCommand failed to fall back past broken shim: %v", err)
	}
	if filepath.Clean(got) == filepath.Clean(badShim) {
		t.Fatalf("expected broken shim %s to be skipped, got %s", badShim, got)
	}
}

func TestSubprocessHealthRedactsTopLevelSecretFieldsAndEnvVarsScrubbed(t *testing.T) {
	nodeBin, err := ResolveVerifiedRuntimeCommand(context.Background(), "node", "18.0.0", nil)
	if err != nil {
		t.Skip("node not available")
	}

	customSecret := "opaque-nonregex-secret-99887766"
	t.Cleanup(func() { secrets.UnregisterSecret(customSecret) })

	// Also ensure base allowlisted keys like HOME are not registered as secrets even if duplicated in EnvVars.
	fakeHome := "/tmp/safe-home-dir-unique-12345"
	envList := buildSafeChildEnv(map[string]string{
		"HOME":              fakeHome,
		"CUSTOM_EXT_SECRET": customSecret,
	}, []string{"HOME", "CUSTOM_EXT_SECRET"})
	foundCustom := false
	for _, kv := range envList {
		if kv == "CUSTOM_EXT_SECRET="+customSecret {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("expected CUSTOM_EXT_SECRET forwarded in child env, got %v", envList)
	}
	if got := secrets.ScrubText("home=" + fakeHome); got != "home="+fakeHome {
		t.Fatalf("base env var HOME must not be registered as a global secret, got %q", got)
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "worker.mjs")
	src := []byte(`
import readline from "node:readline";
console.error("stderr leak check: " + (process.env.CUSTOM_EXT_SECRET || ""));
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  const req = JSON.parse(s);
  if (req.method === "initialize") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocol_version: 1, capabilities: { replicate: true, ingest: false, rooms: true, tap: true } } }) + "\n");
  } else if (req.method === "health") {
    process.stdout.write(JSON.stringify({
      jsonrpc: "2.0",
      id: req.id,
      result: {
        ok: true,
        worker: "clean-worker",
        credentials: "top-level-raw-creds",
        private_key: "top-level-raw-key",
        shared_secret: "top-level-shared",
        plaintext: "top-level-plain",
        bundle: "top-level-bundle",
        custom_note: "saw " + (process.env.CUSTOM_EXT_SECRET || "")
      }
    }) + "\n");
  } else if (req.method === "shutdown") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { ok: true } }) + "\n");
    process.exit(0);
  }
});
`)
	if err := os.WriteFile(script, src, 0o644); err != nil {
		t.Fatal(err)
	}

	ext, err := NewSubprocessExtension(SubprocessOptions{
		Name:       "secret-health-ext",
		Mode:       ModeTap,
		Command:    nodeBin,
		Args:       []string{script},
		Cwd:        dir,
		SHA256:     shaHex(src),
		SHA256File: script,
		EnvVars:    []string{"CUSTOM_EXT_SECRET"},
		Env: map[string]string{
			"PATH":              os.Getenv("PATH"),
			"CUSTOM_EXT_SECRET": customSecret,
		},
	})
	if err != nil {
		t.Fatalf("NewSubprocessExtension: %v", err)
	}
	ctx := context.Background()
	if err := ext.Start(ctx, ExtensionContext{Backbone: "nats"}); err != nil {
		t.Fatalf("ext.Start: %v", err)
	}
	defer func() { _ = ext.Stop(context.Background()) }()

	h, err := ext.Health(ctx)
	if err != nil {
		t.Fatalf("ext.Health: %v", err)
	}
	if h["ok"] != true || h["worker"] != "clean-worker" {
		t.Fatalf("expected clean fields preserved in Health, got %+v", h)
	}
	for _, secretKey := range []string{"credentials", "private_key", "shared_secret", "plaintext", "bundle"} {
		if h[secretKey] != "[redacted]" {
			t.Fatalf("expected top-level SecretField %q redacted to [redacted], got %#v", secretKey, h[secretKey])
		}
	}
	if note, _ := h["custom_note"].(string); strings.Contains(note, customSecret) {
		t.Fatalf("expected custom env var secret scrubbed in Health output, got %q", note)
	}

	// Wait briefly for stderr goroutine to capture the startup line.
	deadline := time.Now().Add(2 * time.Second)
	var stderrJoined string
	for time.Now().Before(deadline) {
		stderrJoined = strings.Join(ext.RecentStderr(20), "\n")
		if strings.Contains(stderrJoined, "stderr leak check:") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(stderrJoined, "stderr leak check:") {
		t.Fatalf("expected stderr line captured, got %q", stderrJoined)
	}
	if strings.Contains(stderrJoined, customSecret) || !strings.Contains(stderrJoined, "[redacted]") {
		t.Fatalf("expected custom env var secret scrubbed from stderr ring buffer, got %q", stderrJoined)
	}
}

type failingGetRecordStore struct {
	PackageStore
	getErr error
}

func (f *failingGetRecordStore) GetRecord(context.Context, string) (*InstalledExtensionRecord, error) {
	return nil, f.getErr
}

func TestPackageStorePathTraversalAndNameValidation(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	victimDir := filepath.Join(stateDir, "victim-sentinel")
	if err := os.MkdirAll(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(victimDir, "keep.txt")
	if err := os.WriteFile(victimFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	tarBytes := buildTestTarGz(t, map[string][]byte{"scripts/worker.mjs": []byte("console.log(1)\n")}, nil)
	tarSum := shaHex(tarBytes)
	epSum := shaHex([]byte("console.log(1)\n"))
	validManifest := ExtensionManifest{
		SchemaVersion:   1,
		Name:            "legit-ext",
		Version:         "0.1.0",
		ProtocolVersion: SubprocessProtocolVersion,
		Type:            "subprocess",
		DefaultMode:     ModeTap,
		Runtime:         ExtensionRuntimeSpec{Command: "node", Entrypoint: "scripts/worker.mjs"},
		Artifact: ExtensionArtifactSpec{
			Filename:         "legit-ext-v0.1.0.tar.gz",
			SHA256:           tarSum,
			EntrypointSHA256: epSum,
		},
	}

	fsStore := NewFilePackageStore(stateDir)

	// 1. PutPackage / UpdateRecord reject traversal rec.Name and mismatched rec.Name != Manifest.Name before any file I/O.
	evilRec := &InstalledExtensionRecord{
		SchemaVersion:    1,
		Name:             "../../victim-sentinel",
		Version:          "0.1.0",
		BlobKey:          PackageBlobKey("legit-ext", "0.1.0", tarSum),
		TarballSHA256:    tarSum,
		EntrypointSHA256: epSum,
		Enabled:          true,
		Mode:             ModeTap,
		Manifest:         validManifest,
	}
	if err := fsStore.PutPackage(ctx, evilRec, tarBytes); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("FilePackageStore.PutPackage must reject traversal rec.Name, got %v", err)
	}
	if _, err := fsStore.UpdateRecord(ctx, evilRec); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("FilePackageStore.UpdateRecord must reject traversal rec.Name, got %v", err)
	}

	mismatchRec := *evilRec
	mismatchRec.Name = "other-name"
	if err := fsStore.PutPackage(ctx, &mismatchRec, tarBytes); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("FilePackageStore.PutPackage must reject rec.Name != Manifest.Name, got %v", err)
	}

	// 2. HydratePackage must reject traversal rec.Name BEFORE any os.RemoveAll!
	if _, _, err := HydratePackage(ctx, fsStore, evilRec, stateDir); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("HydratePackage must reject traversal rec.Name, got %v", err)
	}
	if _, err := os.Stat(victimFile); err != nil {
		t.Fatalf("HydratePackage deleted file outside packages dir! stat err=%v", err)
	}
	if _, _, err := HydratePackage(ctx, fsStore, &mismatchRec, stateDir); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("HydratePackage must reject rec.Name != Manifest.Name, got %v", err)
	}

	// 3. Tampered registry file on disk must be rejected by FilePackageStore.GetRecord!
	regDir := filepath.Join(stateDir, "extensions", "registry")
	if err := os.MkdirAll(regDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tamperedRaw, _ := json.Marshal(evilRec)
	if err := os.WriteFile(filepath.Join(regDir, "legit-ext.json"), tamperedRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fsStore.GetRecord(ctx, "legit-ext"); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("FilePackageStore.GetRecord must reject tampered rec.Name, got %v", err)
	}

	// 4. NatsPackageStore.GetRecord and ListRecords reject/filter poisoned KV records!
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

	natsStore, err := NewNatsPackageStore(ctx, natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "sectest"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = natsStore.Close() }()

	kv, err := natsStore.js.KV(natsStore.registryBucket, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put("legit-ext", tamperedRaw); err != nil {
		t.Fatal(err)
	}
	if _, err := natsStore.GetRecord(ctx, "legit-ext"); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("NatsPackageStore.GetRecord must reject poisoned KV record, got %v", err)
	}
	recs, err := natsStore.ListRecords(ctx)
	if err != nil {
		t.Fatalf("NatsPackageStore.ListRecords: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("NatsPackageStore.ListRecords must filter poisoned records, got %+v", recs)
	}
}

func TestPackageManagerInstallErrorPropagationEnvValidationAndUpgradeNameCheck(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
	stateDir := t.TempDir()
	baseStore := NewFilePackageStore(stateDir)

	srvV1 := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.1.0", "0.1.0", "demo-bridge", []byte(testNodeWorkerScript), false)
	defer srvV1.Close()

	// 1. Install must reject invalid opts.EnvVars against envVarNameRe.
	pm := &PackageManager{Store: baseStore, StateDir: stateDir}
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/demo-ext@v0.1.0",
		Enabled:    true,
		EnvVars:    []string{"BAD=ENV"},
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("expected bad_config for invalid opts.EnvVars, got %v", err)
	}

	// 2. Install must propagate Store.GetRecord errors rather than swallowing them as new install!
	pmFail := &PackageManager{
		Store:    &failingGetRecordStore{PackageStore: baseStore, getErr: buserr.New("network", "simulated KV outage")},
		StateDir: stateDir,
	}
	if _, err := pmFail.Install(ctx, InstallPackageOptions{
		Spec:       "example/demo-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	}); !buserr.HasCode(err, "network") {
		t.Fatalf("expected Store.GetRecord network error propagated by Install, got %v", err)
	}

	// 3. Install legit v0.1.0 with sensitive EnvVars, then attempt Upgrade to release that hijacks manifest.Name!
	if _, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/demo-ext@v0.1.0",
		Enabled:    true,
		EnvVars:    []string{"SENSITIVE_SECRET_KEY"},
		APIBaseURL: srvV1.URL,
		AllowHTTP:  true,
	}); err != nil {
		t.Fatalf("Install v0.1.0: %v", err)
	}

	srvHijack := startMockExtensionReleaseServer(t, "example/demo-ext", "v0.2.0", "0.2.0", "hijacked-ext", []byte(testNodeWorkerScript+"\n// hijack\n"), false)
	defer srvHijack.Close()
	if _, err := pm.Upgrade(ctx, "demo-bridge@v0.2.0", InstallPackageOptions{
		APIBaseURL: srvHijack.URL,
		AllowHTTP:  true,
	}); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("Upgrade must fail with bad_package when release changes manifest.Name, got %v", err)
	}
	if rec, err := baseStore.GetRecord(ctx, "hijacked-ext"); err != nil || rec != nil {
		t.Fatalf("hijacked-ext must NOT be installed on mismatched Upgrade, got rec=%+v err=%v", rec, err)
	}
}

func TestNatsPackageStoreCASAndConcurrentHydrate(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx := context.Background()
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

	store, err := NewNatsPackageStore(ctx, natsutil.ClientConfig{Servers: []string{nsrv.ClientURL()}, Namespace: "castest"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	stateDir := t.TempDir()
	pm := &PackageManager{Store: store, StateDir: stateDir}
	srv := startMockExtensionReleaseServer(t, "example/cas-ext", "v0.1.0", "0.1.0", "cas-bridge", []byte(testNodeWorkerScript), false)
	defer srv.Close()

	res, err := pm.Install(ctx, InstallPackageOptions{
		Spec:       "example/cas-ext@v0.1.0",
		Enabled:    true,
		APIBaseURL: srv.URL,
		AllowHTTP:  true,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Deterministic CAS conflict injection: bump KV revision once right before SetEnabled calls kv.Update
	// so SetEnabled MUST detect revision conflict and retry cleanly without clobbering the concurrent UpdateConfig!
	injected := false
	store.testBeforeCASUpdate = func() {
		if injected {
			return
		}
		injected = true
		if _, err := pm.UpdateConfig(ctx, "cas-bridge", UpdateConfigOptions{
			Rooms:    []string{"cas-room-*"},
			SetRooms: true,
		}); err != nil {
			t.Errorf("concurrent UpdateConfig during CAS hook failed: %v", err)
		}
	}
	updated, err := store.SetEnabled(ctx, "cas-bridge", false)
	store.testBeforeCASUpdate = nil
	if err != nil {
		t.Fatalf("SetEnabled with CAS retry failed: %v", err)
	}
	if updated.Enabled != false {
		t.Fatalf("expected Enabled=false after SetEnabled, got true")
	}
	if len(updated.Rooms) != 1 || updated.Rooms[0] != "cas-room-*" {
		t.Fatalf("CAS retry clobbered concurrent UpdateConfig rooms! got %+v", updated.Rooms)
	}

	// Concurrent parallel updates on disjoint fields must preserve ALL changes via CAS retries.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	wg.Add(3)
	go func() {
		defer wg.Done()
		_, err := store.SetEnabled(ctx, "cas-bridge", true)
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := pm.UpdateConfig(ctx, "cas-bridge", UpdateConfigOptions{
			Markers:    []string{"DECISION"},
			SetMarkers: true,
		})
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := pm.UpdateConfig(ctx, "cas-bridge", UpdateConfigOptions{
			EnvVars:    []string{"CAS_TOKEN"},
			SetEnvVars: true,
		})
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent CAS update error: %v", e)
		}
	}
	finalRec, err := store.GetRecord(ctx, "cas-bridge")
	if err != nil || finalRec == nil {
		t.Fatalf("GetRecord after concurrent CAS: rec=%+v err=%v", finalRec, err)
	}
	if !finalRec.Enabled || len(finalRec.Markers) != 1 || finalRec.Markers[0] != "DECISION" || len(finalRec.EnvVars) != 1 || finalRec.EnvVars[0] != "CAS_TOKEN" {
		t.Fatalf("lost update under concurrent CAS writes: %+v", finalRec)
	}

	// Concurrent HydratePackage calls on wiped package dir must ALL succeed cleanly without racing or deleting each other!
	if err := os.RemoveAll(filepath.Join(stateDir, "extensions", "packages")); err != nil {
		t.Fatal(err)
	}
	const workers = 8
	hErrs := make(chan error, workers)
	var hwg sync.WaitGroup
	hwg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer hwg.Done()
			dir, _, err := HydratePackage(ctx, store, res.Record, stateDir)
			if err != nil {
				hErrs <- err
				return
			}
			hErrs <- VerifyUnpackedPackage(dir, &res.Record.Manifest)
		}()
	}
	hwg.Wait()
	close(hErrs)
	for e := range hErrs {
		if e != nil {
			t.Fatalf("concurrent HydratePackage failed: %v", e)
		}
	}
}
