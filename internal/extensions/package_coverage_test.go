package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func requirePackageCode(t *testing.T, err error, code string) {
	t.Helper()
	if !buserr.HasCode(err, code) {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestPackageCoverageRegistryRecovery(t *testing.T) {
	ctx := t.Context()
	rec, archive := packageStoreFixture(t, "archive", "1.0.0", "// archive")
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}

	// The same incomplete registry entries can survive a failed import on either backend.
	check := func(t *testing.T, store transactionalPackageStore, insert func(string, []byte) error) {
		t.Helper()
		_, err := store.SetEnabled(ctx, "absent", true)
		requirePackageCode(t, err, "not_found")
		if err := store.PutPackage(ctx, rec, archive); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteBlob(ctx, " "); err != nil {
			t.Fatal(err)
		}
		requirePackageCode(t, store.DeleteBlob(ctx, "invalid/key"), "bad_package")
		_, err = store.GetBlob(ctx, "invalid/key")
		requirePackageCode(t, err, "bad_package")
		_, err = store.SetEnabled(ctx, "invalid name", true)
		requirePackageCode(t, err, "not_found")
		_, err = store.SetEnabled(ctx, "absent", false)
		requirePackageCode(t, err, "not_found")
		_, err = store.UpdateRecord(ctx, nil)
		requirePackageCode(t, err, "bad_package")
		requirePackageCode(t, store.PutPackage(ctx, nil, nil), "bad_package")

		for key, data := range map[string][]byte{"unfinished": []byte("{"), "empty": []byte("{}"), "misnamed": raw, "unrelated.meta": raw} {
			if err := insert(key, data); err != nil {
				t.Fatal(err)
			}
			if key == "unrelated.meta" {
				continue
			}
			_, err := store.GetRecord(ctx, key)
			requirePackageCode(t, err, "bad_package")
			_, err = store.SetEnabled(ctx, key, true)
			requirePackageCode(t, err, "bad_package")
			requirePackageCode(t, store.DeletePackage(ctx, key), "bad_package")
		}
		records, err := store.ListRecords(ctx)
		if err != nil || len(records) != 1 || records[0].Name != rec.Name {
			t.Fatalf("expected only valid package: %v, %v", records, err)
		}
		for _, edit := range []func(*InstalledExtensionRecord){
			func(r *InstalledExtensionRecord) { r.Version = "" },
			func(r *InstalledExtensionRecord) { r.Name = "renamed"; r.Manifest.Name = r.Name },
		} {
			_, err := store.MutateRecord(ctx, rec.Name, func(r *InstalledExtensionRecord) error { edit(r); return nil })
			requirePackageCode(t, err, "bad_package")
		}
		current, err := store.GetRecord(ctx, rec.Name)
		if err != nil || current == nil || current.Version != rec.Version {
			t.Fatalf("failed edit affected record: %+v %v", current, err)
		}
		current.Rooms = []string{"build"}
		updated, err := store.UpdateRecord(ctx, current)
		if err != nil || updated.UpdatedAt == "" {
			t.Fatalf("update: %+v, %v", updated, err)
		}
		roundTrip, err := store.GetRecord(ctx, rec.Name)
		if err != nil || !slices.Equal(roundTrip.Rooms, current.Rooms) {
			t.Fatalf("lost update: %+v, %v", roundTrip, err)
		}
	}
	t.Run("filesystem", func(t *testing.T) {
		store := NewFilePackageStore(t.TempDir())
		check(t, store, func(key string, data []byte) error {
			return os.WriteFile(filepath.Join(store.regDir(), key+".json"), data, 0600)
		})
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("JetStream", func(t *testing.T) {
		server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		go server.Start()
		t.Cleanup(server.Shutdown)
		if !server.ReadyForConnections(10 * time.Second) {
			t.Fatal("broker not ready")
		}
		cfg := natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "package-recovery"}
		owner, err := NewNatsPackageStore(ctx, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = owner.Close() })
		shared, err := NewNatsPackageStoreWithClient(owner.js, cfg.Namespace)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := shared.GetBlob(ctx, rec.BlobKey); err == nil {
			t.Fatal("read archive before bucket exists")
		}
		_, err = shared.GetRecord(ctx, "not a key")
		requirePackageCode(t, err, "not_found")
		check(t, shared, func(key string, data []byte) error {
			kv, err := owner.js.KV(shared.registryBucket, false)
			if err != nil {
				return err
			}
			_, err = kv.Put(key, data)
			return err
		})
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = shared.SetEnabled(canceled, rec.Name, false)
		requirePackageCode(t, err, "aborted")

		// Repeated competing writes should exhaust retries without overwriting the other client's change.
		attempts := 0
		shared.testBeforeCASUpdate = func() {
			attempts++
			competing := *rec
			competing.Rooms = []string{"release"}
			if _, err := owner.UpdateRecord(ctx, &competing); err != nil {
				t.Fatal(err)
			}
		}
		_, err = shared.SetEnabled(ctx, rec.Name, false)
		requirePackageCode(t, err, "conflict")
		if attempts != maxRecordCASAttempts {
			t.Fatalf("unexpected attempts: %d", attempts)
		}
		if err := shared.Close(); err != nil {
			t.Fatal(err)
		}
		current, err := owner.GetRecord(ctx, rec.Name)
		if err != nil || current == nil || !current.Enabled || !slices.Equal(current.Rooms, []string{"release"}) {
			t.Fatalf("owner lost competing edit: %+v %v", current, err)
		}
		// Losing the pooled connection must not turn read failures into an empty registry.
		owner.js.Close()
		_, err = owner.GetRecord(ctx, rec.Name)
		requirePackageCode(t, err, "network")
		_, err = owner.ListRecords(ctx)
		requirePackageCode(t, err, "network")
		_, err = owner.UpdateRecord(ctx, current)
		requirePackageCode(t, err, "network")
		_, err = owner.SetEnabled(ctx, rec.Name, false)
		requirePackageCode(t, err, "network")
		requirePackageCode(t, owner.DeleteBlob(ctx, rec.BlobKey), "network")
		requirePackageCode(t, owner.PutPackage(ctx, rec, archive), "network")
	})
}

// A store that implements just the public port exercises the fallback for plugins without CAS.
type packageCoverageBasicStore struct{ PackageStore }

func TestPackageCoverageConfigureAndUninstall(t *testing.T) {
	ctx := t.Context()
	for _, purge := range []bool{false, true} {
		name := "preserve"
		if purge {
			name = "purge"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewFilePackageStore(dir)
			pm := PackageManager{StateDir: dir, Store: packageCoverageBasicStore{store}}
			rec, archive := packageStoreFixture(t, "feed", "1.2.3", "// feed")
			rec.Manifest.Capabilities.Tap = true
			rec.Manifest.Projection = ProjectionMetrics
			_, err := pm.UpdateConfig(ctx, rec.Name, UpdateConfigOptions{})
			requirePackageCode(t, err, "not_found")
			if err := store.PutPackage(ctx, rec, archive); err != nil {
				t.Fatal(err)
			}
			_, err = pm.UpdateConfig(ctx, rec.Name, UpdateConfigOptions{Mode: ModeBridge})
			requirePackageCode(t, err, "bad_config")
			config := UpdateConfigOptions{Mode: ModeTap, SetMarkers: true, Markers: []string{" progress ", " ", "answer"}, SetRooms: true, Rooms: []string{"team"}, SetEnvVars: true, EnvVars: []string{"EXT_COLOR"}}
			updated, err := pm.UpdateConfig(ctx, rec.Name, config)
			if err != nil {
				t.Fatal(err)
			}
			config.Rooms[0] = "changed"
			config.EnvVars[0] = "CHANGED"
			if !slices.Equal(updated.Markers, []string{"PROGRESS", "ANSWER"}) || !slices.Equal(updated.Rooms, []string{"team"}) || !slices.Equal(updated.EnvVars, []string{"EXT_COLOR"}) {
				t.Fatalf("lost normalized config: %+v", updated)
			}
			install, created, err := HydratePackage(ctx, store, updated, dir)
			if err != nil || !created {
				t.Fatalf("hydrate: %t %v", created, err)
			}
			dataDir := PackageDataDir(dir, rec.Name)
			if err := os.MkdirAll(dataDir, 0700); err != nil {
				t.Fatal(err)
			}
			writePackFixture(t, dataDir, "offset", "42")
			result, err := pm.Uninstall(ctx, rec.Name, purge)
			if err != nil || result["purged_data"] != purge || result["version"] != rec.Version {
				t.Fatalf("uninstall: %v %v", result, err)
			}
			if _, err := os.Stat(install); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cached package remained: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dataDir, "offset"))
			if (purge && !errors.Is(err, os.ErrNotExist)) || (!purge && (err != nil || string(data) != "42")) {
				t.Fatalf("unexpected data retention %q: %v", data, err)
			}
			_, err = pm.Uninstall(ctx, rec.Name, purge)
			requirePackageCode(t, err, "not_found")
		})
	}
}

