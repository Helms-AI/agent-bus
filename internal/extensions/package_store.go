package extensions

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// PackageStore persists installed extension records and verified release tarballs.
// Strategy implementations back onto NATS JetStream KV + Object Store (`NatsPackageStore`)
// or zero-daemon local filesystem storage (`FilePackageStore`).
type PackageStore interface {
	Backend() string
	Buckets() (registry, blobs string)
	PutPackage(ctx context.Context, rec *InstalledExtensionRecord, tarGz []byte) error
	GetRecord(ctx context.Context, name string) (*InstalledExtensionRecord, error)
	ListRecords(ctx context.Context) ([]*InstalledExtensionRecord, error)
	GetBlob(ctx context.Context, blobKey string) ([]byte, error)
	DeleteBlob(ctx context.Context, blobKey string) error
	DeletePackage(ctx context.Context, name string) error
	SetEnabled(ctx context.Context, name string, enabled bool) (*InstalledExtensionRecord, error)
	UpdateRecord(ctx context.Context, rec *InstalledExtensionRecord) (*InstalledExtensionRecord, error)
	Close() error
}

// casRecordStore is optionally implemented by PackageStore backends supporting
// compare-and-swap / serialized atomic read-modify-write mutations.
type casRecordStore interface {
	MutateRecord(ctx context.Context, name string, mutate func(*InstalledExtensionRecord) error) (*InstalledExtensionRecord, error)
}

const maxRecordCASAttempts = 8

// NatsPackageStore stores installed extension manifests in JetStream KV (`ABEXT_REGISTRY_<ns>`)
// and verified release tarballs in JetStream Object Store (`ABEXT_BLOBS_<ns>`).
type NatsPackageStore struct {
	js                  *natsutil.JSClient
	ownsClient          bool
	registryBucket      string
	blobsBucket         string
	testBeforeCASUpdate func()
}

// NewNatsPackageStore connects to NATS JetStream and configures the extension package buckets.
func NewNatsPackageStore(ctx context.Context, cfg natsutil.ClientConfig, env map[string]string) (*NatsPackageStore, error) {
	buckets, err := natsutil.ExtensionPackageBuckets(cfg.Namespace)
	if err != nil {
		return nil, err
	}
	js, err := natsutil.OpenJetStream(ctx, cfg, env)
	if err != nil {
		return nil, err
	}
	return &NatsPackageStore{
		js:             js,
		ownsClient:     true,
		registryBucket: buckets.Registry,
		blobsBucket:    buckets.Blobs,
	}, nil
}

// NewNatsPackageStoreWithClient wraps an existing pooled JSClient without taking ownership.
func NewNatsPackageStoreWithClient(js *natsutil.JSClient, namespace string) (*NatsPackageStore, error) {
	buckets, err := natsutil.ExtensionPackageBuckets(namespace)
	if err != nil {
		return nil, err
	}
	return &NatsPackageStore{
		js:             js,
		ownsClient:     false,
		registryBucket: buckets.Registry,
		blobsBucket:    buckets.Blobs,
	}, nil
}

func (s *NatsPackageStore) Backend() string                  { return "nats-jetstream" }
func (s *NatsPackageStore) Buckets() (string, string)        { return s.registryBucket, s.blobsBucket }
func (s *NatsPackageStore) Close() error {
	if s.ownsClient && s.js != nil {
		s.js.Close()
		s.js = nil
	}
	return nil
}

func isNatsBucketNotFound(err error) bool {
	if err == nil {
		return false
	}
	return stderrors.Is(err, nats.ErrBucketNotFound) ||
		stderrors.Is(err, nats.ErrStreamNotFound) ||
		strings.Contains(strings.ToLower(err.Error()), "bucket not found") ||
		strings.Contains(strings.ToLower(err.Error()), "stream not found")
}

func isNatsCASConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return stderrors.Is(err, nats.ErrKeyExists) ||
		strings.Contains(msg, "wrong last sequence") ||
		strings.Contains(msg, "key exists") ||
		strings.Contains(msg, "10071")
}

func (s *NatsPackageStore) PutPackage(_ context.Context, rec *InstalledExtensionRecord, tarGz []byte) error {
	if err := validateInstalledRecord(rec); err != nil {
		return err
	}
	if err := verifyBytesSHA256(tarGz, rec.TarballSHA256, rec.BlobKey); err != nil {
		return err
	}
	// Write blob FIRST so JetStream KV never exposes a dangling record without its archive.
	obj, err := s.js.ObjectStore(s.blobsBucket, true)
	if err != nil {
		return err
	}
	if _, err := obj.PutBytes(rec.BlobKey, tarGz); err != nil {
		return buserr.Wrap("network", "store extension tarball in JetStream Object Store", err)
	}
	kv, err := s.js.KV(s.registryBucket, true)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := kv.Put(rec.Name, raw); err != nil {
		return buserr.Wrap("network", "store extension manifest in JetStream KV", err)
	}
	return nil
}

