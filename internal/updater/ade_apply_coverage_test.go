package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

const (
	adeApplyBase      = "https://releases.invalid"
	adeApplyVersion   = "9.8.1"
	adeApplyArchive   = "agent-bus_9.8.1_linux_amd64.tar.gz"
	adeApplyManifest  = "release-manifest.json"
	adeApplyChecksums = "checksums.txt"
	adeApplySignature = "checksums.txt.sig"
)

// This transport serves only the synthetic release in memory. No default
// transport is consulted, even when a release artifact is unavailable.
type adeApplyRelease struct {
	t           *testing.T
	files       map[string][]byte
	requests    []string
	unavailable string
	opts        Options
	original    []byte
	signingKey  ed25519.PrivateKey
}

func (r *adeApplyRelease) RoundTrip(req *http.Request) (*http.Response, error) {
	name := path.Base(req.URL.Path)
	r.requests = append(r.requests, name)
	data, ok := r.files[name]
	if !ok || req.URL.Host != "releases.invalid" || req.Method != http.MethodGet {
		return nil, fmt.Errorf("unexpected release request %s", req.URL.Path)
	}
	status := http.StatusOK
	if name == r.unavailable {
		status = http.StatusServiceUnavailable
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), Request: req}, nil
}

func (r *adeApplyRelease) sign(text string) {
	r.files[adeApplyChecksums] = []byte(text)
	r.files[adeApplySignature] = ed25519.Sign(r.signingKey, []byte(text))
}

func (r *adeApplyRelease) publish(t *testing.T, names ...string) {
	t.Helper()
	meta := githubRelease{TagName: "v" + adeApplyVersion}
	for _, name := range names {
		meta.Assets = append(meta.Assets, githubAsset{Name: name, BrowserDownloadURL: adeApplyBase + "/assets/" + name})
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	r.files["latest"] = raw
}

func adeApplyRead(t *testing.T, filename string) []byte {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func adeApplyFixture(t *testing.T) *adeApplyRelease {
	t.Helper()
	work, target, env := setupUpdaterTestEnv(t, adeApplyVersion)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := &adeApplyRelease{t: t,
		files: map[string][]byte{
			adeApplyManifest: []byte(`{"version":"v9.8.1"}`),
			adeApplyArchive:  buildFakeBinaryTarGz(t, adeApplyVersion, "linux", true),
		},
		original: adeApplyRead(t, target), signingKey: key,
	}
	r.opts = Options{CWD: work, TargetBinary: target, Env: env, Force: true, GOOS: "linux", GOARCH: "amd64",
		VerifyKeys: []ed25519.PublicKey{pub}, APIBaseURL: adeApplyBase, HTTPClient: &http.Client{Transport: r}}
	r.publish(r.t, adeApplyChecksums, adeApplySignature, adeApplyManifest, adeApplyArchive)
	r.sign(r.checksum(adeApplyManifest) + r.checksum(adeApplyArchive))
	return r
}

func (r *adeApplyRelease) checksum(name string) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256(r.files[name]), name)
}

func (r *adeApplyRelease) unchanged(t *testing.T) {
	t.Helper()
	if !bytes.Equal(adeApplyRead(t, r.opts.TargetBinary), r.original) {
		t.Fatal("original installation changed")
	}
}

type adeApplyState struct {
	Error    string `json:"last_error"`
	Rollback string `json:"rollback_from"`
	Staged   string `json:"staged_version"`
	Path     string `json:"staged_path"`
	Version  string `json:"version"`
}