func TestPackageCoverageManifestContracts(t *testing.T) {
	rec, _ := packageStoreFixture(t, "counts", "1.0.0", "// ready")
	base := rec.Manifest
	requirePackageCode(t, ValidateExtensionManifest(nil), "bad_package")
	for _, tc := range []struct {
		name string
		edit func(*ExtensionManifest)
	}{
		{"schema", func(m *ExtensionManifest) { m.SchemaVersion = 3 }},
		{"protocol", func(m *ExtensionManifest) { m.ProtocolVersion = 0 }},
		{"name", func(m *ExtensionManifest) { m.Name = "invalid name" }},
		{"blank version", func(m *ExtensionManifest) { m.Version = " " }},
		{"long version", func(m *ExtensionManifest) { m.Version = strings.Repeat("a", 65) }},
		{"type", func(m *ExtensionManifest) { m.Type = "unsupported" }},
		{"kind", func(m *ExtensionManifest) { m.Runtime.Kind = "unsupported" }},
		{"ipc", func(m *ExtensionManifest) { m.Runtime.IPC = "file" }},
		{"mode", func(m *ExtensionManifest) { m.DefaultMode = "unknown" }},
		{"command", func(m *ExtensionManifest) { m.Runtime.Command = " " }},
		{"entrypoint", func(m *ExtensionManifest) { m.Runtime.Entrypoint = "" }},
		{"wasm entrypoint", func(m *ExtensionManifest) { m.Type = "wasm"; m.Runtime.Entrypoint = "/main.wasm" }},
		{"environment name", func(m *ExtensionManifest) { m.EnvVars = []string{"not a name"} }},
		{"tar digest", func(m *ExtensionManifest) { m.Artifact.SHA256 = "incomplete" }},
		{"entry digest", func(m *ExtensionManifest) { m.Artifact.EntrypointSHA256 = "" }},
		{"file name", func(m *ExtensionManifest) { m.Artifact.FilesSHA256 = map[string]string{"": rec.EntrypointSHA256} }},
		{"file digest", func(m *ExtensionManifest) { m.Artifact.FilesSHA256 = map[string]string{"main": "short"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			tc.edit(&m)
			requirePackageCode(t, ValidateExtensionManifest(&m), "bad_package")
		})
	}
	for _, filename := range []string{"", ".", "..", "release/archive.gz"} {
		m := base
		m.Artifact.Filename = filename
		requirePackageCode(t, ValidateExtensionManifest(&m), "bad_package")
	}
	for _, spec := range []struct{ kind, ipc, entry, want string }{
		{"subprocess", "stdio", "./main.js", "main.js"},
		{"wasm", "uds", "./main.wasm", "main.wasm"},
		{"oci", "", "", ""},
	} {
		m := base
		m.Type = spec.kind
		m.Runtime.IPC = spec.ipc
		m.Runtime.Entrypoint = spec.entry
		m.SchemaVersion = ExtensionManifestSchemaVersionV2
		m.DefaultMode = ""
		m.Supervision = &ExtensionSupervisionSpec{}
		if err := ValidateExtensionManifest(&m); err != nil || m.Runtime.Kind != spec.kind || m.Runtime.Entrypoint != spec.want || m.DefaultMode != ModeReplicate {
			t.Fatalf("defaults for %s: %+v %v", spec.kind, m, err)
		}
	}
	for _, edit := range []func(*InstalledExtensionRecord){
		func(r *InstalledExtensionRecord) { r.Manifest.SchemaVersion = 0 },
		func(r *InstalledExtensionRecord) { r.Version = strings.Repeat("0", 65) },
		func(r *InstalledExtensionRecord) { r.TarballSHA256 = "" },
		func(r *InstalledExtensionRecord) { r.BlobKey = "" },
		func(r *InstalledExtensionRecord) { r.PreviousBlobKey = ".." },
		func(r *InstalledExtensionRecord) { r.EnvVars = []string{" "} },
	} {
		item := *rec
		edit(&item)
		requirePackageCode(t, validateInstalledRecord(&item), "bad_package")
	}
}

func TestPackageCoverageMetadata(t *testing.T) {
	for _, spec := range []string{"", "demo", "demo/bus@", "demo/bus@bad tag", "demo/b..us"} {
		_, _, err := ParsePackageSpec(spec)
		requirePackageCode(t, err, "usage")
	}
	for _, name := range []string{"", ".", "..", "a\x00b", "a\rb", "a\x7fb", "/file", "a\\b"} {
		_, err := ValidateSafeRelPath(name)
		requirePackageCode(t, err, "bad_package")
		requirePackageCode(t, validateBlobKey(name), "bad_package")
	}
	root := t.TempDir()
	base := filepath.Join(root, "packages")
	for _, other := range []string{base, root, filepath.Join(root, "other")} {
		requirePackageCode(t, ensurePathWithinDir(base, other), "bad_package")
	}
	for version, want := range map[string]string{"": "0.0.0-123", "Build_1.0+test-2": "Build_1.0-test-2-123"} {
		if got := filepath.Base(PackageInstallDir(root, "counts", version, "123")); got != want {
			t.Errorf("version %q: %q", version, got)
		}
	}
	for _, line := range []string{"# no checksums", "no-fields", "invalid  archive"} {
		_, err := ParseChecksums([]byte(line))
		requirePackageCode(t, err, "bad_package")
	}
	digest := shaHex([]byte("sample"))
	sums, err := ParseChecksums([]byte("# package\n" + strings.ToUpper(digest) + " *./archive\n"))
	if err != nil || sums["archive"] != digest {
		t.Fatalf("normalized checksum: %v %v", sums, err)
	}
	for _, malformed := range []string{"zz", "00"} {
		requirePackageCode(t, verifyBytesSHA256(nil, malformed, "archive"), "digest_mismatch")
	}
}

func TestPackageCoveragePackFailures(t *testing.T) {
	for _, tc := range []struct{ name, template string }{
		{"missing template", ""},
		{"no entrypoint", strings.Replace(sampleTemplate, "main.mts", "", 1)},
		{"template as entrypoint", strings.Replace(sampleTemplate, "main.mts", "extension.template.json", 1)},
		{"missing file", strings.Replace(sampleTemplate, "main.mts", "missing.mts", 1)},
		{"unsupported runtime", strings.Replace(sampleTemplate, `"projection":"metrics"`, `"type":"wasm"`, 1)},
		{"unsupported kind", strings.Replace(sampleTemplate, `"projection":"metrics"`, `"type":"subprocess"`, 1)},
		{"expanded metadata", strings.Replace(sampleTemplate, `"command":"node"`, `"command":"node","args":["`+strings.Repeat("x", maxMetadataBytes-512)+`"]`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			template := tc.template
			if tc.name == "unsupported kind" {
				template = strings.Replace(template, `"command":"node"`, `"command":"node","kind":"oci"`, 1)
			}
			if template != "" {
				writePackFixture(t, src, "extension.template.json", template)
			}
			writePackFixture(t, src, "main.mts", "// worker")
			out := filepath.Join(src, "release")
			_, err := PackExtension(PackOptions{Source: src, Output: out})
			if tc.name == "missing template" || tc.name == "missing file" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing input: %v", err)
				}
			} else {
				requirePackageCode(t, err, "bad_package")
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("release output created after rejected input: %v", err)
			}
		})
	}
	t.Run("partial output", func(t *testing.T) {
		dir := t.TempDir()
		workspace, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer workspace.Close()
		assets := map[string][]byte{"missing/manifest": []byte("data"), "checksums.txt": []byte("incomplete")}
		if err := writeWorkspacePack(workspace, "workspace", assets); err == nil {
			t.Fatal("published incomplete workspace package")
		}
		if _, err := workspace.Stat("workspace/checksums.txt"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("published checksums too early: %v", err)
		}
		if err := writePackOutput(nil, filepath.Join(dir, "output"), assets); err == nil {
			t.Fatal("published incomplete package")
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || entries[0].Name() != "workspace" {
			t.Fatalf("left uncommitted files: %v %v", entries, err)
		}
	})
}