func (s *NatsPackageStore) GetRecord(_ context.Context, name string) (*InstalledExtensionRecord, error) {
	if !extPackageNameRe.MatchString(name) {
		return nil, buserr.New("not_found", "unknown installed extension "+name)
	}
	kv, err := s.js.KV(s.registryBucket, false)
	if err != nil {
		if isNatsBucketNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	ent, err := kv.Get(name)
	if err != nil {
		if stderrors.Is(err, nats.ErrKeyNotFound) {
			return nil, nil
		}
		return nil, buserr.Wrap("network", "read extension record", err)
	}
	var rec InstalledExtensionRecord
	if err := json.Unmarshal(ent.Value(), &rec); err != nil {
		return nil, buserr.Wrap("bad_package", "decode extension record", err)
	}
	if err := validateInstalledRecord(&rec); err != nil {
		return nil, err
	}
	if rec.Name != name {
		return nil, buserr.New("bad_package", fmt.Sprintf("extension record name %q does not match registry key %q", rec.Name, name))
	}
	return &rec, nil
}

func (s *NatsPackageStore) ListRecords(ctx context.Context) ([]*InstalledExtensionRecord, error) {
	kv, err := s.js.KV(s.registryBucket, false)
	if err != nil {
		if isNatsBucketNotFound(err) {
			return []*InstalledExtensionRecord{}, nil
		}
		return nil, err
	}
	keys, err := s.js.ListKVKeys(ctx, s.registryBucket, "")
	if err != nil {
		if isNatsBucketNotFound(err) {
			return []*InstalledExtensionRecord{}, nil
		}
		return nil, err
	}
	sort.Strings(keys)
	out := make([]*InstalledExtensionRecord, 0, len(keys))
	for _, k := range keys {
		if !extPackageNameRe.MatchString(k) {
			continue
		}
		ent, gErr := kv.Get(k)
		if gErr != nil {
			if stderrors.Is(gErr, nats.ErrKeyNotFound) {
				continue
			}
			return nil, buserr.Wrap("network", "read extension record "+k, gErr)
		}
		var rec InstalledExtensionRecord
		if uErr := json.Unmarshal(ent.Value(), &rec); uErr == nil && rec.Name == k && validateInstalledRecord(&rec) == nil {
			out = append(out, &rec)
		}
	}
	return out, nil
}

func (s *NatsPackageStore) GetBlob(_ context.Context, blobKey string) ([]byte, error) {
	if err := validateBlobKey(blobKey); err != nil {
		return nil, err
	}
	obj, err := s.js.ObjectStore(s.blobsBucket, false)
	if err != nil {
		return nil, err
	}
	data, err := obj.GetBytes(blobKey)
	if err != nil {
		if stderrors.Is(err, nats.ErrObjectNotFound) {
			return nil, buserr.New("not_found", fmt.Sprintf("extension archive blob %q not found in JetStream Object Store", blobKey))
		}
		return nil, buserr.Wrap("network", "fetch extension archive blob from JetStream Object Store", err)
	}
	return data, nil
}

func (s *NatsPackageStore) DeleteBlob(_ context.Context, blobKey string) error {
	if strings.TrimSpace(blobKey) == "" {
		return nil
	}
	if err := validateBlobKey(blobKey); err != nil {
		return err
	}
	obj, err := s.js.ObjectStore(s.blobsBucket, false)
	if err != nil {
		if isNatsBucketNotFound(err) {
			return nil
		}
		return err
	}
	if err := obj.Delete(blobKey); err != nil && !stderrors.Is(err, nats.ErrObjectNotFound) {
		return buserr.Wrap("network", "delete extension archive blob from JetStream Object Store", err)
	}
	return nil
}

func (s *NatsPackageStore) DeletePackage(ctx context.Context, name string) error {
	rec, err := s.GetRecord(ctx, name)
	if err != nil {
		return err
	}
	if rec == nil {
		return buserr.New("not_found", "extension "+name+" is not installed")
	}
	kv, err := s.js.KV(s.registryBucket, false)
	if err != nil {
		return err
	}
	if err := kv.Purge(name); err != nil && !stderrors.Is(err, nats.ErrKeyNotFound) {
		return buserr.Wrap("network", "delete extension record", err)
	}
	if obj, oErr := s.js.ObjectStore(s.blobsBucket, false); oErr == nil {
		if rec.BlobKey != "" {
			_ = obj.Delete(rec.BlobKey)
		}
		if rec.PreviousBlobKey != "" && rec.PreviousBlobKey != rec.BlobKey {
			_ = obj.Delete(rec.PreviousBlobKey)
		}
	}
	return nil
}

// MutateRecord atomically modifies an installed extension record using JetStream KV CAS
// (`kv.Update` with the observed entry revision) and bounded conflict retries.
func (s *NatsPackageStore) MutateRecord(ctx context.Context, name string, mutate func(*InstalledExtensionRecord) error) (*InstalledExtensionRecord, error) {
	if !extPackageNameRe.MatchString(name) {
		return nil, buserr.New("not_found", "unknown installed extension "+name)
	}
	kv, err := s.js.KV(s.registryBucket, false)
	if err != nil {
		if isNatsBucketNotFound(err) {
			return nil, buserr.New("not_found", "extension "+name+" is not installed")
		}
		return nil, err
	}
	var lastConflict error
	for attempt := 0; attempt < maxRecordCASAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, buserr.Wrap("aborted", "mutate extension record canceled", err)
		}
		ent, err := kv.Get(name)
		if err != nil {
			if stderrors.Is(err, nats.ErrKeyNotFound) {
				return nil, buserr.New("not_found", "extension "+name+" is not installed")
			}
			return nil, buserr.Wrap("network", "read extension record", err)
		}
		var rec InstalledExtensionRecord
		if err := json.Unmarshal(ent.Value(), &rec); err != nil {
			return nil, buserr.Wrap("bad_package", "decode extension record", err)
		}
		if err := validateInstalledRecord(&rec); err != nil {
			return nil, err
		}
		if rec.Name != name {
			return nil, buserr.New("bad_package", fmt.Sprintf("extension record name %q does not match registry key %q", rec.Name, name))
		}
		if err := mutate(&rec); err != nil {
			return nil, err
		}
		if err := validateInstalledRecord(&rec); err != nil {
			return nil, err
		}
		if rec.Name != name {
			return nil, buserr.New("bad_package", fmt.Sprintf("extension record name %q cannot be renamed from %q", rec.Name, name))
		}
		rec.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		raw, err := json.Marshal(&rec)
		if err != nil {
			return nil, err
		}
		if hook := s.testBeforeCASUpdate; hook != nil {
			hook()
		}
		if _, err := kv.Update(name, raw, ent.Revision()); err != nil {
			if isNatsCASConflict(err) {
				lastConflict = err
				continue
			}
			return nil, buserr.Wrap("network", "update extension record", err)
		}
		return &rec, nil
	}
	return nil, buserr.Wrap("conflict", "concurrent modification updating extension record "+name, lastConflict)
}

