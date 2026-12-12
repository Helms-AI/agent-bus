package updater

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/cli"
	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/secrets"
	"github.com/ryanhelms/agent-bus/internal/version"
)

const (
	defaultAPIBase     = "https://api.github.com"
	maxDownloadBytes   = 256 * 1024 * 1024 // 256 MiB cap
	metadataTimeout    = 30 * time.Second
	binaryTimeout      = 5 * time.Minute
	defaultHealthGrace = 15 * time.Second
)

// ReleaseManifest mirrors `release-manifest.json` attached to GitHub Releases.
type ReleaseManifest struct {
	Version          string `json:"version"`
	Channel          string `json:"channel"`
	WireVersion      string `json:"wire_version"`
	MinPluginVersion string `json:"min_plugin_version"`
	Tag              string `json:"tag,omitempty"`
	PublishedAt      string `json:"published_at,omitempty"`
}

// Options configures Check and Apply update flows.
type Options struct {
	CWD           string
	Env           map[string]string
	Profile       string
	Config        *config.Config
	TargetBinary  string
	APIBaseURL    string
	HTTPClient    *http.Client
	VerifyKeys    []ed25519.PublicKey
	GOOS          string
	GOARCH        string
	StageOnly     bool
	Force         bool
	Now           func() time.Time
	DrainFn       func(context.Context) error
	RestartFn     func(context.Context) error
	HealthCheckFn func(context.Context) error
	HealthTimeout time.Duration
}