// Resolve all downloads in memory. Only the installer itself decides which release assets to fetch.
type packageCoverageRelease struct {
	assets  map[string][]byte
	release ghReleaseResponse
	status  map[string]int
	paths   []string
}

func packageReleaseFixture(t *testing.T, manifest ExtensionManifest, archive []byte) *packageCoverageRelease {
	t.Helper()
	metadata, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	artifact := manifest.Artifact.Filename
	r := &packageCoverageRelease{assets: map[string][]byte{
		"extension.json": metadata, artifact: archive,
		"checksums.txt": []byte(fmt.Sprintf("%s  extension.json\n%s  %s\n", shaHex(metadata), manifest.Artifact.SHA256, artifact)),
	}, status: map[string]int{}}
	for _, name := range []string{"checksums.txt", "extension.json", artifact} {
		r.release.Assets = append(r.release.Assets, ghReleaseAsset{Name: name, URL: "https://assets.example.test/" + name})
	}
	return r
}

func (r *packageCoverageRelease) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	r.paths = append(r.paths, path)
	key := strings.TrimPrefix(path, "/")
	data, ok := r.assets[key]
	if strings.HasPrefix(path, "/repos/") {
		key = "release"
		var err error
		data, err = json.Marshal(r.release)
		if err != nil {
			return nil, err
		}
		if raw, override := r.assets[key]; override {
			data = raw
		}
		ok = true
	}
	status := r.status[key]
	if status == 0 {
		status = http.StatusOK
	}
	if !ok {
		status = http.StatusNotFound
	}
	return &http.Response{Request: req, StatusCode: status, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}, nil
}

