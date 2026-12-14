package extensions

import (
	"archive/tar"
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestPackageCoverageFirstInstallAndRefresh(t *testing.T) {
	ctx := t.Context()
	state := t.TempDir()
	store := NewFilePackageStore(state)
	manager := PackageManager{Store: store, StateDir: state}
	record, archive := packageStoreFixture(t, "metrics", "1.0.0", "// count")
	record.Manifest.Runtime.Command = packageVersionFixture(t, "1.2.3")
	release := packageReleaseFixture(t, record.Manifest, archive)
	opts := InstallPackageOptions{HTTPClient: &http.Client{Transport: release}, Env: packageCoverageEnv(), EnabledSet: true, Enabled: false}
	first, err := manager.Upgrade(ctx, "example/metrics", opts)
	if err != nil {
		t.Fatal(err)
	}
	if first.Record.Enabled || first.Record.PreviousBlobKey != "" {
		t.Fatalf("unexpected fresh install: %+v", first.Record)
	}

	// Refreshes of imported records without installation timestamps should repair
	// the metadata without creating a self-referencing rollback target.
	if key := PackageBlobKey(record.Name, record.Version, record.TarballSHA256[:12]); key != first.Record.BlobKey {
		t.Fatalf("digest prefix resolved to %q, expected %q", key, first.Record.BlobKey)
	}
	first.Record.InstalledAt = ""
	if _, err := store.UpdateRecord(ctx, first.Record); err != nil {
		t.Fatal(err)
	}
	opts.EnabledSet = false
	restored, err := manager.Upgrade(ctx, first.Record.Name, opts)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Record.Enabled || restored.Record.InstalledAt == "" || restored.Record.PreviousBlobKey != "" || restored.Record.BlobKey != first.Record.BlobKey {
		t.Fatalf("refresh changed identity or enablement: %+v", restored.Record)
	}
	if got, err := store.GetBlob(ctx, first.Record.BlobKey); err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("refresh lost archive: %v", err)
	}
}

func TestPackageCoverageInterruptedRegistrySwap(t *testing.T) {
	ctx := t.Context()
	store := NewFilePackageStore(t.TempDir())
	record, archive := packageStoreFixture(t, "worker", "1.0.0", "// ready")
	if err := store.PutPackage(ctx, record, archive); err != nil {
		t.Fatal(err)
	}
	saved := store.regDir() + ".saved"
	_, err := store.MutateRecord(ctx, record.Name, func(current *InstalledExtensionRecord) error {
		current.Enabled = false
		return os.Rename(store.regDir(), saved)
	})
	requirePackageCode(t, err, "io")
	if err := os.Rename(saved, store.regDir()); err != nil {
		t.Fatal(err)
	}
	current, err := store.GetRecord(ctx, record.Name)
	if err != nil || current == nil || !current.Enabled {
		t.Fatalf("partial mutation visible: %+v %v", current, err)
	}
}

func TestPackageCoverageArchiveMetadataAndStaging(t *testing.T) {
	record, archive := packageStoreFixture(t, "worker", "1.0.0", "")
	t.Run("archive with global metadata", func(t *testing.T) {
		data := packageCoverageArchive(t, tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "release"}},
			tar.Header{Name: record.Manifest.Runtime.Entrypoint, Mode: 0644, Typeflag: tar.TypeReg})
		manifest := record.Manifest
		manifest.Artifact.SHA256 = shaHex(data)
		dest := filepath.Join(t.TempDir(), "release")
		if err := ExtractAndVerifyPackage(data, &manifest, dest); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dest)
		if err != nil || len(entries) != 1 || entries[0].Name() != "scripts" {
			t.Fatalf("pax metadata appeared as a file: %v %v", entries, err)
		}
	})
	// The temporary filename uses 18 extra bytes and the stale backup uses 20.
	// At 237 bytes only staging fits the 255-byte filesystem component limit.
	for _, n := range []int{237, 250} {
		dir := t.TempDir()
		dest := filepath.Join(dir, strings.Repeat("x", n))
		if err := os.Mkdir(dest, 0700); err != nil {
			t.Fatal(err)
		}
		writePackFixture(t, dest, "marker", "previous")
		requirePackageCode(t, ExtractAndVerifyPackage(archive, &record.Manifest, dest), "io")
		if got := string(readPackFixture(t, dest, "marker")); got != "previous" {
			t.Fatal("failed installation replaced prior package")
		}
		contents, err := os.ReadDir(dir)
		if err != nil || len(contents) != 1 {
			t.Fatalf("left staging files: %v %v", contents, err)
		}
	}
}