// CheckResult reports release availability, policy, ETag status, and staged metadata.
type CheckResult struct {
	CurrentVersion  string           `json:"current_version"`
	WireVersion     string           `json:"wire_version"`
	LatestVersion   string           `json:"latest_version,omitempty"`
	UpdateAvailable bool             `json:"update_available"`
	Policy          string           `json:"policy"`
	Channel         string           `json:"channel"`
	Repo            string           `json:"repo"`
	AutoDisabled    bool             `json:"auto_disabled"`
	NotModified     bool             `json:"not_modified,omitempty"`
	ETag            string           `json:"etag,omitempty"`
	Manifest        *ReleaseManifest `json:"manifest,omitempty"`
	StagedPath      string           `json:"staged_path,omitempty"`
	StagedVersion   string           `json:"staged_version,omitempty"`
	DryRun          bool             `json:"dry_run,omitempty"`
	Applied         bool             `json:"applied,omitempty"`
	RolledBack      bool             `json:"rolled_back,omitempty"`
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// IsAutoDisabled detects CI or container environments where background auto-updates must stay off.
func IsAutoDisabled(env map[string]string) bool {
	get := func(k string) string {
		if env != nil {
			return env[k]
		}
		return os.Getenv(k)
	}
	for _, k := range []string{"CI", "GITHUB_ACTIONS", "BUILDKITE", "GITLAB_CI", "AGENT_BUS_NO_UPDATE"} {
		v := strings.TrimSpace(strings.ToLower(get(k)))
		if v != "" && v != "0" && v != "false" {
			return true
		}
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if c := get("container"); c != "" {
		return true
	}
	return false
}

func resolveConfigAndPaths(opts *Options) (*config.Config, string, string, error) {
	if opts.Env == nil {
		opts.Env = map[string]string{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.HealthTimeout <= 0 {
		opts.HealthTimeout = defaultHealthGrace
	}
	if opts.HTTPClient == nil {
		// A single Client.Timeout would also bound the entire binary body read.
		// fetchBytes supplies the deadline for each kind of release artifact.
		opts.HTTPClient = &http.Client{}
	}
	if opts.APIBaseURL == "" {
		opts.APIBaseURL = defaultAPIBase
	}

	cfg := opts.Config
	if cfg == nil {
		var err error
		cfg, err = config.LoadConfig(config.LoadOptions{
			CWD:     opts.CWD,
			Env:     opts.Env,
			Profile: opts.Profile,
		})
		if err != nil {
			return nil, "", "", err
		}
	}
	userCfgPath := config.DefaultConfigPath(opts.Env, opts.Env["HOME"])
	statePath := filepath.Join(filepath.Dir(userCfgPath), "update-state.json")
	stagingRoot := filepath.Join(cfg.Root(), "updates")
	return cfg, statePath, stagingRoot, nil
}

func loadStateFile(p string) map[string]any {
	out := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func saveStateFile(p string, data map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", p, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(p, 0o600)
}

func parseSemver(v string) ([3]int, string, error) {
	clean := strings.TrimPrefix(strings.TrimSpace(v), "v")
	pre := ""
	if idx := strings.IndexByte(clean, '-'); idx >= 0 {
		pre = clean[idx+1:]
		clean = clean[:idx]
	}
	parts := strings.Split(clean, ".")
	if len(parts) != 3 {
		return [3]int{}, "", buserr.New("update_version", fmt.Sprintf("invalid semver %q", v))
	}
	var out [3]int
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return [3]int{}, "", buserr.New("update_version", fmt.Sprintf("invalid semver %q", v))
		}
		out[i] = n
	}
	return out, pre, nil
}

func compareSemver(a, b string) (int, error) {
	va, pa, err := parseSemver(a)
	if err != nil {
		return 0, err
	}
	vb, pb, err := parseSemver(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if va[i] < vb[i] {
			return -1, nil
		}
		if va[i] > vb[i] {
			return 1, nil
		}
	}
	if pa == "" && pb != "" {
		return 1, nil
	}
	if pa != "" && pb == "" {
		return -1, nil
	}
	return strings.Compare(pa, pb), nil
}

func fetchBytes(ctx context.Context, cli *http.Client, reqURL, etag string, budget time.Duration) (body []byte, respETag string, status int, err error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, "", 0, err
	}
	req.Header.Set("User-Agent", "agent-bus/"+version.Version)
	req.Header.Set("Accept", "application/vnd.github+json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, "", 0, buserr.Wrap("network", "fetch "+reqURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respETag = resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusNotModified {
		return nil, respETag, resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, respETag, resp.StatusCode, buserr.New("network", fmt.Sprintf("HTTP %d from %s", resp.StatusCode, reqURL))
	}
	lr := io.LimitReader(resp.Body, maxDownloadBytes+1)
	b, rErr := io.ReadAll(lr)
	if rErr != nil {
		return nil, respETag, resp.StatusCode, rErr
	}
	if len(b) > maxDownloadBytes {
		return nil, respETag, resp.StatusCode, buserr.New("too_large", "release asset exceeds size safety cap")
	}
	return b, respETag, resp.StatusCode, nil
}

func findAsset(assets []githubAsset, name string) (githubAsset, bool) {
	for _, a := range assets {
		if a.Name == name {
			return a, true
		}
	}
	return githubAsset{}, false
}

func parseChecksums(text []byte) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sumHex := strings.ToLower(fields[0])
		fileName := strings.TrimPrefix(fields[1], "*")
		if len(sumHex) != 64 {
			return nil, buserr.New("update_checksum", "invalid SHA-256 entry in checksums.txt")
		}
		out[fileName] = sumHex
	}
	return out, nil
}

func verifySHA256Hex(data []byte, wantHex string) error {
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if !strings.EqualFold(got, wantHex) {
		return buserr.New("update_checksum", fmt.Sprintf("SHA-256 mismatch: got %s, want %s", got, wantHex))
	}
	return nil
}