func packageCoverageEnv() map[string]string {
	return map[string]string{"AGENT_BUS_EXTENSION_API_BASE": "", "GH_TOKEN": "", "GITHUB_TOKEN": ""}
}

func TestPackageCoverageReleaseAssets(t *testing.T) {
	ctx := t.Context()
	rec, archive := packageStoreFixture(t, "audit", "1.0.0", "// audit")
	artifact := rec.Manifest.Artifact.Filename
	options := func(r *packageCoverageRelease) FetchPackageOptions {
		return FetchPackageOptions{Repository: "example/audit", Tag: "v1", HTTPClient: &http.Client{Transport: r}, Env: packageCoverageEnv()}
	}
	t.Run("infer absent repository and release tag", func(t *testing.T) {
		r := packageReleaseFixture(t, rec.Manifest, archive)
		opts := options(r)
		got, err := FetchGitHubReleasePackage(ctx, opts)
		if err != nil || got.Manifest.Repository != opts.Repository || got.Manifest.ReleaseTag != opts.Tag || got.ReleaseTag != opts.Tag || !bytes.Equal(got.Tarball, archive) {
			t.Fatalf("release metadata: %+v %v", got, err)
		}
		if !slices.Equal(r.paths, []string{"/repos/example/audit/releases/tags/v1", "/checksums.txt", "/extension.json", "/" + artifact}) {
			t.Fatalf("download order %v", r.paths)
		}
	})
	t.Run("invalid request", func(t *testing.T) {
		r := packageReleaseFixture(t, rec.Manifest, archive)
		opts := options(r)
		opts.Repository = "invalid"
		_, err := FetchGitHubReleasePackage(ctx, opts)
		requirePackageCode(t, err, "usage")
		opts.Repository = "bad..owner/audit"
		_, err = FetchGitHubReleasePackage(ctx, opts)
		requirePackageCode(t, err, "usage")
		if len(r.paths) != 0 {
			t.Fatalf("requested %v", r.paths)
		}
	})
	for _, tc := range []struct {
		name, code string
		change     func(*packageCoverageRelease)
	}{
		{"unknown release", "not_found", func(r *packageCoverageRelease) { r.status["release"] = 404 }},
		{"malformed release", "bad_package", func(r *packageCoverageRelease) { r.assets["release"] = []byte("{") }},
		{"missing checksum link", "bad_package", func(r *packageCoverageRelease) { r.release.Assets[0].URL = "" }},
		{"missing manifest link", "bad_package", func(r *packageCoverageRelease) { r.release.Assets = r.release.Assets[:1] }},
		{"missing archive link", "bad_package", func(r *packageCoverageRelease) { r.release.Assets = r.release.Assets[:2] }},
		{"failed checksum download", "network", func(r *packageCoverageRelease) { r.status["checksums.txt"] = 503 }},
		{"failed manifest download", "network", func(r *packageCoverageRelease) { r.status["extension.json"] = 503 }},
		{"failed archive download", "network", func(r *packageCoverageRelease) { r.status[artifact] = 503 }},
		{"malformed checksum", "bad_package", func(r *packageCoverageRelease) { r.assets["checksums.txt"] = []byte("incomplete") }},
		{"no manifest digest", "digest_mismatch", func(r *packageCoverageRelease) { r.assets["checksums.txt"] = []byte(shaHex(archive) + "  " + artifact) }},
		{"no archive digest", "digest_mismatch", func(r *packageCoverageRelease) {
			r.assets["checksums.txt"] = []byte(shaHex(r.assets["extension.json"]) + "  extension.json")
		}},
		{"changed metadata", "digest_mismatch", func(r *packageCoverageRelease) { r.assets["extension.json"] = []byte("{}") }},
		{"invalid metadata syntax", "bad_package", func(r *packageCoverageRelease) {
			r.assets["extension.json"] = []byte("{")
			r.assets["checksums.txt"] = []byte(shaHex([]byte("{")) + "  extension.json")
		}},
		{"oversized metadata", "bad_package", func(r *packageCoverageRelease) { r.assets["extension.json"] = make([]byte, maxMetadataBytes+1) }},
		{"changed archive", "digest_mismatch", func(r *packageCoverageRelease) { r.assets[artifact] = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := packageReleaseFixture(t, rec.Manifest, archive)
			tc.change(r)
			got, err := FetchGitHubReleasePackage(ctx, options(r))
			requirePackageCode(t, err, tc.code)
			if got != nil {
				t.Fatalf("returned unverified package %q", got.Manifest.Name)
			}
		})
	}
	for name, change := range map[string]func(*ExtensionManifest){
		"wrong repository":   func(m *ExtensionManifest) { m.Repository = "example/unrelated" },
		"wrong tag":          func(m *ExtensionManifest) { m.ReleaseTag = "v2" },
		"unsupported schema": func(m *ExtensionManifest) { m.SchemaVersion = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			m := rec.Manifest
			change(&m)
			r := packageReleaseFixture(t, m, archive)
			_, err := FetchGitHubReleasePackage(ctx, options(r))
			requirePackageCode(t, err, "bad_package")
			if slices.Contains(r.paths, "/"+artifact) {
				t.Fatalf("archive requested after rejected manifest: %v", r.paths)
			}
		})
	}
}

