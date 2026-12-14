package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/extensions"
)

type packageAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

type packageRelease struct {
	Tag    string         `json:"tag_name"`
	Assets []packageAsset `json:"assets"`
}

type packageFixture struct {
	release extensions.PackResult
	assets  []string
}

func buildPackageFixture(t *testing.T, version string) packageFixture {
	t.Helper()
	source := t.TempDir()
	manifest := fmt.Sprintf(`{
	  "schema_version":1,"protocol_version":1,"name":"fixture-extension","version":%q,
	  "repository":"example/fixture-extension","release_tag":%q,"default_mode":"tap",
	  "runtime":{"command":"node","entrypoint":"worker.mjs"},"capabilities":{"tap":true}
	}`, version, "v"+version)
	for name, content := range map[string]string{
		"extension.template.json": manifest,
		"worker.mjs":              "throw new Error('test worker must never be launched');\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	release, err := extensions.PackExtension(extensions.PackOptions{Source: source, Output: filepath.Join(t.TempDir(), "release")})
	if err != nil {
		t.Fatal(err)
	}
	return packageFixture{release: release, assets: []string{"extension.json", "checksums.txt", release.Artifact.Filename}}
}

func extensionReleaseServer(t *testing.T, initial, update, damaged packageFixture) *httptest.Server {
	t.Helper()
	fixtures := map[string]packageFixture{
		"v" + initial.release.Version: initial,
		"v" + update.release.Version:  update,
		"v" + damaged.release.Version: damaged,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("fixture fetch unexpectedly sent authorization")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		const prefix = "/repos/example/fixture-extension/releases/tags/"
		if tag, ok := strings.CutPrefix(r.URL.Path, prefix); ok {
			fixture, found := fixtures[tag]
			if !found {
				http.NotFound(w, r)
				return
			}
			release := packageRelease{Tag: tag}
			for _, asset := range fixture.assets {
				release.Assets = append(release.Assets, packageAsset{
					Name: asset, URL: "http://" + r.Host + "/assets/" + tag + "/" + asset,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(release); err != nil {
				t.Errorf("encode release fixture: %v", err)
			}
			return
		}
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) == 4 && parts[1] == "assets" {
			if fixture, found := fixtures[parts[2]]; found && slices.Contains(fixture.assets, parts[3]) {
				if fixture.release.Version == damaged.release.Version && parts[3] == fixture.release.Artifact.Filename {
					_, _ = w.Write([]byte("invalid archive"))
					return
				}
				http.ServeFile(w, r, filepath.Join(fixture.release.Directory, parts[3]))
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestMCPExtensionPackageWorkflowOnJetStream(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	cwd, _, env := setupMCPEnv(t)
	broker, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(func() {
		broker.Shutdown()
		broker.WaitForShutdown()
	})
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream fixture did not start")
	}
	config := fmt.Sprintf(`{"agent":"agent-alpha","routes":["nats"],"adapters":{"nats":{"type":"nats","servers":[%q],"namespace":"mcp-packages","provision":true}}}`, broker.ClientURL())
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	initial := buildPackageFixture(t, "1.0.0")
	update := buildPackageFixture(t, "1.1.0")
	damaged := buildPackageFixture(t, "1.2.0")
	env["AGENT_BUS_EXTENSION_API_BASE"] = extensionReleaseServer(t, initial, update, damaged).URL
	env["PATH"] = os.Getenv("PATH")
	tools := workflowTool{t: t, server: NewServer(ServerOptions{CWD: cwd, Env: env}), env: env}

	readPackages := func() []*extensions.InstalledExtensionRecord {
		t.Helper()
		var status struct {
			Backend  string                                 `json:"storage_backend"`
			Packages []*extensions.InstalledExtensionRecord `json:"packages"`
		}
		text := tools.success("extension_installed", nil)
		if err := json.Unmarshal([]byte(text), &status); err != nil || status.Backend == "" || status.Backend == "local" || status.Packages == nil {
			t.Fatalf("invalid JetStream registry view: %s (%v)", text, err)
		}
		return status.Packages
	}
	if items := readPackages(); len(items) != 0 {
		t.Fatalf("new registry was not empty: %v", items)
	}
	const name = "fixture-extension"
	const repo = "example/" + name
	installed := tools.success("extension_install", map[string]any{
		"spec": repo + "@v1.0.0", "enabled": false, "mode": "tap",
		"rooms": []any{"review"}, "markers": []any{"INFO"}, "env_vars": []any{"FIXTURE_OPT_IN"},
	})
	var result extensions.InstallPackageResult
	if err := json.Unmarshal([]byte(installed), &result); err != nil || !result.Installed ||
		result.Record == nil || result.Record.Enabled || result.Record.Version != "1.0.0" ||
		!slices.Equal(result.Record.Rooms, []string{"review"}) {
		t.Fatalf("unexpected install result: %s (%v)", installed, err)
	}
	tools.rejected("extension_upgrade", map[string]any{"target": name + "@v1.2.0"}, "digest")
	if items := readPackages(); len(items) != 1 || items[0].TarballSHA256 != initial.release.Artifact.SHA256 || items[0].Enabled {
		t.Fatalf("rejected package upgrade mutated the registry: %+v", items)
	}
	upgraded := tools.success("extension_upgrade", map[string]any{
		"target": name + "@v1.1.0", "rooms": []any{"release-review"}, "markers": []any{"READY"}, "env_vars": []any{},
	})
	result = extensions.InstallPackageResult{}
	if err := json.Unmarshal([]byte(upgraded), &result); err != nil || !result.Upgraded || result.PreviousVer != "1.0.0" ||
		result.Record == nil || result.Record.Enabled || result.Record.Version != "1.1.0" ||
		!slices.Equal(result.Record.Rooms, []string{"release-review"}) || !slices.Equal(result.Record.Markers, []string{"READY"}) {
		t.Fatalf("unexpected upgrade result: %s (%v)", upgraded, err)
	}
	tools.success("extension_update_config", map[string]any{
		"name": name, "rooms": []any{}, "markers": []any{"DONE"}, "env_vars": []any{"FIXTURE_OTHER"},
	})
	args := map[string]any{"name": name}
	tools.success("extension_enable", args)
	if items := readPackages(); len(items) != 1 || !items[0].Enabled || len(items[0].Rooms) != 0 ||
		!slices.Equal(items[0].Markers, []string{"DONE"}) || items[0].TarballSHA256 != update.release.Artifact.SHA256 {
		t.Fatalf("enable did not preserve the updated config and digest: %+v", items)
	}
	tools.success("extension_disable", args)
	if items := readPackages(); len(items) != 1 || items[0].Enabled {
		t.Fatalf("disable did not preserve the disabled package: %+v", items)
	}
	tools.success("extension_uninstall", map[string]any{"name": name, "purge_data": true})
	if _, err := os.Stat(result.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uninstall data purge returned %v", err)
	}
	if items := readPackages(); len(items) != 0 {
		t.Fatalf("uninstall left a persisted package: %+v", items)
	}
	tools.rejected("extension_enable", args, "not")
	tools.rejected("extension_disable", args, "not")
	tools.rejected("extension_uninstall", args, "not installed")
}