func (s *NatsPackageStore) SetEnabled(ctx context.Context, name string, enabled bool) (*InstalledExtensionRecord, error) {
	return s.MutateRecord(ctx, name, func(rec *InstalledExtensionRecord) error {
		rec.Enabled = enabled
		return nil
	})
}

func (s *NatsPackageStore) UpdateRecord(_ context.Context, rec *InstalledExtensionRecord) (*InstalledExtensionRecord, error) {
	if err := validateInstalledRecord(rec); err != nil {
		return nil, err
	}
	rec.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	kv, err := s.js.KV(s.registryBucket, true)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	if _, err := kv.Put(rec.Name, raw); err != nil {
		return nil, buserr.Wrap("network", "update extension record", err)
	}
	return rec, nil
}

// FilePackageStore provides a zero-daemon local filesystem PackageStore for `routes: ["local"]`.
type FilePackageStore struct {
	mu       sync.Mutex
	stateDir string
}

// NewFilePackageStore constructs a filesystem-backed PackageStore under `<stateDir>/extensions/`.
func NewFilePackageStore(stateDir string) *FilePackageStore {
	return &FilePackageStore{stateDir: stateDir}
}

func (f *FilePackageStore) Backend() string { return "filesystem" }
func (f *FilePackageStore) Buckets() (string, string) {
	return filepath.Join(f.stateDir, "extensions", "registry"), filepath.Join(f.stateDir, "extensions", "blobs")
}
func (f *FilePackageStore) Close() error { return nil }

func (f *FilePackageStore) regDir() string {
	return filepath.Join(f.stateDir, "extensions", "registry")
}

func (f *FilePackageStore) blobsDir() string {
	return filepath.Join(f.stateDir, "extensions", "blobs")
}