func (r *adeApplyRelease) state(t *testing.T) adeApplyState {
	t.Helper()
	_, file, _, err := resolveConfigAndPaths(&r.opts)
	if err != nil {
		t.Fatal(err)
	}
	var st adeApplyState
	if err := json.Unmarshal(adeApplyRead(t, file), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestADEApplyReleaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name, code, lastRequest string
		prepare                 func(*adeApplyRelease)
	}{
		{"invalid profile", "bad_config", "", func(r *adeApplyRelease) { r.opts.Profile = "not a profile" }},
		{"CI guard", "update_disabled", "", func(r *adeApplyRelease) { r.opts.Force = false; r.opts.Env["CI"] = "true" }},
		{"release unavailable", "network", "latest", func(r *adeApplyRelease) { r.unavailable = "latest" }},
		{"invalid release", "bad_response", "latest", func(r *adeApplyRelease) { r.files["latest"] = []byte("{") }},
		{"missing tag", "bad_response", "latest", func(r *adeApplyRelease) { r.files["latest"] = []byte(`{"tag_name":"v"}`) }},
		{"missing checksums", "update_signature", "latest", func(r *adeApplyRelease) { r.publish(r.t, adeApplySignature) }},
		{"missing signature", "update_signature", "latest", func(r *adeApplyRelease) { r.publish(r.t, adeApplyChecksums) }},
		{"checksums unavailable", "network", adeApplyChecksums, func(r *adeApplyRelease) { r.unavailable = adeApplyChecksums }},
		{"signature unavailable", "network", adeApplySignature, func(r *adeApplyRelease) { r.unavailable = adeApplySignature }},
		{"malformed checksums", "update_checksum", adeApplySignature, func(r *adeApplyRelease) { r.sign("short  archive\n") }},
		{"manifest unavailable", "network", adeApplyManifest, func(r *adeApplyRelease) { r.unavailable = adeApplyManifest }},
		{"manifest digest mismatch", "update_checksum", adeApplyManifest, func(r *adeApplyRelease) { r.files[adeApplyManifest] = []byte("{}") }},
		{"malformed signed manifest", "bad_response", adeApplyManifest, func(r *adeApplyRelease) {
			r.files[adeApplyManifest] = []byte("{")
			r.sign(r.checksum(adeApplyManifest))
		}},
		{"no compatible asset", "not_found", adeApplyManifest, func(r *adeApplyRelease) { r.opts.GOARCH = "arm64" }},
		{"unlisted archive", "update_checksum", adeApplyManifest, func(r *adeApplyRelease) { r.sign(r.checksum(adeApplyManifest)) }},
		{"archive unavailable", "network", adeApplyArchive, func(r *adeApplyRelease) { r.unavailable = adeApplyArchive }},
		{"broken archive", "update_archive", adeApplyArchive, func(r *adeApplyRelease) {
			r.files[adeApplyArchive] = []byte("not gzip")
			r.sign(r.checksum(adeApplyArchive))
		}},
		{"preflight version mismatch", "update_preflight", adeApplyArchive, func(r *adeApplyRelease) {
			r.files[adeApplyArchive] = buildFakeBinaryTarGz(r.t, "9.8.0", "linux", true)
			r.sign(r.checksum(adeApplyArchive))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := adeApplyFixture(t)
			tc.prepare(r)
			r.opts.DrainFn = func(context.Context) error { t.Fatal("drain called before verification"); return nil }
			res, err := Apply(t.Context(), r.opts)
			if res != nil || !buserr.HasCode(err, tc.code) {
				t.Fatalf("wanted %s: %+v %v", tc.code, res, err)
			}
			last := ""
			if n := len(r.requests); n != 0 {
				last = r.requests[n-1]
			}
			if last != tc.lastRequest {
				t.Fatalf("expected final request %q, got %v", tc.lastRequest, r.requests)
			}
			r.unchanged(t)
			if tc.code == "update_preflight" && r.state(t).Error != err.Error() {
				t.Fatal("preflight failure was not recorded")
			}
		})
	}
}

func TestADEApplyWindowsFallbackStage(t *testing.T) {
	r := adeApplyFixture(t)
	r.opts.GOOS = "windows"
	r.opts.StageOnly = true
	// Use an offline shell fixture with the expected Windows asset name to
	// test platform selection independently of a real Windows installation.
	const binary = "agent-bus_windows_amd64.exe"
	r.files[binary] = []byte("#!/bin/sh\necho '{\"version\":\"9.8.1\"}'\n")
	r.publish(t, adeApplyChecksums, adeApplySignature, binary)
	r.sign(r.checksum(binary))
	res, err := Apply(t.Context(), r.opts)
	want := filepath.Join(r.opts.Env["AGENT_BUS_ROOT"], "updates", "staged", adeApplyVersion, "agent-bus.exe")
	if err != nil || res == nil || res.StagedPath != want || res.StagedVersion != adeApplyVersion || res.Manifest != nil || res.Applied || res.ETag != "" {
		t.Fatalf("unexpected staged release: %+v %v", res, err)
	}
	if !bytes.Equal(adeApplyRead(t, want), r.files[binary]) {
		t.Fatal("wrong fallback binary staged")
	}
	if st := r.state(t); st.Staged != adeApplyVersion || st.Path != want {
		t.Fatalf("incomplete staging record: %+v", st)
	}
	r.unchanged(t)
}

