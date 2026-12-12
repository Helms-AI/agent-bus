package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/version"
)

func buildFakeBinaryTarGz(t *testing.T, ver, goos string, healthy bool) []byte {
	t.Helper()
	binName := "agent-bus"
	if goos == "windows" {
		binName = "agent-bus.exe"
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo '{"version":"%s","wire_version":"1.4.0"}'
  exit 0
fi
if [ "$1" = "doctor" ]; then
  if [ "%v" = "true" ]; then
    echo '{"exit":0}'
    exit 0
  fi
  exit 1
fi
exit 0
`, ver, healthy)
	if !healthy {
		// Pass initial preflight doctor, fail ONLY on health check callback test unless bad_preflight desired
		script = fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo '{"version":"%s","wire_version":"1.4.0"}'
  exit 0
fi
echo '{"exit":0}'
exit 0
`, ver)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{
		Name:     binName,
		Mode:     0o755,
		Size:     int64(len(script)),
		Typeflag: tar.TypeReg,
	})
	_, _ = tw.Write([]byte(script))
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

type mockReleaseFixture struct {
	server       *httptest.Server
	pubKey       ed25519.PublicKey
	privKey      ed25519.PrivateKey
	tamperSig    atomic.Bool
	tamperAsset  atomic.Bool
	etagRequests atomic.Int32
}

func startMockGitHubReleases(t *testing.T, nextVer string, assetBytes []byte) *mockReleaseFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fix := &mockReleaseFixture{pubKey: pub, privKey: priv}
	goos := runtime.GOOS
	goarch := runtime.GOARCH
	assetName := fmt.Sprintf("agent-bus_%s_%s_%s.tar.gz", nextVer, goos, goarch)

	mfBytes, _ := json.Marshal(ReleaseManifest{
		Version:          nextVer,
		Channel:          "stable",
		WireVersion:      "1.4.0",
		MinPluginVersion: "2.0.0",
		Tag:              "v" + nextVer,
	})
	assetSum := sha256.Sum256(assetBytes)
	mfSum := sha256.Sum256(mfBytes)
	chkText := fmt.Sprintf("%s  %s\n%s  release-manifest.json\n",
		hex.EncodeToString(assetSum[:]), assetName,
		hex.EncodeToString(mfSum[:]),
	)
	sigRaw := ed25519.Sign(priv, []byte(chkText))
	sigB64 := base64.StdEncoding.EncodeToString(sigRaw) + "\n"

	mux := http.NewServeMux()
	fix.server = httptest.NewServer(mux)
	t.Cleanup(fix.server.Close)

	baseURL := fix.server.URL
	mux.HandleFunc("/repos/Helms-AI/agent-bus/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fix.etagRequests.Add(1)
		etag := `"rel-` + nextVer + `"`
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v" + nextVer,
			"assets": []map[string]any{
				{"name": "release-manifest.json", "browser_download_url": baseURL + "/assets/release-manifest.json"},
				{"name": "checksums.txt", "browser_download_url": baseURL + "/assets/checksums.txt"},
				{"name": "checksums.txt.sig", "browser_download_url": baseURL + "/assets/checksums.txt.sig"},
				{"name": assetName, "browser_download_url": baseURL + "/assets/" + assetName},
			},
		})
	})
	mux.HandleFunc("/assets/release-manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(mfBytes)
	})
	mux.HandleFunc("/assets/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(chkText))
	})
	mux.HandleFunc("/assets/checksums.txt.sig", func(w http.ResponseWriter, _ *http.Request) {
		if fix.tamperSig.Load() {
			bad := append([]byte{}, sigRaw...)
			bad[0] ^= 0xff
			_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString(bad)))
			return
		}
		_, _ = w.Write([]byte(sigB64))
	})
	mux.HandleFunc("/assets/"+assetName, func(w http.ResponseWriter, _ *http.Request) {
		if fix.tamperAsset.Load() {
			_, _ = w.Write([]byte("tampered archive content"))
			return
		}
		_, _ = w.Write(assetBytes)
	})

	return fix
}

