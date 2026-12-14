package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/extensions"
)

func TestCLIExtensionInstallsAndUpgradesPinnedFixtureRelease(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	f.Env["PATH"] = os.Getenv("PATH")
	store := seedInstalledExtension(t, f)

	const name = "fixture-tap"
	const repo = "example/" + name
	first, err := store.GetRecord(t.Context(), name)
	if err != nil || first == nil {
		t.Fatalf("packed seed fixture not available: %v", err)
	}
	if err := store.DeletePackage(t.Context(), name); err != nil {
		t.Fatal(err)
	}

	manifest := filepath.Join(f.Root, "source", "extension.template.json")
	doc, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	nextVersion := "0.3.0"
	if err := os.WriteFile(manifest, []byte(strings.ReplaceAll(string(doc), first.Version, nextVersion)), 0o600); err != nil {
		t.Fatal(err)
	}
	updated := adminJSON[extensions.PackResult](t, f, "extension", "pack", "--source", "source", "--out", "replacement")
	if updated.Version != nextVersion {
		t.Fatalf("packed wrong upgrade: %+v", updated)
	}

	type asset struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	}
	type release struct {
		Tag    string  `json:"tag_name"`
		Assets []asset `json:"assets"`
	}
	mux := http.NewServeMux()
	for _, fixture := range []struct {
		Version, Directory, Archive string
	}{
		{first.Version, filepath.Join(f.Root, "package"), first.Manifest.Artifact.Filename},
		{updated.Version, updated.Directory, updated.Artifact.Filename},
	} {
		tag := "v" + fixture.Version
		files := []string{"extension.json", "checksums.txt", fixture.Archive}
		mux.HandleFunc("/repos/"+repo+"/releases/tags/"+tag, func(w http.ResponseWriter, r *http.Request) {
			value := release{Tag: tag}
			for _, file := range files {
				value.Assets = append(value.Assets, asset{Name: file, URL: "http://" + r.Host + "/assets/" + tag + "/" + file})
			}
			if err := json.NewEncoder(w).Encode(value); err != nil {
				t.Errorf("encode loopback release metadata: %v", err)
			}
		})
		for _, file := range files {
			mux.HandleFunc("/assets/"+tag+"/"+file, func(w http.ResponseWriter, r *http.Request) {
				http.ServeFile(w, r, filepath.Join(fixture.Directory, file))
			})
		}
	}
	endpoint := httptest.NewServer(mux)
	t.Cleanup(endpoint.Close)
	f.Env["AGENT_BUS_EXTENSION_API_BASE"] = endpoint.URL

	installed := adminJSON[extensions.InstallPackageResult](t, f, "extension", "install", repo+"@v"+first.Version,
		"--enable=false", "--rooms", "review, build", "--markers", "ready, progress", "--env-vars", "FIXTURE_ONLY")
	if !installed.Installed || installed.Record == nil || installed.Record.Enabled ||
		!slices.Equal(installed.Record.Rooms, []string{"review", "build"}) ||
		!slices.Equal(installed.Record.Markers, []string{"READY", "PROGRESS"}) ||
		!slices.Equal(installed.Record.EnvVars, []string{"FIXTURE_ONLY"}) ||
		installed.Record.TarballSHA256 != first.TarballSHA256 {
		t.Fatalf("install did not apply overrides to the verified fixture: %+v", installed)
	}
	failed, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "extension", "upgrade", name+"@v1.0.0", "--json")
	if failed == ExitOK || stdout != "" || stderr == "" {
		t.Fatalf("unknown release succeeded: code=%d stdout=%q stderr=%q", failed, stdout, stderr)
	}
	if live, err := store.GetRecord(t.Context(), name); err != nil || live == nil || live.Version != first.Version {
		t.Fatalf("failed upgrade modified the registry: %+v, %v", live, err)
	}
	result := adminJSON[extensions.InstallPackageResult](t, f, "extension", "upgrade", name+"@v"+nextVersion,
		"--enable=true", "--mode", "tap", "--rooms", "release", "--markers", "answer", "--env-vars", "FIXTURE_NEXT")
	if !result.Upgraded || result.PreviousVer != first.Version || result.Record == nil || !result.Record.Enabled ||
		result.Record.Version != nextVersion || result.Record.TarballSHA256 != updated.Artifact.SHA256 ||
		!slices.Equal(result.Record.Rooms, []string{"release"}) ||
		!slices.Equal(result.Record.Markers, []string{"ANSWER"}) || !slices.Equal(result.Record.EnvVars, []string{"FIXTURE_NEXT"}) {
		t.Fatalf("verified upgrade did not replace artifact and overrides: %+v", result)
	}
}

func TestCLIGrantsAreComputedWithoutStartingNATS(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	type grant struct {
		Role        string `json:"role"`
		Namespace   string `json:"namespace"`
		Permissions struct {
			Publish   struct{ Allow []string } `json:"publish"`
			Subscribe struct{ Allow []string } `json:"subscribe"`
		} `json:"permissions"`
	}
	readonly := adminJSON[grant](t, f, "nats", "grants", "directory", "--namespace", "test-policy", "--write=false")
	writable := adminJSON[grant](t, f, "nats", "grants", "--role", "directory", "--namespace", "test-policy", "--write=1")
	if readonly.Role != "directory" || readonly.Namespace != "test-policy" ||
		len(readonly.Permissions.Subscribe.Allow) == 0 || len(writable.Permissions.Publish.Allow) <= len(readonly.Permissions.Publish.Allow) {
		t.Fatalf("expected read-only and writable grants from the requested namespace: read=%+v write=%+v", readonly, writable)
	}
	for _, args := range [][]string{{"nats"}, {"nats", "grants"}, {"nats", "grants", "unknown-scope"}, {"nats", "serve", "absent"}} {
		code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", args...)
		if code == ExitOK || stdout != "" || stderr == "" {
			t.Fatalf("invalid NATS invocation reported success: %v %d %q %q", args, code, stdout, stderr)
		}
	}
}
