package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/secrets"
)

const (
	ExtensionManifestSchemaVersion   = 1
	ExtensionManifestSchemaVersionV2 = 2
	DefaultGitHubAPIBase             = "https://api.github.com"

	maxMetadataBytes     = 1 << 20   // 1 MiB
	maxTarballBytes      = 64 << 20  // 64 MiB
	maxUncompressedBytes = 128 << 20 // 128 MiB
	maxTarEntries        = 4096
)

var (
	extPackageNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	githubRepoRe     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	releaseTagRe     = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,128}$`)
	semverExtractRe  = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)
)

// ExtensionRuntimeSpec declares the runtime driver, interpreter/binary, and arguments inside extension.json v1/v2.
type ExtensionRuntimeSpec struct {
	Kind       string   `json:"kind,omitempty"` // subprocess (default) | wasm | oci
	Command    string   `json:"command,omitempty"`
	MinVersion string   `json:"min_version,omitempty"`
	Entrypoint string   `json:"entrypoint,omitempty"`
	Args       []string `json:"args,omitempty"`
	Image      string   `json:"image,omitempty"`
	WasmModule string   `json:"wasm_module,omitempty"`
	IPC        string   `json:"ipc,omitempty"` // stdio (default) | uds
}

// ExtensionSupervisionSpec declares optional restart policy and resource guardrails (extension.json v2).
type ExtensionSupervisionSpec struct {
	RestartPolicy         string `json:"restart_policy,omitempty"`          // permanent (default) | transient | never
	MaxRestartsPerMinute  int    `json:"max_restarts_per_minute,omitempty"` // default 5
	HealthIntervalSeconds int    `json:"health_interval_seconds,omitempty"` // default 30
	MemoryMB              int    `json:"memory_mb,omitempty"`
	Network               string `json:"network,omitempty"` // default | none
}

// ExtensionFiltersSpec declares default room and marker filters inside extension.json v1.
type ExtensionFiltersSpec struct {
	Rooms   []string `json:"rooms,omitempty"`
	Markers []string `json:"markers,omitempty"`
}

// ExtensionArtifactSpec declares the verified release tarball and file hashes inside extension.json v1.
type ExtensionArtifactSpec struct {
	Filename         string            `json:"filename"`
	SHA256           string            `json:"sha256"`
	EntrypointSHA256 string            `json:"entrypoint_sha256"`
	FilesSHA256      map[string]string `json:"files_sha256,omitempty"`
}

// ExtensionManifest models the canonical extension.json v1/v2 release contract.
type ExtensionManifest struct {
	SchemaVersion   int                  `json:"schema_version"`
	Name            string               `json:"name"`
	Version         string               `json:"version"`
	ProtocolVersion int                  `json:"protocol_version"`
	Repository      string               `json:"repository"`
	ReleaseTag      string               `json:"release_tag"`
	Type            string               `json:"type"`
	DefaultMode     string               `json:"default_mode"`
	Projection      EventProjection      `json:"projection,omitempty"`
	Runtime         ExtensionRuntimeSpec `json:"runtime"`
	Capabilities    Capabilities         `json:"capabilities"`
	DefaultFilters  ExtensionFiltersSpec      `json:"default_filters,omitempty"`
	EnvVars         []string                  `json:"env_vars,omitempty"`
	Supervision     *ExtensionSupervisionSpec `json:"supervision,omitempty"`
	Artifact        ExtensionArtifactSpec     `json:"artifact"`
}

// InstalledExtensionRecord is stored in JetStream KV (`ABEXT_REGISTRY_<ns>`) or local registry.
type InstalledExtensionRecord struct {
	SchemaVersion    int               `json:"schema_version"`
	Name             string            `json:"name"`
	Version          string            `json:"version"`
	Repository       string            `json:"repository"`
	ReleaseTag       string            `json:"release_tag"`
	BlobKey          string            `json:"blob_key"`
	PreviousBlobKey  string            `json:"previous_blob_key,omitempty"`
	TarballSHA256    string            `json:"tarball_sha256"`
	EntrypointSHA256 string            `json:"entrypoint_sha256"`
	Enabled          bool              `json:"enabled"`
	Mode             string            `json:"mode"`
	Rooms            []string          `json:"rooms,omitempty"`
	Markers          []string          `json:"markers,omitempty"`
	EnvVars          []string          `json:"env_vars,omitempty"`
	InstalledAt      string            `json:"installed_at"`
	UpdatedAt        string            `json:"updated_at"`
	Manifest         ExtensionManifest `json:"manifest"`
}

// ParsePackageSpec parses `<owner>/<repo>` or `<owner>/<repo>@<tag>` strictly.
func ParsePackageSpec(spec string) (repo, tag string, err error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return "", "", buserr.New("usage", "package spec must be <owner>/<repo>[@<tag>]")
	}
	if idx := strings.IndexByte(s, '@'); idx >= 0 {
		repo = strings.TrimSpace(s[:idx])
		tag = strings.TrimSpace(s[idx+1:])
		if tag == "" || !releaseTagRe.MatchString(tag) {
			return "", "", buserr.New("usage", fmt.Sprintf("invalid release tag %q in package spec", tag))
		}
	} else {
		repo = s
	}
	if !githubRepoRe.MatchString(repo) || strings.Contains(repo, "..") {
		return "", "", buserr.New("usage", fmt.Sprintf("invalid GitHub repository %q (expected owner/repo)", repo))
	}
	return repo, tag, nil
}

// ValidateSafeRelPath rejects absolute paths, backslashes, `..` traversal, or control characters.
func ValidateSafeRelPath(raw string) (string, error) {
	if raw == "" {
		return "", buserr.New("bad_package", "empty relative path")
	}
	if strings.ContainsRune(raw, 0) || strings.Contains(raw, `\`) {
		return "", buserr.New("bad_package", fmt.Sprintf("unsafe path %q", raw))
	}
	if strings.HasPrefix(raw, "/") {
		return "", buserr.New("bad_package", fmt.Sprintf("absolute path %q is not allowed in extension package", raw))
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", buserr.New("bad_package", fmt.Sprintf("control character in path %q", raw))
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", buserr.New("bad_package", fmt.Sprintf("path traversal %q is not allowed in extension package", raw))
	}
	return cleaned, nil
}

func validateBlobKey(blobKey string) error {
	if blobKey == "" || blobKey == "." || blobKey == ".." || strings.ContainsAny(blobKey, `/\`) || strings.Contains(blobKey, "..") {
		return buserr.New("bad_package", fmt.Sprintf("invalid extension blob key %q", blobKey))
	}
	for _, r := range blobKey {
		if r < 0x20 || r == 0x7f {
			return buserr.New("bad_package", fmt.Sprintf("control character in extension blob key %q", blobKey))
		}
	}
	return nil
}

func ensurePathWithinDir(baseDir, targetPath string) error {
	absBase, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return buserr.Wrap("bad_package", "resolve extension base directory", err)
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return buserr.Wrap("bad_package", "resolve extension target path", err)
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return buserr.Wrap("bad_package", "compute relative extension path", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return buserr.New("bad_package", fmt.Sprintf("extension path %q escapes base directory", targetPath))
	}
	return nil
}

func cloneManifestForValidation(m *ExtensionManifest) ExtensionManifest {
	cp := *m
	if m.Supervision != nil {
		sup := *m.Supervision
		cp.Supervision = &sup
	}
	return cp
}

func validateInstalledRecord(rec *InstalledExtensionRecord) error {
	if rec == nil {
		return buserr.New("bad_package", "extension record is nil")
	}
	if !extPackageNameRe.MatchString(rec.Name) {
		return buserr.New("bad_package", fmt.Sprintf("invalid extension record name %q", rec.Name))
	}
	manCopy := cloneManifestForValidation(&rec.Manifest)
	if err := ValidateExtensionManifest(&manCopy); err != nil {
		return err
	}
	if rec.Mode != "" && !manCopy.Projection.validFor(rec.Mode) {
		return buserr.New("bad_package", "metrics projection requires tap mode")
	}
	if rec.Name != manCopy.Name {
		return buserr.New("bad_package", fmt.Sprintf("extension record name %q does not match manifest name %q", rec.Name, manCopy.Name))
	}
	if strings.TrimSpace(rec.Version) == "" || len(rec.Version) > 64 {
		return buserr.New("bad_package", "extension record requires a non-empty version")
	}
	sha := strings.ToLower(strings.TrimSpace(rec.TarballSHA256))
	if !sha256Hex64Re.MatchString(sha) {
		return buserr.New("bad_package", "extension record tarball_sha256 must be 64 lowercase hex characters")
	}
	if err := validateBlobKey(rec.BlobKey); err != nil {
		return err
	}
	if rec.PreviousBlobKey != "" {
		if err := validateBlobKey(rec.PreviousBlobKey); err != nil {
			return err
		}
	}
	for _, k := range rec.EnvVars {
		if !envVarNameRe.MatchString(k) {
			return buserr.New("bad_package", fmt.Sprintf("invalid env_vars entry %q in extension record", k))
		}
	}
	return nil
}

// ValidateExtensionManifest enforces the extension.json v1/v2 contract fail-closed.
func ValidateExtensionManifest(m *ExtensionManifest) error {
	if m == nil {
		return buserr.New("bad_package", "extension manifest is nil")
	}
	if m.SchemaVersion != ExtensionManifestSchemaVersion && m.SchemaVersion != ExtensionManifestSchemaVersionV2 {
		return buserr.New("bad_package", fmt.Sprintf("unsupported extension.json schema_version %d (expected 1 or 2)", m.SchemaVersion))
	}
	if m.ProtocolVersion != SubprocessProtocolVersion {
		return buserr.New("bad_package", fmt.Sprintf("unsupported extension protocol_version %d (expected %d)", m.ProtocolVersion, SubprocessProtocolVersion))
	}
	if !extPackageNameRe.MatchString(m.Name) {
		return buserr.New("bad_package", fmt.Sprintf("invalid extension name %q (must match ^[a-z0-9][a-z0-9-]{0,31}$)", m.Name))
	}
	if strings.TrimSpace(m.Version) == "" || len(m.Version) > 64 {
		return buserr.New("bad_package", "extension manifest requires a non-empty version")
	}
	if m.Type == "" {
		m.Type = "subprocess"
	}
	if m.Type != "subprocess" && m.Type != "wasm" && m.Type != "oci" {
		return buserr.New("bad_package", fmt.Sprintf("unsupported extension package type %q (expected subprocess, wasm, or oci)", m.Type))
	}
	if m.Runtime.Kind == "" {
		m.Runtime.Kind = m.Type
	}
	if m.Runtime.Kind != "subprocess" && m.Runtime.Kind != "wasm" && m.Runtime.Kind != "oci" {
		return buserr.New("bad_package", fmt.Sprintf("unsupported runtime.kind %q (expected subprocess, wasm, or oci)", m.Runtime.Kind))
	}
	if m.Runtime.IPC != "" && m.Runtime.IPC != "stdio" && m.Runtime.IPC != "uds" {
		return buserr.New("bad_package", fmt.Sprintf("unsupported runtime.ipc %q (expected stdio or uds)", m.Runtime.IPC))
	}
	if m.Supervision != nil {
		rp := strings.ToLower(strings.TrimSpace(m.Supervision.RestartPolicy))
		if rp == "on-failure" {
			rp = "transient"
		}
		m.Supervision.RestartPolicy = rp
		if rp != "" && rp != "permanent" && rp != "transient" && rp != "never" {
			return buserr.New("bad_package", fmt.Sprintf("invalid supervision.restart_policy %q (expected permanent, transient, on-failure, or never)", rp))
		}
		netMode := strings.ToLower(strings.TrimSpace(m.Supervision.Network))
		m.Supervision.Network = netMode
		if netMode != "" && netMode != "default" && netMode != "none" {
			return buserr.New("bad_package", fmt.Sprintf("invalid supervision.network %q (expected default or none)", netMode))
		}
	}
	if m.DefaultMode == "" {
		m.DefaultMode = ModeReplicate
	}
	if !slices.Contains(ValidModes, m.DefaultMode) {
		return buserr.New("bad_package", fmt.Sprintf("invalid default_mode %q", m.DefaultMode))
	}
	if m.Projection != "" && (!m.Projection.validFor(m.DefaultMode) || m.Type != "subprocess" || m.Runtime.Kind != "subprocess" || !m.Capabilities.Tap) {
		return buserr.New("bad_package", "projection must be metrics and requires a subprocess tap with capabilities.tap")
	}
	if m.Runtime.Kind == "subprocess" {
		if strings.TrimSpace(m.Runtime.Command) == "" {
			return buserr.New("bad_package", "extension manifest runtime.command must be non-empty")
		}
		ep, err := ValidateSafeRelPath(m.Runtime.Entrypoint)
		if err != nil {
			return buserr.New("bad_package", "invalid runtime.entrypoint: "+err.Error())
		}
		m.Runtime.Entrypoint = ep
	} else if m.Runtime.Entrypoint != "" {
		ep, err := ValidateSafeRelPath(m.Runtime.Entrypoint)
		if err != nil {
			return buserr.New("bad_package", "invalid runtime.entrypoint: "+err.Error())
		}
		m.Runtime.Entrypoint = ep
	}
	for _, k := range m.EnvVars {
		if !envVarNameRe.MatchString(k) {
			return buserr.New("bad_package", fmt.Sprintf("invalid env_vars entry %q", k))
		}
	}
	if m.Artifact.Filename == "" || strings.ContainsAny(m.Artifact.Filename, `/\`) || m.Artifact.Filename == "." || m.Artifact.Filename == ".." {
		return buserr.New("bad_package", fmt.Sprintf("invalid artifact.filename %q", m.Artifact.Filename))
	}
	m.Artifact.SHA256 = strings.ToLower(strings.TrimSpace(m.Artifact.SHA256))
	if !sha256Hex64Re.MatchString(m.Artifact.SHA256) {
		return buserr.New("bad_package", "artifact.sha256 must be 64 lowercase hex characters")
	}
	m.Artifact.EntrypointSHA256 = strings.ToLower(strings.TrimSpace(m.Artifact.EntrypointSHA256))
	if !sha256Hex64Re.MatchString(m.Artifact.EntrypointSHA256) {
		return buserr.New("bad_package", "artifact.entrypoint_sha256 must be 64 lowercase hex characters")
	}
	if len(m.Artifact.FilesSHA256) > 0 {
		cleanMap := make(map[string]string, len(m.Artifact.FilesSHA256))
		for k, v := range m.Artifact.FilesSHA256 {
			rel, pErr := ValidateSafeRelPath(k)
			if pErr != nil {
				return buserr.New("bad_package", "invalid artifact.files_sha256 path: "+pErr.Error())
			}
			low := strings.ToLower(strings.TrimSpace(v))
			if !sha256Hex64Re.MatchString(low) {
				return buserr.New("bad_package", fmt.Sprintf("invalid sha256 for artifact file %q", rel))
			}
			cleanMap[rel] = low
		}
		m.Artifact.FilesSHA256 = cleanMap
	}
	return nil
}

// ParseChecksums parses standard `sha256sum` lines (`<64-hex>  <filename>` or `<64-hex> *<filename>`).
func ParseChecksums(raw []byte) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		fields := strings.Fields(s)
		if len(fields) < 2 {
			return nil, buserr.New("bad_package", "malformed line in checksums.txt")
		}
		sum := strings.ToLower(fields[0])
		if !sha256Hex64Re.MatchString(sum) {
			return nil, buserr.New("bad_package", fmt.Sprintf("invalid sha256 in checksums.txt: %q", fields[0]))
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		out[name] = sum
	}
	if len(out) == 0 {
		return nil, buserr.New("bad_package", "checksums.txt is empty")
	}
	return out, nil
}

func verifyBytesSHA256(data []byte, expectedHex, label string) error {
	want, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(expectedHex)))
	if err != nil || len(want) != sha256.Size {
		return buserr.New("digest_mismatch", fmt.Sprintf("invalid expected sha256 for %s", label))
	}
	got := sha256.Sum256(data)
	if subtle.ConstantTimeCompare(got[:], want) != 1 {
		return buserr.New("digest_mismatch", fmt.Sprintf("sha256 digest mismatch for %s", label))
	}
	return nil
}

// FetchPackageOptions controls GitHub Release package retrieval.
type FetchPackageOptions struct {
	Repository string
	Tag        string // optional; empty fetches /releases/latest
	APIBaseURL string // defaults to AGENT_BUS_EXTENSION_API_BASE or https://api.github.com
	Env        map[string]string
	HTTPClient *http.Client
	AllowHTTP  bool // test-only loopback override
}

// FetchedPackage contains cryptographically verified release artifacts.
type FetchedPackage struct {
	Manifest    ExtensionManifest
	ManifestRaw []byte
	Tarball     []byte
	Checksums   map[string]string
	ReleaseTag  string
}

type ghReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	URL                string `json:"url"`
}

type ghReleaseResponse struct {
	TagName string           `json:"tag_name"`
	Assets  []ghReleaseAsset `json:"assets"`
}

func envGet(env map[string]string, key string) string {
	if env != nil {
		if v, ok := env[key]; ok {
			return v
		}
	}
	return os.Getenv(key)
}

func githubAuthToken(env map[string]string) string {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if tok := strings.TrimSpace(envGet(env, k)); tok != "" {
			secrets.RegisterSecret(tok)
			return tok
		}
	}
	return ""
}

func validateDownloadURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return buserr.New("invalid_url", "invalid release asset URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" && allowHTTP && isLoopbackHostname(u.Hostname()) {
		return nil
	}
	return buserr.New("invalid_url", fmt.Sprintf("refusing non-HTTPS extension download URL scheme %q", u.Scheme))
}

func httpFetchBytes(ctx context.Context, client *http.Client, rawURL, accept, token string, allowHTTP bool, maxBytes int64) ([]byte, error) {
	if err := validateDownloadURL(rawURL, allowHTTP); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, buserr.Wrap("network", "construct request", err)
	}
	req.Header.Set("User-Agent", "agent-bus-extension-installer")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if token != "" {
		// Only send Bearer token to GitHub API hosts or configured loopback test server.
		if u, uErr := url.Parse(rawURL); uErr == nil {
			h := strings.ToLower(u.Hostname())
			if h == "api.github.com" || h == "github.com" || (allowHTTP && isLoopbackHostname(h)) {
				req.Header.Set("Authorization", "Bearer "+token)
			}
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, buserr.Wrap("network", secrets.ScrubText(err.Error()), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, buserr.New("not_found", fmt.Sprintf("release resource not found (HTTP 404): %s", secrets.ScrubText(rawURL)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, buserr.New("network", fmt.Sprintf("release download failed with HTTP %d", resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, buserr.Wrap("network", secrets.ScrubText(err.Error()), err)
	}
	if int64(len(data)) > maxBytes {
		return nil, buserr.New("bad_package", fmt.Sprintf("release asset exceeds %d byte limit", maxBytes))
	}
	return data, nil
}

// FetchGitHubReleasePackage downloads extension.json, checksums.txt, and the release tarball
// from GitHub Releases and verifies all SHA-256 digests fail-closed in constant time.
func FetchGitHubReleasePackage(ctx context.Context, opts FetchPackageOptions) (*FetchedPackage, error) {
	if !githubRepoRe.MatchString(opts.Repository) || strings.Contains(opts.Repository, "..") {
		return nil, buserr.New("usage", fmt.Sprintf("invalid repository %q", opts.Repository))
	}
	apiBase := strings.TrimSpace(opts.APIBaseURL)
	if apiBase == "" {
		apiBase = strings.TrimSpace(envGet(opts.Env, "AGENT_BUS_EXTENSION_API_BASE"))
	}
	if apiBase == "" {
		apiBase = DefaultGitHubAPIBase
	}
	apiBase = strings.TrimRight(apiBase, "/")
	allowHTTP := opts.AllowHTTP
	if !allowHTTP {
		if u, err := url.Parse(apiBase); err == nil && strings.EqualFold(u.Scheme, "http") && isLoopbackHostname(u.Hostname()) {
			allowHTTP = true
		}
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 45 * time.Second}
	}
	tok := githubAuthToken(opts.Env)

	var relURL string
	if opts.Tag != "" {
		relURL = fmt.Sprintf("%s/repos/%s/releases/tags/%s", apiBase, opts.Repository, url.PathEscape(opts.Tag))
	} else {
		relURL = fmt.Sprintf("%s/repos/%s/releases/latest", apiBase, opts.Repository)
	}
	relBytes, err := httpFetchBytes(ctx, client, relURL, "application/vnd.github+json", tok, allowHTTP, maxMetadataBytes)
	if err != nil {
		return nil, err
	}
	var rel ghReleaseResponse
	if err := json.Unmarshal(relBytes, &rel); err != nil {
		return nil, buserr.Wrap("bad_package", "parse GitHub release JSON", err)
	}
	assetURL := func(name string) (string, bool) {
		for _, a := range rel.Assets {
			if a.Name == name {
				if a.BrowserDownloadURL != "" {
					return a.BrowserDownloadURL, true
				}
				if a.URL != "" {
					return a.URL, true
				}
			}
		}
		return "", false
	}

	csURL, ok := assetURL("checksums.txt")
	if !ok {
		return nil, buserr.New("bad_package", fmt.Sprintf("release %s@%s is missing required asset checksums.txt", opts.Repository, rel.TagName))
	}
	manURL, ok := assetURL("extension.json")
	if !ok {
		return nil, buserr.New("bad_package", fmt.Sprintf("release %s@%s is missing required asset extension.json", opts.Repository, rel.TagName))
	}

	csBytes, err := httpFetchBytes(ctx, client, csURL, "application/octet-stream", tok, allowHTTP, maxMetadataBytes)
	if err != nil {
		return nil, err
	}
	checksums, err := ParseChecksums(csBytes)
	if err != nil {
		return nil, err
	}
	wantManSum, ok := checksums["extension.json"]
	if !ok {
		return nil, buserr.New("digest_mismatch", "checksums.txt does not list extension.json")
	}

	manBytes, err := httpFetchBytes(ctx, client, manURL, "application/octet-stream", tok, allowHTTP, maxMetadataBytes)
	if err != nil {
		return nil, err
	}
	if err := verifyBytesSHA256(manBytes, wantManSum, "extension.json"); err != nil {
		return nil, err
	}
	var manifest ExtensionManifest
	if err := json.Unmarshal(manBytes, &manifest); err != nil {
		return nil, buserr.Wrap("bad_package", "parse extension.json", err)
	}
	if err := ValidateExtensionManifest(&manifest); err != nil {
		return nil, err
	}
	if manifest.Repository != "" && !strings.EqualFold(manifest.Repository, opts.Repository) {
		return nil, buserr.New("bad_package", fmt.Sprintf("extension.json repository %q does not match requested %q", manifest.Repository, opts.Repository))
	}
	if manifest.Repository == "" {
		manifest.Repository = opts.Repository
	}
	resolvedTag := rel.TagName
	if resolvedTag == "" {
		resolvedTag = opts.Tag
	}
	if manifest.ReleaseTag != "" && resolvedTag != "" && manifest.ReleaseTag != resolvedTag {
		return nil, buserr.New("bad_package", fmt.Sprintf("extension.json release_tag %q does not match release %q", manifest.ReleaseTag, resolvedTag))
	}
	if manifest.ReleaseTag == "" {
		manifest.ReleaseTag = resolvedTag
	}

	wantTarSum, ok := checksums[manifest.Artifact.Filename]
	if !ok {
		return nil, buserr.New("digest_mismatch", fmt.Sprintf("checksums.txt does not list artifact %q", manifest.Artifact.Filename))
	}
	if subtle.ConstantTimeCompare([]byte(wantTarSum), []byte(manifest.Artifact.SHA256)) != 1 {
		return nil, buserr.New("digest_mismatch", fmt.Sprintf("checksums.txt digest for %q disagrees with extension.json artifact.sha256", manifest.Artifact.Filename))
	}
	tarURL, ok := assetURL(manifest.Artifact.Filename)
	if !ok {
		return nil, buserr.New("bad_package", fmt.Sprintf("release %s@%s is missing artifact %q", opts.Repository, resolvedTag, manifest.Artifact.Filename))
	}
	tarBytes, err := httpFetchBytes(ctx, client, tarURL, "application/octet-stream", tok, allowHTTP, maxTarballBytes)
	if err != nil {
		return nil, err
	}
	if err := verifyBytesSHA256(tarBytes, manifest.Artifact.SHA256, manifest.Artifact.Filename); err != nil {
		return nil, err
	}

	return &FetchedPackage{
		Manifest:    manifest,
		ManifestRaw: manBytes,
		Tarball:     tarBytes,
		Checksums:   checksums,
		ReleaseTag:  resolvedTag,
	}, nil
}

// PackageInstallDir returns the immutable version+digest directory for an unpacked extension package.
func PackageInstallDir(stateDir, name, version, tarballSHA256 string) string {
	short := tarballSHA256
	if len(short) > 12 {
		short = short[:12]
	}
	verSlug := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, version)
	if verSlug == "" {
		verSlug = "0.0.0"
	}
	return filepath.Join(stateDir, "extensions", "packages", name, verSlug+"-"+short)
}

// PackageDataDir returns the persistent writable data directory for an installed extension (`${EXTENSION_DATA_DIR}`).
func PackageDataDir(stateDir, name string) string {
	return filepath.Join(stateDir, "extensions", "data", name)
}

// PackageBlobKey returns the deterministic JetStream Object Store / local blob key for a verified release tarball.
func PackageBlobKey(name, version, tarballSHA256 string) string {
	short := tarballSHA256
	if len(short) > 12 {
		short = short[:12]
	}
	return fmt.Sprintf("%s-%s-%s.tar.gz", name, version, short)
}

// VerifyUnpackedPackage verifies entrypoint_sha256 and all files_sha256 entries inside extDir fail-closed.
func VerifyUnpackedPackage(extDir string, manifest *ExtensionManifest) error {
	if manifest == nil {
		return buserr.New("bad_package", "extension manifest is nil")
	}
	manCopy := cloneManifestForValidation(manifest)
	if err := ValidateExtensionManifest(&manCopy); err != nil {
		return err
	}
	epPath := filepath.Join(extDir, filepath.FromSlash(manCopy.Runtime.Entrypoint))
	if err := verifySubprocessSHA256(epPath, manCopy.Artifact.EntrypointSHA256); err != nil {
		return err
	}
	for rel, wantHex := range manCopy.Artifact.FilesSHA256 {
		fp := filepath.Join(extDir, filepath.FromSlash(rel))
		if err := verifySubprocessSHA256(fp, wantHex); err != nil {
			return buserr.New("digest_mismatch", fmt.Sprintf("package file %q failed sha256 verification: %s", rel, err.Error()))
		}
	}
	return nil
}

// ExtractAndVerifyPackage verifies tarball SHA-256, safely extracts regular files/dirs (blocking symlinks
// and traversal), verifies entrypoint + files_sha256, and atomically installs into destDir.
func ExtractAndVerifyPackage(tarGz []byte, manifest *ExtensionManifest, destDir string) error {
	if manifest == nil {
		return buserr.New("bad_package", "extension manifest is nil")
	}
	manCopy := cloneManifestForValidation(manifest)
	if err := ValidateExtensionManifest(&manCopy); err != nil {
		return err
	}
	if err := verifyBytesSHA256(tarGz, manCopy.Artifact.SHA256, manCopy.Artifact.Filename); err != nil {
		return err
	}
	parent := filepath.Dir(destDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return buserr.Wrap("io", "create extension package parent dir", err)
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpDir := filepath.Join(parent, ".tmp-"+filepath.Base(destDir)+"-"+hex.EncodeToString(rnd[:]))
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return buserr.Wrap("io", "create extension staging dir", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	gz, err := gzip.NewReader(bytes.NewReader(tarGz))
	if err != nil {
		return buserr.Wrap("bad_package", "open extension gzip stream", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	var totalBytes int64
	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return buserr.Wrap("bad_package", "read extension tar entry", err)
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		entries++
		if entries > maxTarEntries {
			return buserr.New("bad_package", fmt.Sprintf("extension tarball exceeds %d entries", maxTarEntries))
		}
		rawName := strings.TrimPrefix(hdr.Name, "./")
		if rawName == "" || rawName == "." {
			continue
		}
		rel, pErr := ValidateSafeRelPath(rawName)
		if pErr != nil {
			return pErr
		}
		targetPath := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if !strings.HasPrefix(targetPath, tmpDir+string(os.PathSeparator)) {
			return buserr.New("bad_package", fmt.Sprintf("archive entry %q escapes extraction root", hdr.Name))
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return buserr.Wrap("io", "create extracted directory", err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || totalBytes+hdr.Size > maxUncompressedBytes {
				return buserr.New("bad_package", "extension tarball exceeds uncompressed size limit")
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return buserr.Wrap("io", "create extracted file parent", err)
			}
			perm := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				perm = 0o755
			}
			f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return buserr.Wrap("io", "create extracted file", err)
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, maxUncompressedBytes-totalBytes+1))
			closeErr := f.Close()
			if copyErr != nil {
				return buserr.Wrap("bad_package", "extract file bytes", copyErr)
			}
			if closeErr != nil {
				return buserr.Wrap("io", "close extracted file", closeErr)
			}
			totalBytes += n
			if totalBytes > maxUncompressedBytes {
				return buserr.New("bad_package", "extension tarball exceeds uncompressed size limit")
			}
		default:
			return buserr.New("bad_package", fmt.Sprintf("disallowed tar entry type %q for %q (symlinks/hardlinks/devices are forbidden)", string(hdr.Typeflag), hdr.Name))
		}
	}

	if err := VerifyUnpackedPackage(tmpDir, manifest); err != nil {
		return err
	}

	if err := os.Rename(tmpDir, destDir); err == nil {
		cleanupTmp = false
		return nil
	}
	// If destDir already exists and is cryptographically valid (e.g. concurrent hydrator won), keep it intact!
	if VerifyUnpackedPackage(destDir, manifest) == nil {
		return nil
	}
	// Move stale/tampered destDir aside atomically before swapping tmpDir into place.
	var staleRnd [6]byte
	_, _ = rand.Read(staleRnd[:])
	staleDir := filepath.Join(parent, ".stale-"+filepath.Base(destDir)+"-"+hex.EncodeToString(staleRnd[:]))
	if rErr := os.Rename(destDir, staleDir); rErr == nil {
		defer func() { _ = os.RemoveAll(staleDir) }()
	}
	if err := os.Rename(tmpDir, destDir); err != nil {
		if VerifyUnpackedPackage(destDir, manifest) == nil {
			return nil
		}
		return buserr.Wrap("io", "install extracted extension package", err)
	}
	cleanupTmp = false
	return nil
}

func parseSemverTriple(raw string) ([3]int, bool) {
	m := semverExtractRe.FindStringSubmatch(raw)
	if len(m) != 4 {
		return [3]int{}, false
	}
	a, err1 := strconv.Atoi(m[1])
	b, err2 := strconv.Atoi(m[2])
	c, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return [3]int{}, false
	}
	return [3]int{a, b, c}, true
}

func compareSemverTriple(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

func runtimeCandidatePaths(command string, env map[string]string) ([]string, error) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return nil, buserr.New("bad_package", "runtime.command is empty")
	}
	if strings.ContainsAny(cmd, `/\`) {
		if st, err := os.Stat(cmd); err == nil && !st.IsDir() {
			return []string{cmd}, nil
		}
		return nil, buserr.New("runtime_missing", fmt.Sprintf("required extension runtime %q not found", cmd))
	}
	var dirs []string
	if env != nil {
		if envPath := strings.TrimSpace(env["PATH"]); envPath != "" {
			dirs = append(dirs, filepath.SplitList(envPath)...)
		}
	}
	if osPath := strings.TrimSpace(os.Getenv("PATH")); osPath != "" {
		dirs = append(dirs, filepath.SplitList(osPath)...)
	}
	home := strings.TrimSpace(envGet(env, "HOME"))
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin")
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".mise", "shims"),
			filepath.Join(home, ".asdf", "shims"),
		)
	}
	seen := map[string]struct{}{}
	var out []string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		cand := filepath.Clean(filepath.Join(dir, cmd))
		if _, dup := seen[cand]; dup {
			continue
		}
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			seen[cand] = struct{}{}
			out = append(out, cand)
		}
	}
	if len(out) == 0 {
		return nil, buserr.New("runtime_missing", fmt.Sprintf("required extension runtime %q not found on PATH", cmd))
	}
	return out, nil
}

// ResolveRuntimeCommand locates `command` via PATH, env["PATH"], or standard user/Homebrew bin directories
// so daemonized services under macOS launchd/GUI minimal PATH still resolve runtimes like `node` cleanly.
func ResolveRuntimeCommand(command string, env map[string]string) (string, error) {
	cands, err := runtimeCandidatePaths(command, env)
	if err != nil {
		return "", err
	}
	return cands[0], nil
}

// ResolveVerifiedRuntimeCommand locates the first executable candidate for `command` that actually runs
// under the safe subprocess child environment (skipping broken version-manager shims such as `mise`/`asdf`
// under isolated HOME or minimal launchd PATH) and satisfies `minVer` when specified.
func ResolveVerifiedRuntimeCommand(ctx context.Context, command, minVer string, env map[string]string) (string, error) {
	cands, err := runtimeCandidatePaths(command, env)
	if err != nil {
		return "", err
	}
	var want [3]int
	checkMin := strings.TrimSpace(minVer) != ""
	if checkMin {
		var ok bool
		want, ok = parseSemverTriple(minVer)
		if !ok {
			return "", buserr.New("bad_package", fmt.Sprintf("invalid runtime.min_version %q", minVer))
		}
	}
	childEnv := buildSafeChildEnv(env, nil)
	var lastErr error
	for _, cand := range cands {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		c := exec.CommandContext(probeCtx, cand, "--version")
		c.Env = childEnv
		out, pErr := c.CombinedOutput()
		if pErr != nil {
			c2 := exec.CommandContext(probeCtx, cand, "-v")
			c2.Env = childEnv
			out, pErr = c2.CombinedOutput()
		}
		cancel()
		if pErr != nil {
			lastErr = buserr.New("runtime_incompatible", fmt.Sprintf("unable to determine version of runtime %q", command))
			continue
		}
		if !checkMin {
			return cand, nil
		}
		got, ok := parseSemverTriple(string(out))
		if !ok {
			lastErr = buserr.New("runtime_incompatible", fmt.Sprintf("could not parse version from %q output %q", command, strings.TrimSpace(string(out))))
			continue
		}
		if compareSemverTriple(got, want) < 0 {
			lastErr = buserr.New("runtime_incompatible", fmt.Sprintf("runtime %q version %d.%d.%d is older than required min_version %s", command, got[0], got[1], got[2], minVer))
			continue
		}
		return cand, nil
	}
	if !checkMin {
		return cands[0], nil
	}
	return "", lastErr
}

// VerifyRuntimeMinVersion validates that `command` is available and satisfies `minVer` (if set).
func VerifyRuntimeMinVersion(ctx context.Context, command, minVer string, env ...map[string]string) error {
	var envMap map[string]string
	if len(env) > 0 {
		envMap = env[0]
	}
	_, err := ResolveVerifiedRuntimeCommand(ctx, command, minVer, envMap)
	return err
}

// BuildSubprocessOptionsFromRecord translates an installed package record + unpacked extDir into
// SubprocessOptions with literal placeholder expansion and fail-closed SHA-256 pinning.
func BuildSubprocessOptionsFromRecord(rec *InstalledExtensionRecord, stateDir string, env map[string]string) (SubprocessOptions, error) {
	if err := validateInstalledRecord(rec); err != nil {
		return SubprocessOptions{}, err
	}
	extDir := PackageInstallDir(stateDir, rec.Name, rec.Version, rec.TarballSHA256)
	if err := ensurePathWithinDir(filepath.Join(stateDir, "extensions", "packages"), extDir); err != nil {
		return SubprocessOptions{}, err
	}
	dataDir := PackageDataDir(stateDir, rec.Name)
	if err := ensurePathWithinDir(filepath.Join(stateDir, "extensions", "data"), dataDir); err != nil {
		return SubprocessOptions{}, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return SubprocessOptions{}, buserr.Wrap("io", "create extension data dir", err)
	}
	entryAbs := filepath.Join(extDir, filepath.FromSlash(rec.Manifest.Runtime.Entrypoint))
	expand := func(s string) string {
		s = strings.ReplaceAll(s, "${EXTENSION_ENTRYPOINT}", entryAbs)
		s = strings.ReplaceAll(s, "${EXTENSION_DATA_DIR}", dataDir)
		s = strings.ReplaceAll(s, "${EXTENSION_DIR}", extDir)
		return s
	}

	cmdStr := expand(rec.Manifest.Runtime.Command)
	if resolved, rErr := ResolveVerifiedRuntimeCommand(context.Background(), cmdStr, rec.Manifest.Runtime.MinVersion, env); rErr == nil && resolved != "" {
		cmdStr = resolved
	} else if resolved, rErr := ResolveRuntimeCommand(cmdStr, env); rErr == nil && resolved != "" {
		cmdStr = resolved
	}
	hasExplicitEntrypoint := false
	expandedArgs := make([]string, 0, len(rec.Manifest.Runtime.Args)+1)
	for _, a := range rec.Manifest.Runtime.Args {
		if strings.Contains(a, "${EXTENSION_ENTRYPOINT}") {
			hasExplicitEntrypoint = true
		}
		expandedArgs = append(expandedArgs, expand(a))
	}
	baseCmd := strings.TrimSuffix(strings.ToLower(filepath.Base(cmdStr)), ".exe")
	if _, isInterp := interpretersSet[baseCmd]; isInterp && !hasExplicitEntrypoint {
		expandedArgs = append([]string{entryAbs}, expandedArgs...)
	}

	mode := rec.Mode
	if mode == "" {
		mode = rec.Manifest.DefaultMode
	}
	rooms := rec.Rooms
	if rooms == nil {
		rooms = slices.Clone(rec.Manifest.DefaultFilters.Rooms)
	}
	markersList := rec.Markers
	if markersList == nil {
		markersList = slices.Clone(rec.Manifest.DefaultFilters.Markers)
	}
	envVars := rec.EnvVars
	if envVars == nil {
		envVars = slices.Clone(rec.Manifest.EnvVars)
	}
	caps := rec.Manifest.Capabilities
	enabled := rec.Enabled

	return SubprocessOptions{
		Name:         rec.Name,
		Mode:         mode,
		Projection:   rec.Manifest.Projection,
		Command:      cmdStr,
		Args:         expandedArgs,
		Cwd:          extDir,
		SHA256:       rec.EntrypointSHA256,
		SHA256File:   entryAbs,
		EnvVars:      envVars,
		Env:          env,
		Capabilities: &caps,
		Rooms:        rooms,
		Markers:      markersList,
		Enabled:      &enabled,
	}, nil
}