func (f *FilePackageStore) safeRegPath(name string) (string, error) {
	if !extPackageNameRe.MatchString(name) {
		return "", buserr.New("bad_package", fmt.Sprintf("invalid extension name %q", name))
	}
	p := filepath.Join(f.regDir(), name+".json")
	if err := ensurePathWithinDir(f.regDir(), p); err != nil {
		return "", err
	}
	return p, nil
}

func (f *FilePackageStore) safeBlobPath(blobKey string) (string, error) {
	if err := validateBlobKey(blobKey); err != nil {
		return "", err
	}
	p := filepath.Join(f.blobsDir(), blobKey)
	if err := ensurePathWithinDir(f.blobsDir(), p); err != nil {
		return "", err
	}
	return p, nil
}

func (f *FilePackageStore) PutPackage(_ context.Context, rec *InstalledExtensionRecord, tarGz []byte) error {
	if err := validateInstalledRecord(rec); err != nil {
		return err
	}
	if err := verifyBytesSHA256(tarGz, rec.TarballSHA256, rec.BlobKey); err != nil {
		return err
	}
	bp, err := f.safeBlobPath(rec.BlobKey)
	if err != nil {
		return err
	}
	rp, err := f.safeRegPath(rec.Name)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(bp), 0o700); err != nil {
		return buserr.Wrap("io", "create extension blob dir", err)
	}
	if err := writeFileAtomicPrivate(bp, tarGz); err != nil {
		return buserr.Wrap("io", "write extension blob", err)
	}
	if err := os.MkdirAll(filepath.Dir(rp), 0o700); err != nil {
		return buserr.Wrap("io", "create extension registry dir", err)
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomicPrivate(rp, append(raw, '\n')); err != nil {
		return buserr.Wrap("io", "write extension record", err)
	}
	return nil
}

func (f *FilePackageStore) getRecordUnlocked(name string) (*InstalledExtensionRecord, error) {
	if !extPackageNameRe.MatchString(name) {
		return nil, nil
	}
	rp, err := f.safeRegPath(name)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(rp)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, buserr.Wrap("io", "read extension record", err)
	}
	var rec InstalledExtensionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, buserr.Wrap("bad_package", "decode extension record", err)
	}
	if err := validateInstalledRecord(&rec); err != nil {
		return nil, err
	}
	if rec.Name != name {
		return nil, buserr.New("bad_package", fmt.Sprintf("extension record name %q does not match file name %q", rec.Name, name))
	}
	return &rec, nil
}

func (f *FilePackageStore) GetRecord(_ context.Context, name string) (*InstalledExtensionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getRecordUnlocked(name)
}

func (f *FilePackageStore) ListRecords(_ context.Context) ([]*InstalledExtensionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := f.regDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []*InstalledExtensionRecord{}, nil
		}
		return nil, buserr.Wrap("io", "list extension registry", err)
	}
	var out []*InstalledExtensionRecord
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		expectedName := strings.TrimSuffix(e.Name(), ".json")
		if !extPackageNameRe.MatchString(expectedName) {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rErr != nil {
			continue
		}
		var rec InstalledExtensionRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Name == expectedName && validateInstalledRecord(&rec) == nil {
			out = append(out, &rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *FilePackageStore) GetBlob(_ context.Context, blobKey string) ([]byte, error) {
	bp, err := f.safeBlobPath(blobKey)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(bp)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, buserr.New("not_found", fmt.Sprintf("extension archive blob %q not found", blobKey))
		}
		return nil, buserr.Wrap("io", "read extension blob", err)
	}
	return data, nil
}

func (f *FilePackageStore) DeleteBlob(_ context.Context, blobKey string) error {
	if strings.TrimSpace(blobKey) == "" {
		return nil
	}
	bp, err := f.safeBlobPath(blobKey)
	if err != nil {
		return err
	}
	if err := os.Remove(bp); err != nil && !os.IsNotExist(err) {
		return buserr.Wrap("io", "delete extension blob", err)
	}
	return nil
}

func (f *FilePackageStore) DeletePackage(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, err := f.getRecordUnlocked(name)
	if err != nil {
		return err
	}
	if rec == nil {
		return buserr.New("not_found", "extension "+name+" is not installed")
	}
	if rp, rErr := f.safeRegPath(name); rErr == nil {
		_ = os.Remove(rp)
	}
	if rec.BlobKey != "" {
		if bp, bErr := f.safeBlobPath(rec.BlobKey); bErr == nil {
			_ = os.Remove(bp)
		}
	}
	if rec.PreviousBlobKey != "" && rec.PreviousBlobKey != rec.BlobKey {
		if bp, bErr := f.safeBlobPath(rec.PreviousBlobKey); bErr == nil {
			_ = os.Remove(bp)
		}
	}
	return nil
}