func TestPackageCoverageInstallRetry(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := NewFilePackageStore(root)
	pm := PackageManager{Store: store, StateDir: root}
	probe := packageVersionFixture(t, "v2.0.1")
	release := func(version string) InstallPackageOptions {
		rec, archive := packageStoreFixture(t, "audit", version, "// worker "+version)
		rec.Manifest.Runtime.Command = probe
		rec.Manifest.Capabilities.Tap = true
		rec.Manifest.Projection = ProjectionMetrics
		r := packageReleaseFixture(t, rec.Manifest, archive)
		r.release.TagName = "v" + version
		return InstallPackageOptions{Spec: "example/audit", HTTPClient: &http.Client{Transport: r}, Env: packageCoverageEnv()}
	}
	first, err := pm.Upgrade(ctx, "example/audit", release("1.0.0"))
	if err != nil || !first.Record.Enabled {
		t.Fatalf("fresh install: %+v %v", first, err)
	}
	for _, name := range []string{".tmp-in-progress", ".stale-rollback"} {
		writePackFixture(t, filepath.Dir(first.InstallDir), name, "pending")
	}
	opts := release("2.0.0")
	opts.EnabledSet = true
	opts.Enabled = false
	opts.Mode = ModeTap
	opts.Rooms = []string{"ops"}
	opts.Markers = []string{" question "}
	opts.EnvVars = []string{}
	upgraded, err := pm.Upgrade(ctx, "audit", opts)
	if err != nil || upgraded.Record.PreviousBlobKey != first.Record.BlobKey || upgraded.Record.Enabled || !slices.Equal(upgraded.Record.Markers, []string{"QUESTION"}) {
		t.Fatalf("upgrade: %+v %v", upgraded, err)
	}
	for _, name := range []string{".tmp-in-progress", ".stale-rollback"} {
		if got := string(readPackFixture(t, filepath.Dir(first.InstallDir), name)); got != "pending" {
			t.Fatalf("unexpected staging contents: %s", got)
		}
	}
	cached := filepath.Join(upgraded.InstallDir, upgraded.Record.Manifest.Runtime.Entrypoint)
	writePackFixture(t, upgraded.InstallDir, "local-marker", "existing")
	again, err := pm.Upgrade(ctx, "audit@v2.0.0", release("2.0.0"))
	if err != nil || again.Record.PreviousBlobKey != first.Record.BlobKey || again.Record.Enabled || again.Record.InstalledAt != first.Record.InstalledAt {
		t.Fatalf("repeat upgrade: %+v %v", again, err)
	}
	if got := string(readPackFixture(t, again.InstallDir, "local-marker")); got != "existing" {
		t.Fatalf("replaced valid installation: %q", got)
	}
	if err := os.WriteFile(cached, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	dir, repaired, err := HydratePackage(ctx, store, again.Record, root)
	if err != nil || !repaired || dir != again.InstallDir {
		t.Fatalf("repair cache: %s %v %v", dir, repaired, err)
	}
	if err := VerifyUnpackedPackage(dir, &again.Record.Manifest); err != nil {
		t.Fatal(err)
	}
	opts.Mode = ModeBridge
	_, err = pm.Install(ctx, opts)
	requirePackageCode(t, err, "bad_config")
	opts.Mode = "invalid"
	_, err = pm.Install(ctx, opts)
	requirePackageCode(t, err, "bad_config")
	current, err := store.GetRecord(ctx, "audit")
	if err != nil || current.BlobKey != again.Record.BlobKey {
		t.Fatalf("invalid install affected current version: %+v %v", current, err)
	}
}

func packageVersionFixture(t *testing.T, version string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "package-runtime")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho '"+version+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPackageCoverageRuntime(t *testing.T) {
	ctx := t.Context()
	version := packageVersionFixture(t, "runtime v3.2.1")
	if err := VerifyRuntimeMinVersion(ctx, version, "3.2.1"); err != nil {
		t.Fatal(err)
	}
	requirePackageCode(t, VerifyRuntimeMinVersion(ctx, version, "3.2.2"), "runtime_incompatible")
	requirePackageCode(t, VerifyRuntimeMinVersion(ctx, version, "invalid"), "bad_package")
	requirePackageCode(t, VerifyRuntimeMinVersion(ctx, packageVersionFixture(t, "unknown"), "1.0.0"), "runtime_incompatible")
	for i := 0; i < 3; i++ {
		parts := []string{"1", "2", "3"}
		parts[i] = strings.Repeat("9", 30)
		requirePackageCode(t, VerifyRuntimeMinVersion(ctx, version, strings.Join(parts, ".")), "bad_package")
	}
	env := map[string]string{"PATH": string(os.PathListSeparator) + filepath.Dir(version), "HOME": ""}
	got, err := ResolveRuntimeCommand(filepath.Base(version), env)
	if err != nil || got != version {
		t.Fatalf("explicit path: %q %v", got, err)
	}
	_, err = ResolveRuntimeCommand("", env)
	requirePackageCode(t, err, "bad_package")
	for _, missing := range []string{filepath.Dir(version), version + "-missing", "unavailable-extension-test-runtime"} {
		_, err := ResolveVerifiedRuntimeCommand(ctx, missing, "1.0.0", env)
		requirePackageCode(t, err, "runtime_missing")
	}
	rec, _ := packageStoreFixture(t, "worker", "1.0.0", "// worker")
	rec.Manifest.DefaultFilters = ExtensionFiltersSpec{Rooms: []string{"demo"}, Markers: []string{"READY"}}
	rec.Manifest.EnvVars = []string{"EXT_COLOR"}
	rec.Mode = ""
	rec.Manifest.Runtime = ExtensionRuntimeSpec{Command: version, MinVersion: "4.0.0", Entrypoint: "main.js", Args: []string{"--script", "${EXTENSION_ENTRYPOINT}"}}
	root := t.TempDir()
	opts, err := BuildSubprocessOptionsFromRecord(rec, root, env)
	if err != nil || opts.Mode != rec.Manifest.DefaultMode || opts.Command != version || !slices.Equal(opts.Args, []string{"--script", filepath.Join(opts.Cwd, "main.js")}) {
		t.Fatalf("runtime options: %+v %v", opts.Args, err)
	}
	opts.Rooms[0] = "other"
	opts.Markers[0] = "OTHER"
	opts.EnvVars[0] = "OTHER"
	if rec.Manifest.DefaultFilters.Rooms[0] != "demo" || rec.Manifest.DefaultFilters.Markers[0] != "READY" || rec.Manifest.EnvVars[0] != "EXT_COLOR" {
		t.Fatal("option overrides changed manifest")
	}
	rec.Manifest.Runtime.Command = version + "-absent"
	opts, err = BuildSubprocessOptionsFromRecord(rec, root, env)
	if err != nil || opts.Command != rec.Manifest.Runtime.Command {
		t.Fatalf("unresolved runtime changed: %q %v", opts.Command, err)
	}
}

