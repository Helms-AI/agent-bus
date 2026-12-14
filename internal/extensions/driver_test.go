package extensions

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestExtensionDriverResolutionAndSupervisionDefaults(t *testing.T) {
	ctx := context.Background()
	driver, err := ResolveRuntimeDriver(nil)
	if err != nil || driver.Kind() != "subprocess" {
		t.Fatalf("default runtime: %+v (%v)", driver, err)
	}
	if err := driver.CanRun(ctx, nil, nil); !buserr.HasCode(err, "bad_package") {
		t.Fatalf("missing package runtime check: %v", err)
	}

	for _, kind := range []string{"wasm", "oci"} {
		rec := &InstalledExtensionRecord{Manifest: ExtensionManifest{
			Type: "subprocess", Runtime: ExtensionRuntimeSpec{Kind: kind},
		}}
		driver, err := ResolveRuntimeDriver(rec)
		if err != nil || driver.Kind() != kind {
			t.Fatalf("explicit runtime %s: %+v (%v)", kind, driver, err)
		}
		if err := driver.CanRun(ctx, rec, nil); !buserr.HasCode(err, "runtime_unsupported") {
			t.Fatalf("unavailable runtime %s can-run response: %v", kind, err)
		}
		if ext, err := driver.Build(ctx, nil, rec, t.TempDir(), nil); ext != nil || !buserr.HasCode(err, "runtime_unsupported") {
			t.Fatalf("unavailable runtime %s build response: %v", kind, err)
		}
	}
	unknown := &InstalledExtensionRecord{Manifest: ExtensionManifest{Type: "unregistered"}}
	if driver, err := ResolveRuntimeDriver(unknown); driver != nil || !buserr.HasCode(err, "runtime_unsupported") {
		t.Fatalf("unknown runtime: %+v (%v)", driver, err)
	}

	defaults := EffectiveSupervision(nil)
	if defaults.RestartPolicy != "permanent" || defaults.MaxRestartsPerMinute != 5 ||
		defaults.HealthIntervalSeconds != 30 || defaults.Network != "default" || defaults.MemoryMB != 0 {
		t.Fatalf("unexpected supervision defaults: %+v", defaults)
	}
	invalid := &InstalledExtensionRecord{Manifest: ExtensionManifest{Supervision: &ExtensionSupervisionSpec{
		RestartPolicy: "other", MaxRestartsPerMinute: -1, HealthIntervalSeconds: -1, Network: "other", MemoryMB: -1,
	}}}
	if got := EffectiveSupervision(invalid); got != defaults {
		t.Fatalf("invalid overrides replaced defaults: %+v", got)
	}
	configured := ExtensionSupervisionSpec{
		RestartPolicy: "transient", MaxRestartsPerMinute: 2, HealthIntervalSeconds: 15, Network: "none", MemoryMB: 256,
	}
	rec := &InstalledExtensionRecord{Manifest: ExtensionManifest{Supervision: &configured}}
	if got := EffectiveSupervision(rec); got != configured {
		t.Fatalf("configured overrides did not survive: %+v", got)
	}
}

func TestExtensionSubprocessOptionsKeepPinnedEntrypointAndScopedOverrides(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store := NewFilePackageStore(root)
	rec, archive := packageStoreFixture(t, "runtime-review", "1.0.0", testNodeWorkerScript)
	rec.Manifest.Runtime.Args = []string{"--location", "${EXTENSION_DATA_DIR}", "${EXTENSION_DIR}"}
	rec.Manifest.DefaultFilters.Rooms = []string{"review"}
	rec.Manifest.DefaultFilters.Markers = []string{"QUESTION"}
	rec.Manifest.EnvVars = []string{"FIXTURE_WORKER_MODE"}
	rec.Manifest.Capabilities.Tap = true
	env := map[string]string{"HOME": t.TempDir()}

	if err := store.PutPackage(ctx, rec, archive); err != nil {
		t.Fatal(err)
	}
	driver := SubprocessDriver{}
	extension, err := driver.Build(ctx, store, rec, root, env)
	if err != nil || extension.Name() != rec.Name {
		t.Fatalf("could not hydrate and build the pinned extension: %v", err)
	}
	opts, err := BuildSubprocessOptionsFromRecord(rec, root, env)
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(opts.Cwd, filepath.FromSlash(rec.Manifest.Runtime.Entrypoint))
	if opts.SHA256File != entry || opts.SHA256 != rec.EntrypointSHA256 ||
		!slices.Equal(opts.Args, []string{entry, "--location", PackageDataDir(root, rec.Name), opts.Cwd}) {
		t.Fatalf("runtime options lost the pinned entrypoint or scoped paths: %+v", opts)
	}
	if !slices.Equal(opts.Rooms, []string{"review"}) || !slices.Equal(opts.Markers, []string{"QUESTION"}) ||
		!slices.Equal(opts.EnvVars, []string{"FIXTURE_WORKER_MODE"}) {
		t.Fatalf("manifest defaults were not applied: %+v", opts)
	}

	rec.Manifest.Runtime.Args = []string{"--no-warnings", "${EXTENSION_ENTRYPOINT}"}
	rec.Rooms, rec.Markers, rec.EnvVars = []string{}, []string{"ANSWER"}, []string{}
	opts, err = BuildSubprocessOptionsFromRecord(rec, root, env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(opts.Args, []string{"--no-warnings", entry}) ||
		opts.Rooms == nil || len(opts.Rooms) != 0 || opts.EnvVars == nil || len(opts.EnvVars) != 0 ||
		!slices.Equal(opts.Markers, []string{"ANSWER"}) {
		t.Fatalf("explicit entrypoint or filter overrides were lost: %+v", opts)
	}
}
