package extensions

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func packageStoreFixture(t *testing.T, name, version, script string) (*InstalledExtensionRecord, []byte) {
	t.Helper()
	const entrypoint = "scripts/worker.mjs"
	data := buildTestTarGz(t, map[string][]byte{entrypoint: []byte(script)}, nil)
	digest, entryDigest := shaHex(data), shaHex([]byte(script))
	record := &InstalledExtensionRecord{
		SchemaVersion: 1, Name: name, Version: version, Enabled: true, Mode: ModeTap,
		BlobKey: PackageBlobKey(name, version, digest), TarballSHA256: digest, EntrypointSHA256: entryDigest,
		Manifest: ExtensionManifest{
			SchemaVersion: 1, Name: name, Version: version, ProtocolVersion: SubprocessProtocolVersion,
			Type: "subprocess", DefaultMode: ModeTap,
			Runtime: ExtensionRuntimeSpec{Command: "node", Entrypoint: entrypoint},
			Artifact: ExtensionArtifactSpec{
				Filename: name + "-v" + version + ".tar.gz", SHA256: digest, EntrypointSHA256: entryDigest,
			},
		},
	}
	return record, data
}

type transactionalPackageStore interface {
	PackageStore
	casRecordStore
}

func TestExtensionPackageStoreLifecycleParity(t *testing.T) {
	for _, backend := range []struct {
		name string
		open func(*testing.T) transactionalPackageStore
	}{
		{name: "filesystem", open: func(t *testing.T) transactionalPackageStore {
			return NewFilePackageStore(t.TempDir())
		}},
		{name: "JetStream", open: func(t *testing.T) transactionalPackageStore {
			server, err := natsserver.NewServer(&natsserver.Options{
				Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			go server.Start()
			t.Cleanup(server.Shutdown)
			if !server.ReadyForConnections(10 * time.Second) {
				t.Fatal("test broker failed to start")
			}
			store, err := NewNatsPackageStore(context.Background(), natsutil.ClientConfig{
				Servers: []string{server.ClientURL()}, Namespace: "extension-store-review",
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			return store
		}},
	} {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.open(t)
			v1, archive1 := packageStoreFixture(t, "room-audit", "1.0.0", "console.log('ready');")
			v2, archive2 := packageStoreFixture(t, "room-audit", "1.1.0", "console.log('running');")
			other, otherArchive := packageStoreFixture(t, "side-tap", "1.0.0", "console.log('listening');")
			v2.PreviousBlobKey = v1.BlobKey

			if list, err := store.ListRecords(ctx); err != nil || len(list) != 0 {
				t.Fatalf("new store contains records: %+v (%v)", list, err)
			}
			if err := store.DeletePackage(ctx, v2.Name); !buserr.HasCode(err, "not_found") {
				t.Fatalf("deleting missing package returned %v", err)
			}
			if err := store.DeleteBlob(ctx, v1.BlobKey); err != nil {
				t.Fatalf("deleting missing blob should be idempotent: %v", err)
			}
			if err := store.PutPackage(ctx, v1, archive2); err == nil {
				t.Fatal("store accepted archive with wrong digest")
			}
			if record, err := store.GetRecord(ctx, v1.Name); err != nil || record != nil {
				t.Fatalf("failed digest check left a registry entry: %+v (%v)", record, err)
			}

			for _, fixture := range []struct {
				record  *InstalledExtensionRecord
				archive []byte
			}{{other, otherArchive}, {v1, archive1}, {v2, archive2}} {
				if err := store.PutPackage(ctx, fixture.record, fixture.archive); err != nil {
					t.Fatal(err)
				}
			}
			list, err := store.ListRecords(ctx)
			if err != nil || len(list) != 2 || list[0].Name != v2.Name || list[0].Version != v2.Version || list[1].Name != other.Name {
				t.Fatalf("latest records were not listed in name order: %+v (%v)", list, err)
			}
			for _, fixture := range []struct {
				key     string
				archive []byte
			}{{v1.BlobKey, archive1}, {v2.BlobKey, archive2}} {
				archive, err := store.GetBlob(ctx, fixture.key)
				if err != nil || !bytes.Equal(archive, fixture.archive) {
					t.Fatalf("archive differs from stored bytes: %v", err)
				}
			}
			disabled, err := store.SetEnabled(ctx, v2.Name, false)
			if err != nil || disabled.Enabled || disabled.BlobKey != v2.BlobKey || disabled.PreviousBlobKey != v1.BlobKey {
				t.Fatalf("disable should preserve both archive references: %+v (%v)", disabled, err)
			}

			rejected := errors.New("fixture mutation rejected")
			_, err = store.MutateRecord(ctx, v2.Name, func(record *InstalledExtensionRecord) error {
				record.Enabled = true
				return rejected
			})
			if !errors.Is(err, rejected) {
				t.Fatalf("mutation callback error changed: %v", err)
			}
			persisted, err := store.GetRecord(ctx, v2.Name)
			if err != nil || persisted.Enabled {
				t.Fatalf("rejected mutation changed persisted state: %+v (%v)", persisted, err)
			}

			if err := store.DeletePackage(ctx, v2.Name); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{v2.BlobKey, v1.BlobKey} {
				if archive, err := store.GetBlob(ctx, key); archive != nil || !buserr.HasCode(err, "not_found") {
					t.Fatalf("uninstall retained an archive: %v", err)
				}
			}
			list, err = store.ListRecords(ctx)
			if err != nil || len(list) != 1 || list[0].Name != other.Name {
				t.Fatalf("uninstall did not preserve the unrelated record: %+v (%v)", list, err)
			}
			archive, err := store.GetBlob(ctx, other.BlobKey)
			if err != nil || !bytes.Equal(archive, otherArchive) {
				t.Fatalf("uninstall affected the unrelated archive: %v", err)
			}
		})
	}
}