func TestPackageCoverageReleaseTransportEdges(t *testing.T) {
	record, archive := packageStoreFixture(t, "worker", "1.0.0", "// ready")
	release := packageReleaseFixture(t, record.Manifest, archive)
	opts := FetchPackageOptions{Repository: "example/worker", Env: packageCoverageEnv(), HTTPClient: &http.Client{Transport: release}, APIBaseURL: "https://%"}
	_, err := FetchGitHubReleasePackage(t.Context(), opts)
	requirePackageCode(t, err, "invalid_url")
	if len(release.paths) != 0 {
		t.Fatalf("invalid endpoint reached transport: %v", release.paths)
	}
	opts.APIBaseURL = ""
	release.status["release"] = http.StatusEarlyHints
	_, err = FetchGitHubReleasePackage(t.Context(), opts)
	requirePackageCode(t, err, "network")
	if len(release.paths) != 1 {
		t.Fatal("an informational response triggered asset downloads")
	}
}

func TestPackageCoverageServiceEnvironment(t *testing.T) {
	// A service started with neither variable should still search the explicitly supplied directories.
	runtime := packageVersionFixture(t, "v1.2.3")
	t.Setenv("HOME", "")
	t.Setenv("PATH", "")
	got, err := ResolveRuntimeCommand(filepath.Base(runtime), map[string]string{"PATH": filepath.Dir(runtime)})
	if err != nil || got != runtime {
		t.Fatalf("service runtime: %q %v", got, err)
	}
}

func TestPackageCoverageBrokerErrors(t *testing.T) {
	for _, tc := range []struct {
		cause             error
		missing, conflict bool
	}{
		{nil, false, false},
		{nats.ErrBucketNotFound, true, false},
		{nats.ErrKeyExists, false, true},
		{io.ErrUnexpectedEOF, false, false},
	} {
		if isNatsCASConflict(tc.cause) != tc.conflict || isNatsBucketNotFound(tc.cause) != tc.missing {
			t.Errorf("wrong missing-bucket or retry classification for %v", tc.cause)
		}
	}
}

// Keep the object store online while the registry becomes unavailable.
type packageEdgeRegistry struct {
	nats.JetStreamContext
	availableLookups int
}

func (j *packageEdgeRegistry) KeyValue(bucket string) (nats.KeyValue, error) {
	if j.availableLookups == 0 {
		return nil, io.ErrClosedPipe
	}
	j.availableLookups--
	return j.JetStreamContext.KeyValue(bucket)
}
func (*packageEdgeRegistry) CreateKeyValue(*nats.KeyValueConfig) (nats.KeyValue, error) {
	return nil, io.ErrClosedPipe
}

func TestPackageCoverageBucketLifecycle(t *testing.T) {
	ctx := t.Context()
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(10 * time.Second) {
		t.Fatal("broker not ready")
	}
	cfg := natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "package-edge"}
	owner, err := NewNatsPackageStore(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })

	record, archive := packageStoreFixture(t, "feed", "1.0.0", "// ready")
	// A restored registry can precede provisioning of the archive bucket.
	if _, err := owner.UpdateRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := owner.DeletePackage(ctx, record.Name); err != nil {
		t.Fatal(err)
	}
	if got, err := owner.GetRecord(ctx, record.Name); err != nil || got != nil {
		t.Fatalf("orphan record was not deleted: %+v %v", got, err)
	}

	fault := &packageEdgeRegistry{JetStreamContext: owner.js.JS}
	client := &natsutil.JSClient{Conn: owner.js.Conn, JS: fault, Timeout: owner.js.Timeout}
	store, err := NewNatsPackageStoreWithClient(client, cfg.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	requirePackageCode(t, store.PutPackage(ctx, record, archive), "network")
	got, err := owner.GetBlob(ctx, record.BlobKey)
	if err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("archive was not written first: %v", err)
	}
	if current, err := owner.GetRecord(ctx, record.Name); err != nil || current != nil {
		t.Fatalf("unexpected registry publish: %+v %v", current, err)
	}
	if _, err := owner.UpdateRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	fault.availableLookups = 1
	requirePackageCode(t, store.DeletePackage(ctx, record.Name), "network")
	if current, err := owner.GetRecord(ctx, record.Name); err != nil || current == nil {
		t.Fatalf("failed delete removed the record: %v", err)
	}
	if _, err := owner.GetBlob(ctx, record.BlobKey); err != nil {
		t.Fatalf("failed delete removed the archive: %v", err)
	}

	// Retain a valid handle to emulate a registry removed between lookup and listing.
	kv, err := owner.js.KV(owner.registryBucket, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.js.JS.DeleteKeyValue(owner.registryBucket); err != nil {
		t.Fatal(err)
	}
	client.JS = packageIOJetStream{JetStreamContext: owner.js.JS, registry: kv}
	list, err := store.ListRecords(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("stale registry should list as empty: %v %v", list, err)
	}
}