func TestPackageCoverageManagerFailures(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store := NewFilePackageStore(dir)
	pm := PackageManager{Store: store, StateDir: dir}
	_, err := NewNatsPackageStore(ctx, natsutil.ClientConfig{Namespace: "invalid name"}, nil)
	requirePackageCode(t, err, "bad_config")
	_, err = NewNatsPackageStoreWithClient(nil, "invalid name")
	requirePackageCode(t, err, "bad_config")
	_, err = pm.Install(ctx, InstallPackageOptions{})
	requirePackageCode(t, err, "usage")
	_, err = pm.Upgrade(ctx, " ", InstallPackageOptions{})
	requirePackageCode(t, err, "usage")
	_, err = pm.Upgrade(ctx, "uninstalled", InstallPackageOptions{})
	requirePackageCode(t, err, "not_found")
	_, err = pm.UpdateConfig(ctx, "", UpdateConfigOptions{})
	requirePackageCode(t, err, "usage")
	_, err = pm.UpdateConfig(ctx, "worker", UpdateConfigOptions{Mode: "unsupported"})
	requirePackageCode(t, err, "bad_config")
	_, err = pm.UpdateConfig(ctx, "worker", UpdateConfigOptions{SetEnvVars: true, EnvVars: []string{"not a variable"}})
	requirePackageCode(t, err, "bad_config")
	_, err = pm.Uninstall(ctx, "", true)
	requirePackageCode(t, err, "usage")
	unavailable := errors.New("registry offline")
	pm.Store = &failingGetRecordStore{PackageStore: store, getErr: unavailable}
	_, err = pm.UpdateConfig(ctx, "worker", UpdateConfigOptions{})
	if !errors.Is(err, unavailable) {
		t.Fatalf("update: %v", err)
	}
	_, err = pm.Uninstall(ctx, "worker", true)
	if !errors.Is(err, unavailable) {
		t.Fatalf("uninstall: %v", err)
	}
	_, err = pm.Upgrade(ctx, "worker", InstallPackageOptions{})
	if !errors.Is(err, unavailable) {
		t.Fatalf("upgrade: %v", err)
	}
}