func (f *FilePackageStore) MutateRecord(_ context.Context, name string, mutate func(*InstalledExtensionRecord) error) (*InstalledExtensionRecord, error) {
	rp, err := f.safeRegPath(name)
	if err != nil {
		return nil, buserr.New("not_found", "extension "+name+" is not installed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, err := f.getRecordUnlocked(name)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, buserr.New("not_found", "extension "+name+" is not installed")
	}
	if err := mutate(rec); err != nil {
		return nil, err
	}
	if err := validateInstalledRecord(rec); err != nil {
		return nil, err
	}
	if rec.Name != name {
		return nil, buserr.New("bad_package", fmt.Sprintf("extension record name %q cannot be renamed from %q", rec.Name, name))
	}
	rec.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomicPrivate(rp, append(raw, '\n')); err != nil {
		return nil, buserr.Wrap("io", "update extension record", err)
	}
	return rec, nil
}

func (f *FilePackageStore) SetEnabled(ctx context.Context, name string, enabled bool) (*InstalledExtensionRecord, error) {
	return f.MutateRecord(ctx, name, func(rec *InstalledExtensionRecord) error {
		rec.Enabled = enabled
		return nil
	})
}

func (f *FilePackageStore) UpdateRecord(_ context.Context, rec *InstalledExtensionRecord) (*InstalledExtensionRecord, error) {
	if err := validateInstalledRecord(rec); err != nil {
		return nil, err
	}
	rp, err := f.safeRegPath(rec.Name)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(rp), 0o700); err != nil {
		return nil, buserr.Wrap("io", "create extension registry dir", err)
	}
	rec.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomicPrivate(rp, append(raw, '\n')); err != nil {
		return nil, buserr.Wrap("io", "update extension record", err)
	}
	return rec, nil
}

