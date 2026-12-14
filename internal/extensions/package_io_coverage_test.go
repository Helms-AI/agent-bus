package extensions

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// Decorate a real JetStream store so a single operation can fail after the
// connection, bucket lookup and preceding operations all succeeded.
type packageIOJetStream struct {
	nats.JetStreamContext
	registry nats.KeyValue
	blobs    nats.ObjectStore
}

func (j packageIOJetStream) KeyValue(bucket string) (nats.KeyValue, error) {
	if j.registry != nil {
		return j.registry, nil
	}
	return j.JetStreamContext.KeyValue(bucket)
}
func (j packageIOJetStream) ObjectStore(bucket string) (nats.ObjectStore, error) {
	if j.blobs != nil {
		return j.blobs, nil
	}
	return j.JetStreamContext.ObjectStore(bucket)
}

type packageIOBlobFailure struct{ nats.ObjectStore }

func (packageIOBlobFailure) PutBytes(string, []byte, ...nats.ObjectOpt) (*nats.ObjectInfo, error) {
	return nil, io.ErrClosedPipe
}
func (packageIOBlobFailure) GetBytes(string, ...nats.GetObjectOpt) ([]byte, error) {
	return nil, io.ErrUnexpectedEOF
}
func (packageIOBlobFailure) Delete(string) error { return io.ErrClosedPipe }

type packageIOReadFailure struct {
	nats.KeyValue
	failure error
}

func (r packageIOReadFailure) Get(string) (nats.KeyValueEntry, error) { return nil, r.failure }

type packageIOWriteFailure struct {
	nats.KeyValue
	updates int
}

func (*packageIOWriteFailure) Put(string, []byte) (uint64, error) { return 0, io.ErrClosedPipe }
func (w *packageIOWriteFailure) Update(string, []byte, uint64) (uint64, error) {
	w.updates++
	return 0, io.ErrClosedPipe
}
func (*packageIOWriteFailure) Purge(string, ...nats.DeleteOpt) error { return io.ErrClosedPipe }

