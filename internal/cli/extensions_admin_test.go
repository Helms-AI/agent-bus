package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

type adminFixture struct {
	Root string
	Env  map[string]string
}

func newAdminFixture(t *testing.T, adapters map[string]map[string]any) adminFixture {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	raw, err := json.Marshal(map[string]any{
		"agent": "reviewer", "root": dir, "routes": []string{"local"}, "adapters": adapters,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return adminFixture{Root: dir, Env: map[string]string{
		"HOME": dir, "AGENT_BUS_CONFIG": cfg, "AGENT_BUS_HOST": "cli",
		"AGENT_BUS_SESSION_ID": "fixture-operator",
	}}
}

func adminJSON[T any](t *testing.T, f adminFixture, args ...string) T {
	t.Helper()
	var result T
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", append(args, "--json")...)
	if code != ExitOK {
		t.Fatalf("%v returned %d: %s %s", args, code, stdout, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("%v emitted invalid JSON: %v", args, err)
	}
	return result
}

func seedInstalledExtension(t *testing.T, fixture adminFixture) *extensions.FilePackageStore {
	t.Helper()
	source := filepath.Join(fixture.Root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	template := `{"schema_version":1,"protocol_version":1,"name":"fixture-tap","version":"0.2.0","repository":"example/fixture-tap","release_tag":"v0.2.0","default_mode":"tap","runtime":{"command":"node","entrypoint":"worker.mjs"},"capabilities":{"tap":true}}`
	for name, text := range map[string]string{"extension.template.json": template, "worker.mjs": "// fixture tap"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pack := adminJSON[extensions.PackResult](t, fixture, "extension", "pack", "--source", source, "--out", "package")
	raw, err := os.ReadFile(filepath.Join(pack.Directory, "extension.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest extensions.ExtensionManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	blob, err := os.ReadFile(filepath.Join(pack.Directory, pack.Artifact.Filename))
	if err != nil {
		t.Fatal(err)
	}
	store := extensions.NewFilePackageStore(filepath.Join(fixture.Root, "state"))
	t.Cleanup(func() { _ = store.Close() })
	if err := store.PutPackage(t.Context(), &extensions.InstalledExtensionRecord{
		SchemaVersion: manifest.SchemaVersion, Name: pack.Name, Version: pack.Version,
		Repository: manifest.Repository, ReleaseTag: "v" + pack.Version,
		BlobKey:       extensions.PackageBlobKey(pack.Name, pack.Version, pack.Artifact.SHA256),
		TarballSHA256: pack.Artifact.SHA256, EntrypointSHA256: pack.Artifact.EntrypointSHA256,
		Manifest: manifest, Mode: "tap",
	}, blob); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestExtensionCLIUpdatesVerifiedLocalPackageAndKeepsDataOnUninstall(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	store := seedInstalledExtension(t, f)
	type inventory struct {
		Storage  string                                `json:"storage_backend"`
		Packages []extensions.InstalledExtensionRecord `json:"packages"`
	}
	list := adminJSON[inventory](t, f, "extension", "installed")
	if list.Storage != "filesystem" || len(list.Packages) != 1 || list.Packages[0].Enabled {
		t.Fatalf("unexpected installed inventory: %+v", list)
	}
	updated := adminJSON[extensions.InstalledExtensionRecord](t, f, "extension", "config", "fixture-tap",
		"--rooms", "build,review", "--markers", "progress,answer", "--env-vars", "FIXTURE_MODE")
	if !slices.Equal(updated.Rooms, []string{"build", "review"}) ||
		!slices.Equal(updated.Markers, []string{"PROGRESS", "ANSWER"}) ||
		!slices.Equal(updated.EnvVars, []string{"FIXTURE_MODE"}) {
		t.Fatalf("wrong filters: %+v", updated)
	}
	updated = adminJSON[extensions.InstalledExtensionRecord](t, f, "extension", "config", "fixture-tap",
		"--clear-rooms", "--clear-markers", "--clear-env-vars")
	if len(updated.Rooms)+len(updated.Markers)+len(updated.EnvVars) != 0 {
		t.Fatalf("filters were not cleared: %+v", updated)
	}

	type enabledState struct {
		Enabled bool `json:"enabled"`
	}
	if !adminJSON[enabledState](t, f, "extension", "enable", "fixture-tap").Enabled {
		t.Fatal("extension was not enabled")
	}
	if adminJSON[enabledState](t, f, "extension", "disable", "fixture-tap").Enabled {
		t.Fatal("extension was not disabled")
	}
	dataDir := extensions.PackageDataDir(filepath.Join(f.Root, "state"), "fixture-tap")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	type uninstallResult struct {
		Uninstalled bool `json:"uninstalled"`
		Purged      bool `json:"purged_data"`
	}
	if result := adminJSON[uninstallResult](t, f, "extension", "uninstall", "fixture-tap"); !result.Uninstalled || result.Purged {
		t.Fatalf("unexpected uninstall result: %+v", result)
	}
	if _, err := os.Stat(dataDir); err != nil {
		t.Fatalf("extension data was discarded: %v", err)
	}
	if rec, err := store.GetRecord(t.Context(), "fixture-tap"); err != nil || rec != nil {
		t.Fatalf("package was not removed: %+v, %v", rec, err)
	}
	if installed := adminJSON[inventory](t, f, "extension", "installed"); len(installed.Packages) != 0 {
		t.Fatalf("uninstalled package still appears: %+v", installed)
	}
}

func TestExtensionCLIPauseAndDeadLettersStayScoped(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	store := extensions.NewFileExtensionStore(filepath.Join(f.Root, "state"), false)
	t.Cleanup(func() { _ = store.Close() })
	type pauseResult struct {
		Name   string `json:"name"`
		Paused bool   `json:"paused"`
	}
	for _, action := range []string{"pause", "resume"} {
		want := action == "pause"
		result := adminJSON[pauseResult](t, f, "extension", action, "fixture-tap")
		got, err := store.IsPaused(t.Context(), "fixture-tap")
		if err != nil || result.Name != "fixture-tap" || result.Paused != want || got != want {
			t.Fatalf("%s: result=%+v persisted=%t err=%v", action, result, got, err)
		}
	}
	for _, name := range []string{"fixture-tap", "other-tap"} {
		if _, err := store.AddDeadLetter(t.Context(), name, extensions.DeadLetterRecord{ID: name + "-failure"}); err != nil {
			t.Fatal(err)
		}
	}
	rows := adminJSON[[]extensions.DeadLetterRecord](t, f, "extension", "dlq", "list", "fixture-tap")
	if len(rows) != 1 || rows[0].ID != "fixture-tap-failure" {
		t.Fatalf("unexpected scoped dead letters: %+v", rows)
	}
	type purgeResult struct {
		Purged int `json:"purged"`
	}
	if result := adminJSON[purgeResult](t, f, "extension", "dlq", "purge", "fixture-tap"); result.Purged != 1 {
		t.Fatalf("unexpected purge count: %+v", result)
	}
	if items := adminJSON[[]extensions.DeadLetterRecord](t, f, "extension", "dlq", "list", "other-tap"); len(items) != 1 || items[0].ID != "other-tap-failure" {
		t.Fatalf("purge changed another extension: %+v", items)
	}
	for _, args := range [][]string{
		{"extension", "pause"}, {"extension", "config"}, {"extension", "unknown"},
		{"extension", "dlq"}, {"extension", "dlq", "purge"}, {"extension", "dlq", "invalid"},
		{"extension", "logs", "fixture-tap", "--lines", "0"},
	} {
		code, _, stderr := runCLITest(t, f.Root, f.Env, "", args...)
		if code != ExitUsage || strings.TrimSpace(stderr) == "" {
			t.Fatalf("%v did not provide a usage error: %d, %q", args, code, stderr)
		}
	}
}

func TestNatsCLIProvisionsNamespaceAndMailboxIdempotently(t *testing.T) {
	url, stop := startEmbeddedTestNats(t)
	t.Cleanup(stop)
	f := newAdminFixture(t, map[string]map[string]any{
		"local": {"type": "local"},
		"nats":  {"type": "nats", "servers": []string{url}, "namespace": "cli-admin", "provision": true},
	})
	type provisioned struct {
		Namespace string `json:"namespace"`
		Events    string `json:"event_stream"`
		Nonces    string `json:"nonce_stream"`
		Identity  string `json:"identity_bucket"`
		Protocol  string `json:"protocol_bucket"`
		Reactions string `json:"reaction_bucket"`
	}
	first := adminJSON[provisioned](t, f, "nats", "provision", "--namespace", "isolated-admin")
	if first.Namespace != "isolated-admin" || first.Events == "" || first.Nonces == "" ||
		first.Identity != natsutil.DefaultIdentityBucket || first.Protocol != natsutil.DefaultProtocolBucket ||
		first.Reactions == "" {
		t.Fatalf("unexpected namespace provisioning: %+v", first)
	}
	if again := adminJSON[provisioned](t, f, "nats", "provision", "--namespace", "isolated-admin"); again != first {
		t.Fatalf("repeat provisioning altered names: %+v", again)
	}
	type mailbox struct {
		Mailbox string `json:"mailbox"`
		Records string `json:"records"`
	}
	inbox := adminJSON[mailbox](t, f, "nats", "provision-mailbox", "reviewer")
	want := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, "reviewer")
	if inbox.Mailbox != want.Mailbox || inbox.Records != want.Records {
		t.Fatalf("wrong mailbox buckets: %+v", inbox)
	}
	if code, _, _ := runCLITest(t, f.Root, f.Env, "", "nats", "provision-mailbox"); code != ExitUsage {
		t.Fatalf("missing mailbox agent returned %d", code)
	}
}
