package updater

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/version"
)

type adeCheckStep struct {
	path        string
	status      int
	body        string
	ifNoneMatch string
	etag        string
	failure     error
}

type adeCheckTransport struct {
	t     *testing.T
	steps []adeCheckStep
}

// Handle every request in memory, including manifest URLs supplied by the release.
func (tr *adeCheckTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.t.Helper()
	if len(tr.steps) == 0 {
		tr.t.Fatalf("unexpected release request: %s", req.URL.Path)
	}
	next := tr.steps[0]
	tr.steps = tr.steps[1:]
	if req.Method != http.MethodGet || req.URL.Path != next.path || req.Header.Get("If-None-Match") != next.ifNoneMatch {
		tr.t.Fatalf("unexpected request: %s %s with validator %q", req.Method, req.URL.Path, req.Header.Get("If-None-Match"))
	}
	if req.Header.Get("Accept") != "application/vnd.github+json" || req.UserAgent() != "agent-bus/"+version.Version {
		tr.t.Fatal("missing release metadata headers")
	}
	if next.failure != nil {
		return nil, next.failure
	}
	recorder := httptest.NewRecorder()
	if next.etag != "" {
		recorder.Header().Set("ETag", next.etag)
	}
	recorder.WriteHeader(next.status)
	_, _ = recorder.WriteString(next.body)
	return recorder.Result(), nil
}

const adeLatestPath = "/repos/Helms-AI/agent-bus/releases/latest"

func adeCheckOptions(t *testing.T, steps ...adeCheckStep) (Options, string) {
	t.Helper()
	home := t.TempDir()
	transport := &adeCheckTransport{t: t, steps: steps}
	t.Cleanup(func() {
		if len(transport.steps) > 0 {
			t.Errorf("expected %d more release requests", len(transport.steps))
		}
	})
	opts := Options{
		CWD:        home,
		Env:        map[string]string{"HOME": home, "AGENT_BUS_CONFIG": filepath.Join(home, "config.json"), "AGENT_BUS_NO_UPDATE": "1"},
		APIBaseURL: "https://updates.invalid/", HTTPClient: &http.Client{Transport: transport},
		Now: func() time.Time { return time.Date(2026, 3, 10, 10, 20, 30, 0, time.UTC) },
	}
	return opts, filepath.Join(home, "update-state.json")
}

func TestADECheckConfig(t *testing.T) {
	t.Setenv("CI", " true ")
	if !IsAutoDisabled(nil) || !IsAutoDisabled(map[string]string{"CI": "FALSE", "BUILDKITE": "0", "container": "demo"}) {
		t.Fatal("environment flags did not disable automatic updates")
	}
	cfg := &config.Config{Raw: config.BuiltinDefaults()}
	cfg.Raw["root"] = t.TempDir()
	opts := Options{Config: cfg}
	resolved, _, stage, err := resolveConfigAndPaths(&opts)
	if err != nil || resolved != cfg || stage != filepath.Join(cfg.Root(), "updates") || opts.Env == nil || opts.Now == nil ||
		opts.HealthTimeout != defaultHealthGrace || opts.APIBaseURL != defaultAPIBase || opts.GOOS != runtime.GOOS || opts.GOARCH != runtime.GOARCH || opts.HTTPClient == nil {
		t.Fatalf("injected configuration lost host defaults: %v", err)
	}
	opts, path := adeCheckOptions(t)
	opts.Profile = "unconfigured"
	if result, err := Check(t.Context(), opts); result != nil || !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unknown update profile: %+v %v", result, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid configuration published update state")
	}
}