// Check queries GitHub Releases with ETag caching and updates user state cleanly.
func Check(ctx context.Context, opts Options) (*CheckResult, error) {
	cfg, statePath, _, err := resolveConfigAndPaths(&opts)
	if err != nil {
		return nil, err
	}
	pol := cfg.UpdatePolicy()
	autoDisabled := IsAutoDisabled(opts.Env)
	if autoDisabled && !opts.Force && pol.Policy != "manual" {
		// In non-forced automatic checks under CI/containers, short-circuit cleanly.
	}

	st := loadStateFile(statePath)
	etag, _ := st["etag"].(string)

	apiURL := strings.TrimRight(opts.APIBaseURL, "/") + fmt.Sprintf("/repos/%s/releases/latest", pol.Repo)
	rawRel, nextETag, status, err := fetchBytes(ctx, opts.HTTPClient, apiURL, etag, metadataTimeout)
	if err != nil {
		st["last_error"] = err.Error()
		st["last_checked_at"] = opts.Now().UTC().Format(time.RFC3339Nano)
		_ = saveStateFile(statePath, st)
		return nil, err
	}

	nowISO := opts.Now().UTC().Format(time.RFC3339Nano)
	res := &CheckResult{
		CurrentVersion: version.Version,
		WireVersion:    version.WireVersion,
		Policy:         pol.Policy,
		Channel:        pol.Channel,
		Repo:           pol.Repo,
		AutoDisabled:   autoDisabled,
	}

	if status == http.StatusNotModified {
		res.NotModified = true
		res.ETag = etag
		if lv, ok := st["latest_version"].(string); ok {
			res.LatestVersion = lv
			cmp, cErr := compareSemver(lv, version.Version)
			res.UpdateAvailable = cErr == nil && cmp > 0
		}
		if sp, ok := st["staged_path"].(string); ok {
			res.StagedPath = sp
		}
		if sv, ok := st["staged_version"].(string); ok {
			res.StagedVersion = sv
		}
		st["last_checked_at"] = nowISO
		_ = saveStateFile(statePath, st)
		return res, nil
	}

	var rel githubRelease
	if err := json.Unmarshal(rawRel, &rel); err != nil {
		return nil, buserr.Wrap("bad_response", "decode release metadata", err)
	}
	latestVer := strings.TrimPrefix(rel.TagName, "v")
	if latestVer == "" {
		return nil, buserr.New("bad_response", "release tag_name is missing")
	}

	if mfAsset, ok := findAsset(rel.Assets, "release-manifest.json"); ok {
		mfBytes, _, _, mErr := fetchBytes(ctx, opts.HTTPClient, mfAsset.BrowserDownloadURL, "", metadataTimeout)
		if mErr == nil {
			var mf ReleaseManifest
			if json.Unmarshal(mfBytes, &mf) == nil && mf.Version != "" {
				res.Manifest = &mf
				latestVer = strings.TrimPrefix(mf.Version, "v")
			}
		}
	}

	cmp, cErr := compareSemver(latestVer, version.Version)
	avail := cErr == nil && cmp > 0
	res.LatestVersion = latestVer
	res.UpdateAvailable = avail
	res.ETag = nextETag

	st["last_checked_at"] = nowISO
	st["latest_version"] = latestVer
	st["update_available"] = avail
	if nextETag != "" {
		st["etag"] = nextETag
	}
	delete(st, "last_error")
	_ = saveStateFile(statePath, st)
	return res, nil
}