func TestPackageCoverageJetStreamIO(t *testing.T) {
	ctx := t.Context()
	_, err := NewNatsPackageStore(ctx, natsutil.ClientConfig{Servers: []string{"nats://%"}}, nil)
	requirePackageCode(t, err, "network")
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(10 * time.Second) {
		t.Fatal("broker not ready")
	}
	cfg := natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "package-io"}
	owner, err := NewNatsPackageStore(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	first, archive := packageStoreFixture(t, "feed", "1.0.0", "// first")
	next, update := packageStoreFixture(t, "feed", "2.0.0", "// next")
	if err := owner.PutPackage(ctx, first, archive); err != nil {
		t.Fatal(err)
	}
	kv, err := owner.js.KV(owner.registryBucket, false)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := owner.js.ObjectStore(owner.blobsBucket, false)
	if err != nil {
		t.Fatal(err)
	}
	faultStore := func(registry nats.KeyValue, objects nats.ObjectStore) *NatsPackageStore {
		t.Helper()
		transport := packageIOJetStream{JetStreamContext: owner.js.JS, registry: registry, blobs: objects}
		client := &natsutil.JSClient{Conn: owner.js.Conn, JS: transport, Timeout: owner.js.Timeout}
		store, err := NewNatsPackageStoreWithClient(client, cfg.Namespace)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}

	t.Run("blob write cannot publish the registry first", func(t *testing.T) {
		store := faultStore(nil, packageIOBlobFailure{blobs})
		requirePackageCode(t, store.PutPackage(ctx, next, update), "network")
		_, err := store.GetBlob(ctx, first.BlobKey)
		requirePackageCode(t, err, "network")
		requirePackageCode(t, store.DeleteBlob(ctx, first.BlobKey), "network")
		_, err = owner.GetBlob(ctx, next.BlobKey)
		requirePackageCode(t, err, "not_found")
	})
	t.Run("read failures differ from records disappearing during a list", func(t *testing.T) {
		store := faultStore(packageIOReadFailure{kv, io.ErrUnexpectedEOF}, nil)
		_, err := store.GetRecord(ctx, first.Name)
		requirePackageCode(t, err, "network")
		_, err = store.SetEnabled(ctx, first.Name, false)
		requirePackageCode(t, err, "network")
		_, err = store.ListRecords(ctx)
		requirePackageCode(t, err, "network")
		missing := faultStore(packageIOReadFailure{kv, nats.ErrKeyNotFound}, nil)
		list, err := missing.ListRecords(ctx)
		if err != nil || len(list) != 0 {
			t.Fatalf("deleted item should be omitted: %v %v", list, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = owner.ListRecords(canceled)
		requirePackageCode(t, err, "network")
	})
	t.Run("failed write retains the prior release", func(t *testing.T) {
		failures := &packageIOWriteFailure{KeyValue: kv}
		store := faultStore(failures, nil)
		requirePackageCode(t, store.PutPackage(ctx, next, update), "network")
		_, err := store.UpdateRecord(ctx, next)
		requirePackageCode(t, err, "network")
		_, err = store.SetEnabled(ctx, first.Name, false)
		requirePackageCode(t, err, "network")
		if failures.updates != 1 {
			t.Fatalf("retried non-conflict error %d times", failures.updates)
		}
		requirePackageCode(t, store.DeletePackage(ctx, first.Name), "network")
	})
	current, err := owner.GetRecord(ctx, first.Name)
	if err != nil || current == nil || !current.Enabled || current.BlobKey != first.BlobKey {
		t.Fatalf("lost installed record: %+v %v", current, err)
	}
	got, err := owner.GetBlob(ctx, current.BlobKey)
	if err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("lost original archive: %v", err)
	}
	if err := owner.DeletePackage(ctx, first.Name); err != nil {
		t.Fatal(err)
	}
}

func TestPackageCoveragePartialFiles(t *testing.T) {
	dir := t.TempDir()
	rec, archive := packageStoreFixture(t, "review", "1.0.0", "// ready")
	store := NewFilePackageStore(dir)
	if err := store.PutPackage(t.Context(), rec, archive); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("not-yet-written", filepath.Join(store.regDir(), "incomplete.json")); err != nil {
		t.Fatal(err)
	}
	found, err := store.ListRecords(t.Context())
	if err != nil || len(found) != 1 || found[0].Name != rec.Name {
		t.Fatalf("lost healthy registry entry: %v %v", found, err)
	}
	if record, err := store.GetRecord(t.Context(), "bad name"); err != nil || record != nil {
		t.Fatalf("invalid file lookup: %v %v", record, err)
	}

	install := PackageInstallDir(dir, rec.Name, rec.Version, rec.TarballSHA256)
	if err := ExtractAndVerifyPackage(archive, &rec.Manifest, install); err != nil {
		t.Fatal(err)
	}
	var invalid bytes.Buffer
	gz := gzip.NewWriter(&invalid)
	if _, err := gz.Write([]byte("truncated tar header")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	candidate := rec.Manifest
	candidate.Artifact.SHA256 = shaHex(invalid.Bytes())
	requirePackageCode(t, ExtractAndVerifyPackage(invalid.Bytes(), &candidate, install), "bad_package")
	pruneSupersededPackageDirs(dir, "", nil)
	pruneSupersededPackageDirs(dir, "uninstalled", nil)
	if err := VerifyUnpackedPackage(install, &rec.Manifest); err != nil {
		t.Fatalf("unrelated cleanup changed current install: %v", err)
	}
}

func TestPackageCoveragePackLocation(t *testing.T) {
	root := t.TempDir()
	workspace, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	source := filepath.Join(root, "worker")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	writePackFixture(t, source, "extension.template.json", sampleTemplate)
	writePackFixture(t, source, "main.mts", "// ready")
	writePackFixture(t, root, "occupied", "existing")
	_, err = PackExtension(PackOptions{Source: source, Output: filepath.Join(root, "occupied", "release")})
	if err == nil {
		t.Fatal("accepted a file as the parent directory")
	}
	if got := string(readPackFixture(t, root, "occupied")); got != "existing" {
		t.Fatal("changed existing output file")
	}
	_, err = PackExtension(PackOptions{Source: "worker", Workspace: workspace, Output: strings.Repeat("x", 300)})
	if err == nil {
		t.Fatal("accepted output longer than a filesystem component")
	}
	if err := writeFileAtomicPrivate(filepath.Join(root, "absent", "record.json"), nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing destination: %v", err)
	}
}