func TestPackageCoverageFileErrors(t *testing.T) {
	ctx := t.Context()
	rec, archive := packageStoreFixture(t, "audit", "1.0.0", "// audit")
	for _, target := range []string{"registry", "blobs"} {
		t.Run(target+" directory", func(t *testing.T) {
			root := t.TempDir()
			store := NewFilePackageStore(root)
			base := filepath.Join(root, "extensions")
			if err := os.Mkdir(base, 0700); err != nil {
				t.Fatal(err)
			}
			writePackFixture(t, base, target, "existing")
			requirePackageCode(t, store.PutPackage(ctx, rec, archive), "io")
			if target == "registry" {
				_, err := store.ListRecords(ctx)
				requirePackageCode(t, err, "io")
				_, err = store.UpdateRecord(ctx, rec)
				requirePackageCode(t, err, "io")
			}
			if got := string(readPackFixture(t, base, target)); got != "existing" {
				t.Fatalf("overwrote %s", target)
			}
		})
		t.Run(target+" entry", func(t *testing.T) {
			store := NewFilePackageStore(t.TempDir())
			entry := filepath.Join(store.regDir(), rec.Name+".json")
			if target == "blobs" {
				entry = filepath.Join(store.blobsDir(), rec.BlobKey)
			}
			if err := os.MkdirAll(entry, 0700); err != nil {
				t.Fatal(err)
			}
			writePackFixture(t, entry, "existing", "preserve")
			requirePackageCode(t, store.PutPackage(ctx, rec, archive), "io")
			if target == "registry" {
				_, err := store.GetRecord(ctx, rec.Name)
				requirePackageCode(t, err, "io")
				_, err = store.UpdateRecord(ctx, rec)
				requirePackageCode(t, err, "io")
				writePackFixture(t, store.regDir(), "notes.txt", "ignore")
				list, err := store.ListRecords(ctx)
				if err != nil || len(list) != 0 {
					t.Fatalf("unexpected records %v %v", list, err)
				}
			} else {
				_, err := store.GetBlob(ctx, rec.BlobKey)
				requirePackageCode(t, err, "io")
				requirePackageCode(t, store.DeleteBlob(ctx, rec.BlobKey), "io")
			}
			files, err := os.ReadDir(filepath.Dir(entry))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if strings.Contains(f.Name(), ".tmp.") {
					t.Fatalf("leaked staging file %q", f.Name())
				}
			}
		})
	}
}

// Build typed tar layouts in order so conflicting directory and file entries are reproducible.
func packageCoverageArchive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	writer := tar.NewWriter(gz)
	for _, hdr := range headers {
		if err := writer.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
	}
	// A nonzero final size deliberately represents an incomplete file payload.
	if err := writer.Close(); err != nil && headers[len(headers)-1].Size == 0 {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPackageCoverageStaging(t *testing.T) {
	rec, _ := packageStoreFixture(t, "audit", "1.0.0", "")
	m := rec.Manifest
	parent := t.TempDir()
	dest := filepath.Join(parent, "installed")
	requirePackageCode(t, VerifyUnpackedPackage(dest, nil), "bad_package")
	requirePackageCode(t, ExtractAndVerifyPackage(nil, nil, dest), "bad_package")
	requirePackageCode(t, VerifyUnpackedPackage(dest, &ExtensionManifest{}), "bad_package")
	requirePackageCode(t, ExtractAndVerifyPackage(nil, &ExtensionManifest{}, dest), "bad_package")
	file := tar.Header{Name: m.Runtime.Entrypoint, Mode: 0755, Typeflag: tar.TypeReg}
	dir := tar.Header{Name: "scripts/", Typeflag: tar.TypeDir}
	archive := packageCoverageArchive(t, tar.Header{Name: "./", Typeflag: tar.TypeDir}, tar.Header{Name: ".", Typeflag: tar.TypeDir}, dir, file)
	m.Artifact.SHA256 = shaHex(archive)
	if err := ExtractAndVerifyPackage(archive, &m, dest); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dest, m.Runtime.Entrypoint)
	if info, err := os.Stat(entry); err != nil || info.Mode()&0100 == 0 {
		t.Fatalf("executable bit lost: %v %v", info, err)
	}
	m.Artifact.FilesSHA256 = map[string]string{"absent": shaHex(nil)}
	requirePackageCode(t, VerifyUnpackedPackage(dest, &m), "digest_mismatch")
	requirePackageCode(t, ExtractAndVerifyPackage(archive, &m, dest), "digest_mismatch")
	m.Artifact.FilesSHA256 = nil
	requirePackageCode(t, ExtractAndVerifyPackage(archive, &m, filepath.Join(entry, "blocked")), "io")
	tooMany := make([]tar.Header, maxTarEntries+1)
	for i := range tooMany {
		tooMany[i] = tar.Header{Name: "./", Typeflag: tar.TypeDir}
	}
	conflict := tar.Header{Name: "scripts", Typeflag: tar.TypeReg}
	for _, tc := range []struct {
		name, code string
		data       []byte
	}{
		{"invalid gzip", "bad_package", []byte("unfinished")},
		{"truncated file", "bad_package", packageCoverageArchive(t, tar.Header{Name: "partial", Size: 8, Typeflag: tar.TypeReg})},
		{"too many entries", "bad_package", packageCoverageArchive(t, tooMany...)},
		{"size limit", "bad_package", packageCoverageArchive(t, tar.Header{Name: "large", Size: maxUncompressedBytes + 1, Typeflag: tar.TypeReg})},
		{"directory over file", "io", packageCoverageArchive(t, conflict, dir)},
		{"file over directory", "io", packageCoverageArchive(t, dir, conflict)},
		{"parent is file", "io", packageCoverageArchive(t, conflict, file)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := m
			candidate.Artifact.SHA256 = shaHex(tc.data)
			requirePackageCode(t, ExtractAndVerifyPackage(tc.data, &candidate, dest), tc.code)
			if err := VerifyUnpackedPackage(dest, &m); err != nil {
				t.Fatalf("failed extraction replaced prior install: %v", err)
			}
			contents, err := os.ReadDir(parent)
			if err != nil || len(contents) != 1 || contents[0].Name() != "installed" {
				t.Fatalf("staging not cleaned: %v %v", contents, err)
			}
		})
	}
}