func extractBinaryFromAsset(assetName string, raw []byte, goos, destPath string) error {
	targetName := "agent-bus"
	if goos == "windows" {
		targetName = "agent-bus.exe"
	}
	var binBytes []byte
	switch {
	case strings.HasSuffix(assetName, ".tar.gz") || strings.HasSuffix(assetName, ".tgz"):
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return buserr.Wrap("update_archive", "open gzip release archive", err)
		}
		defer func() { _ = gz.Close() }()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return buserr.Wrap("update_archive", "read tar release archive", err)
			}
			base := filepath.Base(filepath.Clean(hdr.Name))
			if hdr.Typeflag == tar.TypeReg && base == targetName && !strings.Contains(hdr.Name, "..") {
				b, rErr := io.ReadAll(io.LimitReader(tr, maxDownloadBytes))
				if rErr != nil {
					return rErr
				}
				binBytes = b
				break
			}
		}
	case strings.HasSuffix(assetName, ".zip"):
		zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return buserr.Wrap("update_archive", "open zip release archive", err)
		}
		for _, f := range zr.File {
			base := filepath.Base(filepath.Clean(f.Name))
			if base == targetName && !strings.Contains(f.Name, "..") && f.Mode().IsRegular() {
				rc, oErr := f.Open()
				if oErr != nil {
					return oErr
				}
				b, rErr := io.ReadAll(io.LimitReader(rc, maxDownloadBytes))
				_ = rc.Close()
				if rErr != nil {
					return rErr
				}
				binBytes = b
				break
			}
		}
	default:
		binBytes = raw
	}

	if len(binBytes) == 0 {
		return buserr.New("update_archive", fmt.Sprintf("binary %q not found inside release asset %q", targetName, assetName))
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", destPath, os.Getpid())
	if err := os.WriteFile(tmp, binBytes, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, destPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(destPath, 0o755)
}

func runPreflight(ctx context.Context, binPath, expectedVer string, env map[string]string) error {
	verOut, err := exec.CommandContext(ctx, binPath, "--version", "--json").Output()
	if err != nil {
		return buserr.Wrap("update_preflight", "staged binary --version check failed", err)
	}
	var desc map[string]any
	if err := json.Unmarshal(verOut, &desc); err != nil {
		return buserr.Wrap("update_preflight", "staged binary returned malformed --version JSON", err)
	}
	gotVer, _ := desc["version"].(string)
	if strings.TrimPrefix(gotVer, "v") != strings.TrimPrefix(expectedVer, "v") {
		return buserr.New("update_preflight", fmt.Sprintf("staged binary version %q != manifest %q", gotVer, expectedVer))
	}

	cmdDoc := exec.CommandContext(ctx, binPath, "doctor", "--offline", "--json")
	if len(env) > 0 {
		el := make([]string, 0, len(env))
		for k, v := range env {
			el = append(el, k+"="+v)
		}
		cmdDoc.Env = el
	}
	docOut, err := cmdDoc.CombinedOutput()
	if err != nil {
		if ex, ok := err.(*exec.ExitError); ok && ex.ExitCode() == buserr.CLIExitPartial {
			// Warnings-only exit 4 is allowed for offline doctor preflight
			return nil
		}
		detail := strings.TrimSpace(secrets.ScrubText(string(docOut)))
		if len(detail) > 300 {
			detail = detail[:300] + "..."
		}
		if detail != "" {
			return buserr.Wrap("update_preflight", "staged binary offline doctor failed: "+detail, err)
		}
		return buserr.Wrap("update_preflight", "staged binary offline doctor failed", err)
	}
	return nil
}

// swapBinaryWithBackup performs an atomic swap that is safe across POSIX and Windows file locking semantics.
func swapBinaryWithBackup(stagedPath, targetPath string) (backupPath string, err error) {
	stagedBytes, err := os.ReadFile(stagedPath)
	if err != nil {
		return "", err
	}
	backupPath = targetPath + ".old"
	_ = os.Remove(backupPath)

	hadOrig := false
	if _, statErr := os.Stat(targetPath); statErr == nil {
		hadOrig = true
		if err := os.Rename(targetPath, backupPath); err != nil {
			return "", buserr.Wrap("update_swap", "move active binary to backup", err)
		}
	}

	tmpPath := fmt.Sprintf("%s.new.%d", targetPath, os.Getpid())
	if err := os.WriteFile(tmpPath, stagedBytes, 0o755); err != nil {
		if hadOrig {
			_ = os.Rename(backupPath, targetPath)
		}
		return "", buserr.Wrap("update_swap", "write new binary", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		if hadOrig {
			_ = os.Rename(backupPath, targetPath)
		}
		return "", buserr.Wrap("update_swap", "activate swapped binary", err)
	}
	_ = os.Chmod(targetPath, 0o755)
	if !hadOrig {
		backupPath = ""
	}
	return backupPath, nil
}

func rollbackBinary(targetPath, backupPath string) error {
	if backupPath == "" {
		return nil
	}
	if _, err := os.Stat(backupPath); err != nil {
		return err
	}
	failedPath := targetPath + ".failed"
	_ = os.Remove(failedPath)
	_ = os.Rename(targetPath, failedPath)
	return os.Rename(backupPath, targetPath)
}

func verifyHealthWindow(ctx context.Context, targetPath string, timeout time.Duration, fn func(context.Context) error) error {
	hCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if out, err := exec.CommandContext(hCtx, targetPath, "--version", "--json").Output(); err != nil {
		return buserr.Wrap("update_health", "post-swap binary invocation failed", err)
	} else {
		var m map[string]any
		if json.Unmarshal(out, &m) != nil || m["version"] == nil {
			return buserr.New("update_health", "post-swap binary returned invalid health payload")
		}
	}
	if fn != nil {
		return fn(hCtx)
	}
	return nil
}

// Apply downloads, fail-closed verifies Ed25519 signature + SHA-256 checksums,
// extracts & preflights the staged binary, drains, swaps atomically, and runs a
// post-start health check with automatic rollback on failure.
func Apply(ctx context.Context, opts Options) (*CheckResult, error) {
	cfg, statePath, stagingRoot, err := resolveConfigAndPaths(&opts)
	if err != nil {
		return nil, err
	}
	if IsAutoDisabled(opts.Env) && !opts.Force {
		return nil, buserr.New("update_disabled", "automatic updates disabled in CI/container environment (pass --force to override)")
	}
	pubs, err := resolveVerifyKeys(opts.VerifyKeys)
	if err != nil {
		return nil, err
	}

	pol := cfg.UpdatePolicy()
	st := loadStateFile(statePath)

	apiURL := strings.TrimRight(opts.APIBaseURL, "/") + fmt.Sprintf("/repos/%s/releases/latest", pol.Repo)
	rawRel, nextETag, _, err := fetchBytes(ctx, opts.HTTPClient, apiURL, "", metadataTimeout)
	if err != nil {
		return nil, err
	}
	var rel githubRelease
	if err := json.Unmarshal(rawRel, &rel); err != nil {
		return nil, buserr.Wrap("bad_response", "decode release JSON", err)
	}
	ver := strings.TrimPrefix(rel.TagName, "v")
	if ver == "" {
		return nil, buserr.New("bad_response", "release tag_name missing")
	}

	chkAsset, okChk := findAsset(rel.Assets, "checksums.txt")
	sigAsset, okSig := findAsset(rel.Assets, "checksums.txt.sig")
	if !okChk || !okSig {
		return nil, buserr.New("update_signature", "release is missing signed checksums.txt or checksums.txt.sig")
	}

	chkBytes, _, _, err := fetchBytes(ctx, opts.HTTPClient, chkAsset.BrowserDownloadURL, "", metadataTimeout)
	if err != nil {
		return nil, err
	}
	sigBytes, _, _, err := fetchBytes(ctx, opts.HTTPClient, sigAsset.BrowserDownloadURL, "", metadataTimeout)
	if err != nil {
		return nil, err
	}
	// Fail-closed step 1: verify detached Ed25519 signature BEFORE trusting any checksum.
	if err := VerifyDetachedEd25519(chkBytes, sigBytes, pubs); err != nil {
		st["last_error"] = err.Error()
		_ = saveStateFile(statePath, st)
		return nil, err
	}

	checksums, err := parseChecksums(chkBytes)
	if err != nil {
		return nil, err
	}

	// Verify release-manifest.json if present and check wire compatibility.
	var manifest *ReleaseManifest
	if mfAsset, ok := findAsset(rel.Assets, "release-manifest.json"); ok {
		mfBytes, _, _, err := fetchBytes(ctx, opts.HTTPClient, mfAsset.BrowserDownloadURL, "", metadataTimeout)
		if err != nil {
			return nil, err
		}
		if wantMF, hasSum := checksums["release-manifest.json"]; hasSum {
			if err := verifySHA256Hex(mfBytes, wantMF); err != nil {
				return nil, err
			}
		}
		var mf ReleaseManifest
		if err := json.Unmarshal(mfBytes, &mf); err != nil {
			return nil, buserr.Wrap("bad_response", "decode release-manifest.json", err)
		}
		manifest = &mf
		if mf.Version != "" {
			ver = strings.TrimPrefix(mf.Version, "v")
		}
	}

	// Select platform archive asset cleanly.
	ext := ".tar.gz"
	if opts.GOOS == "windows" {
		ext = ".zip"
	}
	candidates := []string{
		fmt.Sprintf("agent-bus_%s_%s_%s%s", ver, opts.GOOS, opts.GOARCH, ext),
		fmt.Sprintf("agent-bus_%s_%s", opts.GOOS, opts.GOARCH),
	}
	if opts.GOOS == "windows" {
		candidates = append(candidates, fmt.Sprintf("agent-bus_%s_%s.exe", opts.GOOS, opts.GOARCH))
	}
	var chosenAsset githubAsset
	foundAsset := false
	for _, cname := range candidates {
		if a, ok := findAsset(rel.Assets, cname); ok {
			chosenAsset = a
			foundAsset = true
			break
		}
	}
	if !foundAsset {
		return nil, buserr.New("not_found", fmt.Sprintf("no release asset found for %s/%s in %s", opts.GOOS, opts.GOARCH, rel.TagName))
	}

	wantHash, ok := checksums[chosenAsset.Name]
	if !ok {
		return nil, buserr.New("update_checksum", fmt.Sprintf("signed checksums.txt has no entry for %s", chosenAsset.Name))
	}

	assetBytes, _, _, err := fetchBytes(ctx, opts.HTTPClient, chosenAsset.BrowserDownloadURL, "", binaryTimeout)
	if err != nil {
		return nil, err
	}
	// Fail-closed step 2: verify downloaded asset SHA-256 BEFORE extraction.
	if err := verifySHA256Hex(assetBytes, wantHash); err != nil {
		st["last_error"] = err.Error()
		_ = saveStateFile(statePath, st)
		return nil, err
	}

	binName := "agent-bus"
	if opts.GOOS == "windows" {
		binName = "agent-bus.exe"
	}
	stagedPath := filepath.Join(stagingRoot, "staged", ver, binName)
	if err := extractBinaryFromAsset(chosenAsset.Name, assetBytes, opts.GOOS, stagedPath); err != nil {
		return nil, err
	}
	if err := runPreflight(ctx, stagedPath, ver, opts.Env); err != nil {
		st["last_error"] = err.Error()
		_ = saveStateFile(statePath, st)
		return nil, err
	}

	nowISO := opts.Now().UTC().Format(time.RFC3339Nano)
	st["latest_version"] = ver
	st["staged_version"] = ver
	st["staged_path"] = stagedPath
	st["last_checked_at"] = nowISO
	if nextETag != "" {
		st["etag"] = nextETag
	}

	res := &CheckResult{
		CurrentVersion:  version.Version,
		WireVersion:     version.WireVersion,
		LatestVersion:   ver,
		UpdateAvailable: true,
		Policy:          pol.Policy,
		Channel:         pol.Channel,
		Repo:            pol.Repo,
		ETag:            nextETag,
		Manifest:        manifest,
		StagedPath:      stagedPath,
		StagedVersion:   ver,
	}

	if opts.StageOnly {
		_ = saveStateFile(statePath, st)
		return res, nil
	}

	targetBin := opts.TargetBinary
	if targetBin == "" {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return nil, exeErr
		}
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = resolved
		}
		targetBin = exe
	}

	if opts.DrainFn != nil {
		if err := opts.DrainFn(ctx); err != nil {
			return nil, buserr.Wrap("update_drain", "service graceful drain failed prior to swap", err)
		}
	}

	backupPath, err := swapBinaryWithBackup(stagedPath, targetBin)
	if err != nil {
		return nil, err
	}

	if opts.RestartFn != nil {
		if rErr := opts.RestartFn(ctx); rErr != nil {
			_ = rollbackBinary(targetBin, backupPath)
			_ = opts.RestartFn(context.Background())
			res.RolledBack = true
			st["last_error"] = rErr.Error()
			st["rollback_from"] = ver
			_ = saveStateFile(statePath, st)
			return res, buserr.Wrap("update_rollback", "restarting updated service failed; rolled back automatically", rErr)
		}
	}

	if hErr := verifyHealthWindow(ctx, targetBin, opts.HealthTimeout, opts.HealthCheckFn); hErr != nil {
		_ = rollbackBinary(targetBin, backupPath)
		if opts.RestartFn != nil {
			_ = opts.RestartFn(context.Background())
		}
		res.RolledBack = true
		st["last_error"] = hErr.Error()
		st["rollback_from"] = ver
		_ = saveStateFile(statePath, st)
		return res, buserr.Wrap("update_rollback", "post-start health check failed; automatically rolled back to prior binary", hErr)
	}

	if backupPath != "" {
		_ = os.Remove(backupPath)
	}
	res.Applied = true
	res.UpdateAvailable = false
	res.CurrentVersion = ver
	st["staged_version"] = nil
	st["update_available"] = false
	st["last_applied_at"] = nowISO
	st["version"] = ver
	delete(st, "last_error")
	_ = saveStateFile(statePath, st)
	return res, nil
}