func TestADEApplyFirstInstall(t *testing.T) {
	r := adeApplyFixture(t)
	r.opts.TargetBinary = filepath.Join(r.opts.CWD, "new-install")
	// A manifest without a version leaves the release tag authoritative.
	r.files[adeApplyManifest] = []byte(`{"channel":"stable"}`)
	r.sign(r.checksum(adeApplyManifest) + r.checksum(adeApplyArchive))
	res, err := Apply(t.Context(), r.opts)
	if err != nil || res == nil || !res.Applied || res.RolledBack || res.CurrentVersion != adeApplyVersion || res.Manifest == nil || res.Manifest.Channel != "stable" {
		t.Fatalf("new install: %+v %v", res, err)
	}
	if !bytes.Equal(adeApplyRead(t, r.opts.TargetBinary), adeApplyRead(t, res.StagedPath)) {
		t.Fatal("active and staged files differ")
	}
	if st := r.state(t); st.Version != adeApplyVersion || st.Staged != "" || st.Error != "" {
		t.Fatalf("unexpected installed state: %+v", st)
	}
}

func TestADEApplyLifecycleFailures(t *testing.T) {
	fault := errors.New("fixture unavailable")
	t.Run("failed drain", func(t *testing.T) {
		r := adeApplyFixture(t)
		r.opts.DrainFn = func(context.Context) error { return fault }
		r.opts.RestartFn = func(context.Context) error { t.Fatal("restart after failed drain"); return nil }
		res, err := Apply(t.Context(), r.opts)
		if res != nil || !buserr.HasCode(err, "update_drain") || !errors.Is(err, fault) {
			t.Fatalf("drain result: %+v %v", res, err)
		}
		r.unchanged(t)
	})
	t.Run("swap failure", func(t *testing.T) {
		r := adeApplyFixture(t)
		// A nonempty backup directory keeps the first rename from succeeding.
		backup := r.opts.TargetBinary + ".old"
		if err := os.Mkdir(backup, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(backup, "marker"), []byte("occupied"), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := Apply(t.Context(), r.opts)
		if res != nil || !buserr.HasCode(err, "update_swap") {
			t.Fatalf("swap result: %+v %v", res, err)
		}
		r.unchanged(t)
	})
	t.Run("failed restart", func(t *testing.T) {
		r := adeApplyFixture(t)
		starts := 0
		r.opts.RestartFn = func(context.Context) error {
			starts++
			if starts == 1 {
				if !strings.Contains(string(adeApplyRead(t, r.opts.TargetBinary)), adeApplyVersion) {
					t.Fatal("new version missing at first restart")
				}
				return fault
			}
			r.unchanged(t)
			return nil
		}
		r.opts.HealthCheckFn = func(context.Context) error { t.Fatal("health check after failed restart"); return nil }
		res, err := Apply(t.Context(), r.opts)
		if !buserr.HasCode(err, "update_rollback") || !errors.Is(err, fault) || res == nil || !res.RolledBack || res.Applied || starts != 2 {
			t.Fatalf("restart result: %+v %v, starts %d", res, err, starts)
		}
		if st := r.state(t); st.Rollback != adeApplyVersion || st.Error != fault.Error() {
			t.Fatalf("missing rollback evidence: %+v", st)
		}
		r.unchanged(t)
	})
	t.Run("failed health without restart hook", func(t *testing.T) {
		r := adeApplyFixture(t)
		r.opts.HealthCheckFn = func(context.Context) error { return fault }
		res, err := Apply(t.Context(), r.opts)
		if !buserr.HasCode(err, "update_rollback") || !errors.Is(err, fault) || res == nil || !res.RolledBack || res.Applied {
			t.Fatalf("health result: %+v %v", res, err)
		}
		r.unchanged(t)
	})
}