func TestADECheckReleaseOrdering(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{" v1.2.3 ", "1.2.3", 0}, {"1.4.9", "1.5.0", -1}, {"1.2.10", "1.2.9", 1},
		{"2.0.0", "2.0.0-rc.1", 1}, {"2.0.0-beta", "2.0.0", -1}, {"2.0.0-beta", "2.0.0-rc", -1},
	} {
		if got, err := compareSemver(tc.a, tc.b); err != nil || got != tc.want {
			t.Fatalf("%s vs %s: %d %v", tc.a, tc.b, got, err)
		}
	}
	for _, invalid := range []string{"1.2", "1.x.3", "1.2.3.4", "v2.0." + strings.Repeat("9", 30)} {
		for _, pair := range [][2]string{{invalid, "1.0.0"}, {"1.0.0", invalid}} {
			if _, err := compareSemver(pair[0], pair[1]); !buserr.HasCode(err, "update_version") {
				t.Fatalf("invalid release %q: %v", invalid, err)
			}
		}
	}
}

func TestADECheckAtomicState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache", "update-state.json")
	state := loadStateFile(path)
	state["latest_version"] = "3.1.1"
	if err := saveStateFile(path, state); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil || !strings.HasSuffix(string(original), "\n") {
		t.Fatalf("initial update state: %v", err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("expected owner-only state file")
	}
	if err := saveStateFile(filepath.Join(path, "nested"), state); err == nil {
		t.Fatal("saved state below a regular file")
	}
	state["invalid"] = json.RawMessage(`{"incomplete":`)
	if err := saveStateFile(path, state); err == nil {
		t.Fatal("invalid metadata replaced cached state")
	}
	delete(state, "invalid")
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.Mkdir(tmp, 0700); err != nil {
		t.Fatal(err)
	}
	state["latest_version"] = "3.2.0"
	if err := saveStateFile(path, state); err == nil {
		t.Fatal("unexpected success writing a directory")
	}
	if current, err := os.ReadFile(path); err != nil || string(current) != string(original) {
		t.Fatal("failed save changed previous update state")
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if err := saveStateFile(path, state); err != nil || loadStateFile(path)["latest_version"] != "3.2.0" {
		t.Fatalf("save could not resume: %v", err)
	}
	blocked := filepath.Join(filepath.Dir(path), "blocked")
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveStateFile(blocked, state); err == nil {
		t.Fatal("overwrote directory with update state")
	}
	if _, err := os.Stat(fmt.Sprintf("%s.tmp.%d", blocked, os.Getpid())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed rename left temporary state")
	}
}

func TestADECheckChecksums(t *testing.T) {
	digest := strings.Repeat("A0", 32)
	sums, err := parseChecksums([]byte("# release files\r\n\nignored\n" + digest + "  *agent-bus.zip\n"))
	if err != nil || len(sums) != 1 || sums["agent-bus.zip"] != strings.ToLower(digest) {
		t.Fatalf("checksum normalization: %v %v", sums, err)
	}
	if partial, err := parseChecksums([]byte(digest + "  valid.zip\ntruncated  other.zip\n")); !buserr.HasCode(err, "update_checksum") || partial != nil {
		t.Fatalf("expected all-or-nothing checksum parsing: %v %v", partial, err)
	}
}

func TestADECheckNetworkRecovery(t *testing.T) {
	offline := errors.New("offline fixture")
	opts, path := adeCheckOptions(t,
		adeCheckStep{path: adeLatestPath, failure: offline},
		adeCheckStep{path: adeLatestPath, status: http.StatusServiceUnavailable},
		adeCheckStep{path: adeLatestPath, status: http.StatusOK, body: `{"tag_name":"v0.1.0","assets":[]}`},
	)
	if body, _, status, err := fetchBytes(t.Context(), opts.HTTPClient, ":bad-url", "", metadataTimeout); err == nil || status != 0 || body != nil {
		t.Fatalf("invalid release URL: %d %v", status, err)
	}
	for i := 0; i < 2; i++ {
		result, err := Check(t.Context(), opts)
		if result != nil || !buserr.HasCode(err, "network") || i == 0 && !errors.Is(err, offline) || i == 1 && !strings.Contains(err.Error(), "503") {
			t.Fatalf("release lookup %d: %+v %v", i, result, err)
		}
		saved := loadStateFile(path)
		if saved["last_error"] != err.Error() || saved["last_checked_at"] != opts.Now().Format(time.RFC3339Nano) {
			t.Fatalf("lost failed check: %v", saved)
		}
	}
	result, err := Check(t.Context(), opts)
	if err != nil || !result.AutoDisabled || result.LatestVersion != "0.1.0" || result.UpdateAvailable || result.Applied || result.ETag != "" {
		t.Fatalf("older release after reconnect: %+v %v", result, err)
	}
	saved := loadStateFile(path)
	if saved["last_error"] != nil || saved["latest_version"] != result.LatestVersion || saved["update_available"] != false || saved["etag"] != nil {
		t.Fatalf("recovery did not replace error metadata: %v", saved)
	}
}

func TestADECheckETagCache(t *testing.T) {
	const validator = `"release"`
	for _, latest := range []string{"", "99.0.0", "unknown"} {
		opts, path := adeCheckOptions(t, adeCheckStep{path: adeLatestPath, status: http.StatusNotModified, ifNoneMatch: validator})
		opts.Force = true
		cache := loadStateFile(path)
		cache["etag"] = validator
		staged := filepath.Join(opts.CWD, "pending")
		cache["staged_path"] = staged
		cache["staged_version"] = "9.1.0"
		if latest != "" {
			cache["latest_version"] = latest
		}
		if err := saveStateFile(path, cache); err != nil {
			t.Fatal(err)
		}
		result, err := Check(t.Context(), opts)
		if err != nil || !result.NotModified || result.ETag != validator || result.UpdateAvailable != (latest == "99.0.0") || result.LatestVersion != latest || result.StagedPath != staged || result.StagedVersion != "9.1.0" {
			t.Fatalf("revalidated cache for %q: %+v %v", latest, result, err)
		}
		saved := loadStateFile(path)
		if saved["last_checked_at"] != opts.Now().Format(time.RFC3339Nano) || saved["etag"] != validator || saved["staged_path"] != staged {
			t.Fatal("revalidation discarded staged state or failed to record check time")
		}
	}
}

func TestADECheckReleaseMetadata(t *testing.T) {
	for _, body := range []string{`{"tag_name":`, `{"assets":[]}`, `{"tag_name":"v"}`} {
		opts, path := adeCheckOptions(t, adeCheckStep{path: adeLatestPath, status: http.StatusOK, body: body})
		if got, err := Check(t.Context(), opts); got != nil || !buserr.HasCode(err, "bad_response") {
			t.Fatalf("invalid release metadata: %+v %v", got, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published invalid release metadata")
		}
	}

	const release = `{"tag_name":"v9.0.0","assets":[{"name":"release-manifest.json","browser_download_url":"https://updates.invalid/manifest"}]}`
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"informational only", http.StatusEarlyHints, "", "9.0.0"},
		{"unavailable", http.StatusNotFound, "", "9.0.0"},
		{"incomplete", http.StatusOK, `{"version":`, "9.0.0"},
		{"missing version", http.StatusOK, `{"channel":"stable"}`, "9.0.0"},
		{"manifest version", http.StatusOK, `{"version":"v9.2.1","channel":"stable"}`, "9.2.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, path := adeCheckOptions(t,
				adeCheckStep{path: adeLatestPath, status: http.StatusOK, body: release, etag: `"release"`},
				adeCheckStep{path: "/manifest", status: tc.status, body: tc.body},
			)
			if err := os.WriteFile(opts.Env["AGENT_BUS_CONFIG"], []byte(`{"update":{"policy":"notify"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			result, err := Check(t.Context(), opts)
			if err != nil || result.Policy != "notify" || result.LatestVersion != tc.want || !result.UpdateAvailable || result.Applied || (result.Manifest != nil) != (tc.want == "9.2.1") {
				t.Fatalf("manifest selection: %+v %v", result, err)
			}
			if saved := loadStateFile(path); saved["latest_version"] != tc.want || saved["etag"] != `"release"` {
				t.Fatalf("wrong cached release: %v", saved)
			}
		})
	}
}