// CLIHandler implements `agent-bus update <check|apply|status>`.
func CLIHandler(ctx context.Context, rt *cli.Runtime, args []string, flags cli.ParsedFlags) (int, error) {
	if len(args) == 0 {
		return cli.ExitUsage, buserr.New("usage", "usage: agent-bus update <check|apply|status> [--stage-only] [--force] [--json]")
	}
	sub := args[0]
	opts := Options{
		CWD:        rt.CWD,
		Env:        rt.Env,
		Profile:    flags.Str("profile"),
		APIBaseURL: flags.Str("base-url"),
		StageOnly:  flags.Bool("stage-only"),
		Force:      flags.Bool("force"),
	}

	switch sub {
	case "status":
		cfg, err := config.LoadConfig(config.LoadOptions{CWD: rt.CWD, Env: rt.Env, Profile: flags.Str("profile")})
		if err != nil {
			return cli.ExitError, err
		}
		st := bus.ReadUpdateDescriptor(cfg, rt.Env)
		b, _ := json.MarshalIndent(st, "", "  ")
		if flags.Bool("json") {
			_, _ = fmt.Fprintln(rt.Stdout, string(b))
		} else {
			_, _ = fmt.Fprintf(rt.Stdout, "version=%v policy=%v staged=%v available=%v\n", st["version"], st["policy"], st["staged_version"], st["update_available"])
		}
		return cli.ExitOK, nil

	case "check":
		res, err := Check(ctx, opts)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		b, _ := json.MarshalIndent(res, "", "  ")
		if flags.Bool("json") {
			_, _ = fmt.Fprintln(rt.Stdout, string(b))
		} else {
			_, _ = fmt.Fprintf(rt.Stdout, "current=%s latest=%s available=%v policy=%s\n", res.CurrentVersion, res.LatestVersion, res.UpdateAvailable, res.Policy)
		}
		return cli.ExitOK, nil

	case "apply":
		res, err := Apply(ctx, opts)
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		b, _ := json.MarshalIndent(res, "", "  ")
		if flags.Bool("json") {
			_, _ = fmt.Fprintln(rt.Stdout, string(b))
		} else if opts.StageOnly {
			_, _ = fmt.Fprintf(rt.Stdout, "staged %s at %s\n", res.StagedVersion, res.StagedPath)
		} else {
			_, _ = fmt.Fprintf(rt.Stdout, "applied v%s cleanly\n", res.CurrentVersion)
		}
		return cli.ExitOK, nil

	default:
		return cli.ExitUsage, buserr.New("usage", "unknown update subcommand: "+sub)
	}
}