func setupUpdaterTestEnv(t *testing.T, nextVer string) (work, targetBin string, env map[string]string) {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	work = filepath.Join(tmp, "work")
	cfgDir := filepath.Join(home, ".config", "agent-bus")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(work, 0o755)
	_ = os.MkdirAll(root, 0o700)

	// Project config tries to override update.policy="auto", must remain ignored!
	_ = os.WriteFile(filepath.Join(work, ".agent-bus.json"), []byte(`{"update":{"policy":"auto"}}`), 0o600)
	// Trusted user config sets notify/stage cleanly
	_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"agent":"agent-alpha","root":"`+root+`","update":{"policy":"notify"}}`), 0o600)

	binDir := filepath.Join(tmp, "bin")
	_ = os.MkdirAll(binDir, 0o755)
	targetBin = filepath.Join(binDir, "agent-bus")
	origScript := "#!/bin/sh\necho '{\"version\":\"2.0.0\",\"wire_version\":\"1.4.0\"}'\n"
	if err := os.WriteFile(targetBin, []byte(origScript), 0o755); err != nil {
		t.Fatal(err)
	}

	env = map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"AGENT_BUS_ROOT":  root,
	}
	return work, targetBin, env
}

func TestEmbeddedKeyParsesCleanlyAndAutoDisabledInCI(t *testing.T) {
	if _, err := ParseDefaultReleasePublicKey(); err != nil {
		t.Fatalf("ParseDefaultReleasePublicKey failed: %v", err)
	}
	if !IsAutoDisabled(map[string]string{"CI": "true"}) {
		t.Fatal("expected IsAutoDisabled=true under CI=true")
	}
	if !IsAutoDisabled(map[string]string{"GITHUB_ACTIONS": "true"}) {
		t.Fatal("expected IsAutoDisabled=true under GITHUB_ACTIONS")
	}
}

func TestUpdaterFailClosedSignatureChecksumDrainSwapAndRollback(t *testing.T) {
	nextVer := "9.9.0"
	goodArchive := buildFakeBinaryTarGz(t, nextVer, runtime.GOOS, true)
	fix := startMockGitHubReleases(t, nextVer, goodArchive)
	work, targetBin, env := setupUpdaterTestEnv(t, nextVer)

	baseOpts := Options{
		CWD:           work,
		Env:           env,
		TargetBinary:  targetBin,
		APIBaseURL:    fix.server.URL,
		VerifyKeys:    []ed25519.PublicKey{fix.pubKey},
		Force:         true,
		HealthTimeout: 2 * time.Second,
	}

	// 1. Check updates + ETag caching + verify project `.agent-bus.json` update override stayed ignored
	chk1, err := Check(context.Background(), baseOpts)
	if err != nil {
		t.Fatalf("Check #1: %v", err)
	}
	if !chk1.UpdateAvailable || chk1.LatestVersion != nextVer || chk1.Policy != "notify" {
		t.Fatalf("unexpected Check #1 result: %+v", chk1)
	}
	chk2, err := Check(context.Background(), baseOpts)
	if err != nil {
		t.Fatalf("Check #2: %v", err)
	}
	if !chk2.NotModified || !chk2.UpdateAvailable {
		t.Fatalf("expected HTTP 304 ETag hit on Check #2: %+v", chk2)
	}

	// 2. Fail-closed Ed25519 signature rejection -> binary remains v2.0.0 untouched
	fix.tamperSig.Store(true)
	if _, err := Apply(context.Background(), baseOpts); !buserr.HasCode(err, "update_signature") {
		t.Fatalf("expected update_signature rejection on tampered signature, got %v", err)
	}
	if raw, _ := os.ReadFile(targetBin); !strings.Contains(string(raw), "2.0.0") {
		t.Fatalf("target binary mutated after bad signature! %s", string(raw))
	}
	fix.tamperSig.Store(false)

	// 3. Fail-closed SHA-256 checksum rejection -> binary remains v2.0.0 untouched
	fix.tamperAsset.Store(true)
	if _, err := Apply(context.Background(), baseOpts); !buserr.HasCode(err, "update_checksum") {
		t.Fatalf("expected update_checksum rejection on tampered archive, got %v", err)
	}
	if raw, _ := os.ReadFile(targetBin); !strings.Contains(string(raw), "2.0.0") {
		t.Fatalf("target binary mutated after bad checksum! %s", string(raw))
	}
	fix.tamperAsset.Store(false)

	// 4. Automatic rollback when post-swap health check fails (zero interruption of active binary!)
	var drained atomic.Bool
	var restarts atomic.Int32
	badHealthOpts := baseOpts
	badHealthOpts.DrainFn = func(_ context.Context) error {
		drained.Store(true)
		return nil
	}
	badHealthOpts.RestartFn = func(_ context.Context) error {
		restarts.Add(1)
		return nil
	}
	badHealthOpts.HealthCheckFn = func(_ context.Context) error {
		return fmt.Errorf("simulated post-start health failure")
	}

	rbRes, rbErr := Apply(context.Background(), badHealthOpts)
	if !buserr.HasCode(rbErr, "update_rollback") || rbRes == nil || !rbRes.RolledBack {
		t.Fatalf("expected update_rollback on health failure, got res=%+v err=%v", rbRes, rbErr)
	}
	if !drained.Load() || restarts.Load() != 2 {
		t.Fatalf("expected drain before swap and restart on both apply+rollback: drained=%v restarts=%d", drained.Load(), restarts.Load())
	}
	if raw, _ := os.ReadFile(targetBin); !strings.Contains(string(raw), "2.0.0") {
		t.Fatalf("expected automatic rollback to restore original 2.0.0 binary, got %s", string(raw))
	}

	// 5. Clean Apply with Drain + Healthy post-start check succeeds atomically
	var drainOrder []string
	goodOpts := baseOpts
	goodOpts.DrainFn = func(_ context.Context) error {
		drainOrder = append(drainOrder, "drain")
		return nil
	}
	goodOpts.RestartFn = func(_ context.Context) error {
		drainOrder = append(drainOrder, "restart")
		return nil
	}
	goodOpts.HealthCheckFn = func(_ context.Context) error {
		drainOrder = append(drainOrder, "health")
		return nil
	}
	okRes, err := Apply(context.Background(), goodOpts)
	if err != nil {
		t.Fatalf("clean Apply failed: %v", err)
	}
	if !okRes.Applied || okRes.RolledBack || okRes.CurrentVersion != nextVer {
		t.Fatalf("unexpected Apply result: %+v", okRes)
	}
	if strings.Join(drainOrder, ",") != "drain,restart,health" {
		t.Fatalf("unexpected drain/restart/health sequence: %v", drainOrder)
	}
	if raw, _ := os.ReadFile(targetBin); !strings.Contains(string(raw), nextVer) {
		t.Fatalf("expected target binary swapped to %s, got %s", nextVer, string(raw))
	}
}

func TestMCPUpdateCheckAndApply(t *testing.T) {
	nextVer := "9.9.0"
	goodArchive := buildFakeBinaryTarGz(t, nextVer, runtime.GOOS, true)
	fix := startMockGitHubReleases(t, nextVer, goodArchive)
	work, targetBin, env := setupUpdaterTestEnv(t, nextVer)

	prevHook := mcpUpdaterOptionsHook
	t.Cleanup(func() { mcpUpdaterOptionsHook = prevHook })
	mcpUpdaterOptionsHook = func(o *Options) {
		o.TargetBinary = targetBin
		o.APIBaseURL = fix.server.URL
		o.VerifyKeys = []ed25519.PublicKey{fix.pubKey}
		o.HealthTimeout = 2 * time.Second
	}

	ctx := context.Background()

	// 1. MCPUpdateCheck respects trusted user policy and caches via ETag.
	rawChk1, err := MCPUpdateCheck(ctx, work, env, map[string]any{})
	if err != nil {
		t.Fatalf("MCPUpdateCheck #1 failed: %v", err)
	}
	chk1, ok := rawChk1.(*CheckResult)
	if !ok || !chk1.UpdateAvailable || chk1.LatestVersion != nextVer || chk1.CurrentVersion != version.Version || chk1.Policy != "notify" {
		t.Fatalf("unexpected MCPUpdateCheck #1 result: %#v", rawChk1)
	}

	rawChk2, err := MCPUpdateCheck(ctx, work, env, nil)
	if err != nil {
		t.Fatalf("MCPUpdateCheck #2 failed: %v", err)
	}
	chk2 := rawChk2.(*CheckResult)
	if !chk2.NotModified || !chk2.UpdateAvailable {
		t.Fatalf("expected ETag 304 hit on MCPUpdateCheck #2, got %+v", chk2)
	}

	// 2. MCPUpdateApply with dry_run=true verifies Ed25519 + SHA-256 + preflight without mutating target binary.
	rawDry, err := MCPUpdateApply(ctx, work, env, map[string]any{
		"dry_run": true,
		"force":   true,
	})
	if err != nil {
		t.Fatalf("MCPUpdateApply(dry_run) failed: %v", err)
	}
	dryRes := rawDry.(*CheckResult)
	if !dryRes.DryRun || dryRes.Applied || dryRes.StagedVersion != nextVer || dryRes.StagedPath == "" {
		t.Fatalf("unexpected dry_run result: %+v", dryRes)
	}
	if raw, _ := os.ReadFile(targetBin); !strings.Contains(string(raw), "2.0.0") {
		t.Fatalf("dry_run must not mutate target binary: %s", string(raw))
	}

	// 3. MCPUpdateApply fails closed on tampered signature.
	fix.tamperSig.Store(true)
	if _, err := MCPUpdateApply(ctx, work, env, map[string]any{"force": true}); !buserr.HasCode(err, "update_signature") {
		t.Fatalf("expected update_signature error on tampered sig, got %v", err)
	}
	fix.tamperSig.Store(false)

	// 4. MCPUpdateApply with force=true atomically applies verified release.
	rawApply, err := MCPUpdateApply(ctx, work, env, map[string]any{"force": true})
	if err != nil {
		t.Fatalf("MCPUpdateApply failed: %v", err)
	}
	applyRes := rawApply.(*CheckResult)
	if !applyRes.Applied || applyRes.RolledBack || applyRes.CurrentVersion != nextVer {
		t.Fatalf("unexpected apply result: %+v", applyRes)
	}
	if raw, _ := os.ReadFile(targetBin); !strings.Contains(string(raw), nextVer) {
		t.Fatalf("expected target binary swapped to %s, got %s", nextVer, string(raw))
	}

	// 5. Type validation on MCP args.
	if _, err := MCPUpdateApply(ctx, work, env, map[string]any{"dry_run": "yes"}); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for non-boolean dry_run, got %v", err)
	}
	if _, err := MCPUpdateCheck(ctx, work, env, map[string]any{"force": "yes"}); !buserr.HasCode(err, "usage") {
		t.Fatalf("expected usage error for non-boolean force, got %v", err)
	}
}

func TestRunPreflight_IncludesScrubbedDetailOnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "fake-agent-bus")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo '{"version":"2.2.4","wire_version":"1.4.0"}'
  exit 0
fi
if [ "$1" = "doctor" ]; then
  echo '{"fail":1,"checks":[{"level":"fail","id":"config.load","text":"malformed config json"}]}'
  exit 1
fi
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	err := runPreflight(context.Background(), bin, "2.2.4", nil)
	if !buserr.HasCode(err, "update_preflight") {
		t.Fatalf("expected update_preflight error, got %v", err)
	}
	if !strings.Contains(err.Error(), "malformed config json") {
		t.Fatalf("expected preflight error to include offline doctor output detail, got: %v", err)
	}
}