type packageCoverageCommitFailure struct {
	PackageStore
	err error
}

func (s packageCoverageCommitFailure) PutPackage(context.Context, *InstalledExtensionRecord, []byte) error {
	return s.err
}
func (s packageCoverageCommitFailure) DeletePackage(context.Context, string) error { return s.err }

func TestPackageCoverageFailedInstall(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := NewFilePackageStore(root)
	pm := PackageManager{Store: store, StateDir: root}
	rec, archive := packageStoreFixture(t, "audit", "1.0.0", "// worker")
	rec.Manifest.Runtime.Command = packageVersionFixture(t, "v1.2.0")
	rec.Manifest.Capabilities.Tap = true
	install := func(m ExtensionManifest) error {
		r := packageReleaseFixture(t, m, archive)
		_, err := pm.Install(ctx, InstallPackageOptions{Spec: "example/audit", HTTPClient: &http.Client{Transport: r}, Env: packageCoverageEnv()})
		return err
	}
	candidate := rec.Manifest
	candidate.Runtime.MinVersion = "2.0.0"
	requirePackageCode(t, install(candidate), "runtime_incompatible")
	candidate = rec.Manifest
	candidate.Artifact.FilesSHA256 = map[string]string{"missing": shaHex(nil)}
	requirePackageCode(t, install(candidate), "digest_mismatch")
	blocked := errors.New("registry offline")
	pm.Store = packageCoverageCommitFailure{store, blocked}
	if err := install(rec.Manifest); !errors.Is(err, blocked) {
		t.Fatalf("write failure: %v", err)
	}
	if current, err := store.GetRecord(ctx, rec.Name); err != nil || current != nil {
		t.Fatalf("uncommitted package appeared: %+v %v", current, err)
	}
	if err := store.PutPackage(ctx, rec, archive); err != nil {
		t.Fatal(err)
	}
	pkg := PackageInstallDir(root, rec.Name, rec.Version, rec.TarballSHA256)
	_, err := pm.Uninstall(ctx, rec.Name, true)
	if !errors.Is(err, blocked) {
		t.Fatalf("delete failure: %v", err)
	}
	if err := VerifyUnpackedPackage(pkg, &rec.Manifest); err != nil {
		t.Fatalf("failed delete removed cached worker: %v", err)
	}
	rec.Manifest.Runtime.MinVersion = "2.0.0"
	_, err = pm.BuildExtension(ctx, rec, nil)
	requirePackageCode(t, err, "runtime_incompatible")
	rec.Manifest.Runtime.MinVersion = ""
	writePackFixture(t, filepath.Join(root, "extensions"), "data", "occupied")
	_, err = pm.BuildExtension(ctx, rec, nil)
	requirePackageCode(t, err, "io")
	pm.StateDir = t.TempDir()
	rec.Manifest.Artifact.FilesSHA256 = map[string]string{"missing": shaHex(nil)}
	_, _, err = HydratePackage(ctx, store, rec, pm.StateDir)
	requirePackageCode(t, err, "digest_mismatch")
	if err := os.WriteFile(filepath.Join(store.blobsDir(), rec.BlobKey), []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = pm.BuildExtension(ctx, rec, nil)
	requirePackageCode(t, err, "digest_mismatch")
	if err := store.DeleteBlob(ctx, rec.BlobKey); err != nil {
		t.Fatal(err)
	}
	_, err = pm.BuildExtension(ctx, rec, nil)
	requirePackageCode(t, err, "not_found")
}

// Never perform a network request from these fixture downloads.
type packageCoverageTransport func(*http.Request) (*http.Response, error)

func (f packageCoverageTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPackageCoverageDownloadPolicy(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		url                           string
		loopback, allowed, authorized bool
	}{
		{"https://api.github.com/release", false, true, true},
		{"https://github.com/release", false, true, true},
		{"https://assets.example.test/release", true, true, false},
		{"https://assets.example.test/release", false, true, false},
		{"http://localhost/release", true, true, true},
		{"http://localhost/release", false, false, false},
		{"http://assets.example.test/release", true, false, false},
		{"file:///release", false, false, false},
		{"%xy", false, false, false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			var called bool
			transport := packageCoverageTransport(func(req *http.Request) (*http.Response, error) {
				called = true
				if got := req.Header.Get("Authorization") != ""; got != tc.authorized {
					t.Fatalf("unexpected authorization presence %v", got)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("1234"))}, nil
			})
			data, err := httpFetchBytes(ctx, &http.Client{Transport: transport}, tc.url, "", "fixture-only", tc.loopback, 4)
			if called != tc.allowed {
				t.Fatalf("transport called=%t", called)
			}
			if !tc.allowed {
				requirePackageCode(t, err, "invalid_url")
				return
			}
			if err != nil || string(data) != "1234" {
				t.Fatalf("exact download limit: %q %v", data, err)
			}
		})
	}
	for _, phase := range []string{"connect", "read"} {
		t.Run(phase, func(t *testing.T) {
			transport := packageCoverageTransport(func(req *http.Request) (*http.Response, error) {
				if phase == "connect" {
					return nil, io.ErrUnexpectedEOF
				}
				reader, writer := io.Pipe()
				if err := writer.CloseWithError(io.ErrUnexpectedEOF); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
			})
			env := packageCoverageEnv()
			env["AGENT_BUS_EXTENSION_API_BASE"] = "http://localhost"
			env["GH_TOKEN"] = "package-fixture-only"
			_, err := FetchGitHubReleasePackage(ctx, FetchPackageOptions{Repository: "example/feed", Env: env, HTTPClient: &http.Client{Transport: transport}})
			requirePackageCode(t, err, "network")
		})
	}
}