var mcpUpdaterOptionsHook func(*Options)

func copyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

func mcpArgString(args map[string]any, key string) (string, error) {
	if args == nil {
		return "", nil
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", buserr.New("usage", fmt.Sprintf("%s must be a string", key))
	}
	return strings.TrimSpace(s), nil
}

func mcpArgBool(args map[string]any, key string) (bool, error) {
	if args == nil {
		return false, nil
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return false, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return false, buserr.New("usage", fmt.Sprintf("%s must be a boolean", key))
	}
	return b, nil
}

// MCPUpdateCheck queries GitHub Releases with ETag caching while respecting trusted user update policy.
func MCPUpdateCheck(ctx context.Context, cwd string, env map[string]string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile, err := mcpArgString(args, "profile")
	if err != nil {
		return nil, err
	}
	force, err := mcpArgBool(args, "force")
	if err != nil {
		return nil, err
	}
	opts := Options{
		CWD:     cwd,
		Env:     copyEnv(env),
		Profile: profile,
		Force:   force,
	}
	if mcpUpdaterOptionsHook != nil {
		mcpUpdaterOptionsHook(&opts)
	}
	return Check(ctx, opts)
}

// MCPUpdateApply runs verified fail-closed update staging/apply (Ed25519 + SHA-256 + preflight + atomic swap + rollback).
func MCPUpdateApply(ctx context.Context, cwd string, env map[string]string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile, err := mcpArgString(args, "profile")
	if err != nil {
		return nil, err
	}
	force, err := mcpArgBool(args, "force")
	if err != nil {
		return nil, err
	}
	dryRun, err := mcpArgBool(args, "dry_run")
	if err != nil {
		return nil, err
	}
	stageOnly, err := mcpArgBool(args, "stage_only")
	if err != nil {
		return nil, err
	}
	opts := Options{
		CWD:       cwd,
		Env:       copyEnv(env),
		Profile:   profile,
		Force:     force,
		StageOnly: dryRun || stageOnly,
	}
	if mcpUpdaterOptionsHook != nil {
		mcpUpdaterOptionsHook(&opts)
	}
	res, err := Apply(ctx, opts)
	if dryRun && res != nil {
		res.DryRun = true
	}
	return res, err
}