func writeFileAtomicPrivate(path string, data []byte) error {
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

var hydrateDirLocks sync.Map // map[string]*sync.Mutex keyed by cleaned target package dir

func lockHydrateDir(extDir string) func() {
	key := filepath.Clean(extDir)
	v, _ := hydrateDirLocks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// HydratePackage ensures an installed extension record is unpacked and cryptographically verified
// under `<stateDir>/extensions/packages/<name>/<version>-<sha256[:12]>`, pulling exclusively from
// the configured PackageStore (JetStream Object Store or local blob store) with zero GitHub network calls.
func HydratePackage(ctx context.Context, store PackageStore, rec *InstalledExtensionRecord, stateDir string) (extDir string, hydratedNow bool, err error) {
	if err := validateInstalledRecord(rec); err != nil {
		return "", false, err
	}
	packagesBase := filepath.Join(stateDir, "extensions", "packages")
	extDir = PackageInstallDir(stateDir, rec.Name, rec.Version, rec.TarballSHA256)
	if err := ensurePathWithinDir(packagesBase, extDir); err != nil {
		return "", false, err
	}
	unlock := lockHydrateDir(extDir)
	defer unlock()

	if VerifyUnpackedPackage(extDir, &rec.Manifest) == nil {
		return extDir, false, nil
	}
	tarGz, err := store.GetBlob(ctx, rec.BlobKey)
	if err != nil {
		return "", false, err
	}
	if err := verifyBytesSHA256(tarGz, rec.TarballSHA256, rec.BlobKey); err != nil {
		return "", false, err
	}
	if err := ExtractAndVerifyPackage(tarGz, &rec.Manifest, extDir); err != nil {
		return "", false, err
	}
	return extDir, true, nil
}

// InstallPackageOptions parameterizes PackageManager.Install / Upgrade.
type InstallPackageOptions struct {
	Spec             string
	Enabled          bool
	EnabledSet       bool
	PreserveExisting bool
	Mode             string
	Rooms            []string
	Markers          []string
	EnvVars          []string
	APIBaseURL       string
	Env              map[string]string
	HTTPClient       *http.Client
	AllowHTTP        bool
}

// InstallPackageResult summarizes a completed install or upgrade.
type InstallPackageResult struct {
	Installed      bool                      `json:"installed"`
	Upgraded       bool                      `json:"upgraded,omitempty"`
	PreviousVer    string                    `json:"previous_version,omitempty"`
	StorageBackend string                    `json:"storage_backend"`
	RegistryBucket string                    `json:"registry_bucket"`
	BlobsBucket    string                    `json:"blobs_bucket"`
	InstallDir     string                    `json:"install_dir"`
	DataDir        string                    `json:"data_dir"`
	Record         *InstalledExtensionRecord `json:"record"`
}

// PackageManager is the GoF Facade orchestrating GitHub Release fetch, fail-closed verification,
// JetStream KV + Object Store persistence, and offline local hydration.
type PackageManager struct {
	Store    PackageStore
	StateDir string
}

// Install downloads, verifies, persists to JetStream/filesystem PackageStore, and hydrates an extension package.
func (pm *PackageManager) Install(ctx context.Context, opts InstallPackageOptions) (*InstallPackageResult, error) {
	return pm.install(ctx, opts, "")
}

func (pm *PackageManager) install(ctx context.Context, opts InstallPackageOptions, expectedName string) (*InstallPackageResult, error) {
	repo, tag, err := ParsePackageSpec(opts.Spec)
	if err != nil {
		return nil, err
	}
	for _, k := range opts.EnvVars {
		if !envVarNameRe.MatchString(k) {
			return nil, buserr.New("bad_config", fmt.Sprintf("invalid env_vars entry %q", k))
		}
	}
	fetched, err := FetchGitHubReleasePackage(ctx, FetchPackageOptions{
		Repository: repo,
		Tag:        tag,
		APIBaseURL: opts.APIBaseURL,
		Env:        opts.Env,
		HTTPClient: opts.HTTPClient,
		AllowHTTP:  opts.AllowHTTP,
	})
	if err != nil {
		return nil, err
	}
	if expectedName != "" && fetched.Manifest.Name != expectedName {
		return nil, buserr.New("bad_package", fmt.Sprintf("upgrade package manifest name %q does not match installed extension %q", fetched.Manifest.Name, expectedName))
	}
	if err := VerifyRuntimeMinVersion(ctx, fetched.Manifest.Runtime.Command, fetched.Manifest.Runtime.MinVersion, opts.Env); err != nil {
		return nil, err
	}

	prev, err := pm.Store.GetRecord(ctx, fetched.Manifest.Name)
	if err != nil {
		return nil, err
	}
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	installedAt := nowStr
	prevVer := ""
	if prev != nil {
		if prev.InstalledAt != "" {
			installedAt = prev.InstalledAt
		}
		prevVer = prev.Version
	}

	enabled := opts.Enabled
	mode := opts.Mode
	rooms := opts.Rooms
	markersList := opts.Markers
	envVars := opts.EnvVars
	if opts.PreserveExisting {
		if prev != nil {
			if !opts.EnabledSet {
				enabled = prev.Enabled
			}
			if mode == "" {
				mode = prev.Mode
			}
			if rooms == nil {
				rooms = slices.Clone(prev.Rooms)
			}
			if markersList == nil {
				markersList = slices.Clone(prev.Markers)
			}
			if envVars == nil {
				envVars = slices.Clone(prev.EnvVars)
			}
		} else if !opts.EnabledSet {
			enabled = true
		}
	}
	if mode == "" {
		mode = fetched.Manifest.DefaultMode
	}
	if !slices.Contains(ValidModes, mode) {
		return nil, buserr.New("bad_config", fmt.Sprintf("invalid extension mode %q", mode))
	}
	if !fetched.Manifest.Projection.validFor(mode) {
		return nil, buserr.New("bad_config", "metrics projection requires tap mode")
	}
	if rooms == nil {
		rooms = slices.Clone(fetched.Manifest.DefaultFilters.Rooms)
	}
	if markersList == nil {
		markersList = slices.Clone(fetched.Manifest.DefaultFilters.Markers)
	}
	for i, m := range markersList {
		markersList[i] = strings.ToUpper(strings.TrimSpace(m))
	}
	if envVars == nil {
		envVars = slices.Clone(fetched.Manifest.EnvVars)
	}
	for _, k := range envVars {
		if !envVarNameRe.MatchString(k) {
			return nil, buserr.New("bad_config", fmt.Sprintf("invalid env_vars entry %q", k))
		}
	}

	blobKey := PackageBlobKey(fetched.Manifest.Name, fetched.Manifest.Version, fetched.Manifest.Artifact.SHA256)
	previousBlobKey := ""
	if prev != nil {
		if prev.BlobKey != "" && prev.BlobKey != blobKey {
			previousBlobKey = prev.BlobKey
		} else if prev.PreviousBlobKey != "" && prev.PreviousBlobKey != blobKey {
			previousBlobKey = prev.PreviousBlobKey
		}
	}
	rec := &InstalledExtensionRecord{
		SchemaVersion:    ExtensionManifestSchemaVersion,
		Name:             fetched.Manifest.Name,
		Version:          fetched.Manifest.Version,
		Repository:       fetched.Manifest.Repository,
		ReleaseTag:       fetched.ReleaseTag,
		BlobKey:          blobKey,
		PreviousBlobKey:  previousBlobKey,
		TarballSHA256:    fetched.Manifest.Artifact.SHA256,
		EntrypointSHA256: fetched.Manifest.Artifact.EntrypointSHA256,
		Enabled:          enabled,
		Mode:             mode,
		Rooms:            rooms,
		Markers:          markersList,
		EnvVars:          envVars,
		InstalledAt:      installedAt,
		UpdatedAt:        nowStr,
		Manifest:         fetched.Manifest,
	}

	// Extract & verify tarball BEFORE committing to JetStream so a malformed archive is never persisted!
	packagesBase := filepath.Join(pm.StateDir, "extensions", "packages")
	extDir := PackageInstallDir(pm.StateDir, rec.Name, rec.Version, rec.TarballSHA256)
	if err := ensurePathWithinDir(packagesBase, extDir); err != nil {
		return nil, err
	}
	unlock := lockHydrateDir(extDir)
	extractErr := ExtractAndVerifyPackage(fetched.Tarball, &rec.Manifest, extDir)
	unlock()
	if extractErr != nil {
		return nil, extractErr
	}
	if err := pm.Store.PutPackage(ctx, rec, fetched.Tarball); err != nil {
		return nil, err
	}
	// Retain immediate previous version (prev.BlobKey & oldDir) so a live supervised worker
	// can complete blue/green rollback safely; prune older superseded generations (N-2+).
	if prev != nil {
		if prev.PreviousBlobKey != "" && prev.PreviousBlobKey != rec.BlobKey && prev.PreviousBlobKey != prev.BlobKey {
			_ = pm.Store.DeleteBlob(ctx, prev.PreviousBlobKey)
		}
		keepDirs := map[string]struct{}{filepath.Base(extDir): {}}
		if prev.Version != "" && prev.TarballSHA256 != "" {
			prevDir := PackageInstallDir(pm.StateDir, prev.Name, prev.Version, prev.TarballSHA256)
			keepDirs[filepath.Base(prevDir)] = struct{}{}
		}
		pruneSupersededPackageDirs(pm.StateDir, rec.Name, keepDirs)
	}
	dataDir := PackageDataDir(pm.StateDir, rec.Name)
	_ = os.MkdirAll(dataDir, 0o700)

	regB, blobB := pm.Store.Buckets()
	return &InstallPackageResult{
		Installed:      true,
		Upgraded:       prev != nil,
		PreviousVer:    prevVer,
		StorageBackend: pm.Store.Backend(),
		RegistryBucket: regB,
		BlobsBucket:    blobB,
		InstallDir:     extDir,
		DataDir:        dataDir,
		Record:         rec,
	}, nil
}

func pruneSupersededPackageDirs(stateDir, extName string, keepBaseNames map[string]struct{}) {
	if !extPackageNameRe.MatchString(extName) {
		return
	}
	pkgNameDir := filepath.Join(stateDir, "extensions", "packages", extName)
	if ensurePathWithinDir(filepath.Join(stateDir, "extensions", "packages"), pkgNameDir) != nil {
		return
	}
	ents, err := os.ReadDir(pkgNameDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		name := e.Name()
		if _, keep := keepBaseNames[name]; keep {
			continue
		}
		if strings.HasPrefix(name, ".tmp-") || strings.HasPrefix(name, ".stale-") {
			continue
		}
		target := filepath.Join(pkgNameDir, name)
		if ensurePathWithinDir(pkgNameDir, target) == nil {
			_ = os.RemoveAll(target)
		}
	}
}

// Upgrade resolves either an installed extension name (reusing its repository + overrides)
// or a `<owner>/<repo>[@tag]` spec and installs the target release cleanly.
func (pm *PackageManager) Upgrade(ctx context.Context, nameOrSpec string, opts InstallPackageOptions) (*InstallPackageResult, error) {
	s := strings.TrimSpace(nameOrSpec)
	if s == "" {
		return nil, buserr.New("usage", "upgrade requires an installed extension name or <owner>/<repo>[@<tag>]")
	}
	expectedName := ""
	spec := s
	if !strings.Contains(s, "/") {
		// `<name>` or `<name>@<tag>`
		namePart := s
		tagPart := ""
		if idx := strings.IndexByte(s, '@'); idx >= 0 {
			namePart = s[:idx]
			tagPart = s[idx+1:]
		}
		prev, err := pm.Store.GetRecord(ctx, namePart)
		if err != nil {
			return nil, err
		}
		if prev == nil {
			return nil, buserr.New("not_found", "extension "+namePart+" is not installed")
		}
		expectedName = prev.Name
		spec = prev.Repository
		if tagPart != "" {
			spec += "@" + tagPart
		}
	}
	opts.Spec = spec
	opts.PreserveExisting = true
	res, err := pm.install(ctx, opts, expectedName)
	if err != nil {
		return nil, err
	}
	res.Upgraded = true
	return res, nil
}

// UpdateConfigOptions parameterizes live config edits for an installed extension package.
type UpdateConfigOptions struct {
	Mode       string
	Rooms      []string
	SetRooms   bool
	Markers    []string
	SetMarkers bool
	EnvVars    []string
	SetEnvVars bool
}

// UpdateConfig mutates an installed extension's mode/rooms/markers/env_vars in PackageStore
// without reinstalling, triggering zero-restart hot reconciliation in ExtensionSupervisor.
func (pm *PackageManager) UpdateConfig(ctx context.Context, name string, opts UpdateConfigOptions) (*InstalledExtensionRecord, error) {
	if !extPackageNameRe.MatchString(name) {
		return nil, buserr.New("usage", fmt.Sprintf("invalid extension name %q", name))
	}
	if opts.Mode != "" && !slices.Contains(ValidModes, opts.Mode) {
		return nil, buserr.New("bad_config", fmt.Sprintf("invalid extension mode %q", opts.Mode))
	}
	if opts.SetEnvVars {
		for _, k := range opts.EnvVars {
			if !envVarNameRe.MatchString(k) {
				return nil, buserr.New("bad_config", fmt.Sprintf("invalid env_vars entry %q", k))
			}
		}
	}
	apply := func(rec *InstalledExtensionRecord) error {
		if opts.Mode != "" {
			if !rec.Manifest.Projection.validFor(opts.Mode) {
				return buserr.New("bad_config", "metrics projection requires tap mode")
			}
			rec.Mode = opts.Mode
		}
		if opts.SetRooms {
			rec.Rooms = slices.Clone(opts.Rooms)
		}
		if opts.SetMarkers {
			upper := make([]string, 0, len(opts.Markers))
			for _, m := range opts.Markers {
				if s := strings.ToUpper(strings.TrimSpace(m)); s != "" {
					upper = append(upper, s)
				}
			}
			rec.Markers = upper
		}
		if opts.SetEnvVars {
			rec.EnvVars = slices.Clone(opts.EnvVars)
		}
		return nil
	}
	if cs, ok := pm.Store.(casRecordStore); ok {
		return cs.MutateRecord(ctx, name, apply)
	}
	rec, err := pm.Store.GetRecord(ctx, name)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, buserr.New("not_found", "extension "+name+" is not installed")
	}
	if err := apply(rec); err != nil {
		return nil, err
	}
	return pm.Store.UpdateRecord(ctx, rec)
}

// Uninstall removes an extension from PackageStore and removes its local unpacked package cache
// (preserving `${EXTENSION_DATA_DIR}` unless purgeData is true).
func (pm *PackageManager) Uninstall(ctx context.Context, name string, purgeData bool) (map[string]any, error) {
	if !extPackageNameRe.MatchString(name) {
		return nil, buserr.New("usage", fmt.Sprintf("invalid extension name %q", name))
	}
	rec, err := pm.Store.GetRecord(ctx, name)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, buserr.New("not_found", "extension "+name+" is not installed")
	}
	if err := pm.Store.DeletePackage(ctx, name); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(filepath.Join(pm.StateDir, "extensions", "packages", name))
	if purgeData {
		_ = os.RemoveAll(PackageDataDir(pm.StateDir, name))
	}
	return map[string]any{
		"uninstalled":  true,
		"name":         name,
		"version":      rec.Version,
		"purged_data":  purgeData,
		"storage":      pm.Store.Backend(),
	}, nil
}

// BuildExtension hydrates an installed record offline from PackageStore, checks runtime.min_version,
// and instantiates a verified SubprocessExtension ready to register in ExtensionHost.
func (pm *PackageManager) BuildExtension(ctx context.Context, rec *InstalledExtensionRecord, env map[string]string) (*SubprocessExtension, error) {
	if _, _, err := HydratePackage(ctx, pm.Store, rec, pm.StateDir); err != nil {
		return nil, err
	}
	if err := VerifyRuntimeMinVersion(ctx, rec.Manifest.Runtime.Command, rec.Manifest.Runtime.MinVersion, env); err != nil {
		return nil, err
	}
	spOpts, err := BuildSubprocessOptionsFromRecord(rec, pm.StateDir, env)
	if err != nil {
		return nil, err
	}
	return NewSubprocessExtension(spOpts)
}
