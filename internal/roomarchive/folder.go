package roomarchive

import (
	"bytes"
	"context"
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// folder keeps archives as files that only the authority's own user can read.
type folder struct{ root string }

func newFolder(settings map[string]any, _ map[string]string) (Store, error) {
	root, _ := settings["path"].(string)
	if !filepath.IsAbs(root) {
		return nil, errors.New("bad_config", "path must be an absolute folder")
	}
	return folder{root: filepath.Clean(root)}, nil
}

func (f folder) Read(_ context.Context, key string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(key)))
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errors.Wrap("archive_unavailable", "read the archive folder", err)
	}
	return data, nil
}

func (f folder) Save(ctx context.Context, key string, data []byte) error {
	fail := func(err error) error { return errors.Wrap("archive_unavailable", "write the archive folder", err) }
	file := filepath.Join(f.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fail(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".saving-*")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cErr := tmp.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		return fail(err)
	}
	// A hard link never replaces an existing file, so two writers cannot overwrite each other.
	err = os.Link(tmp.Name(), file)
	if stderrors.Is(err, fs.ErrExist) {
		return sameOrConflict(ctx, f, key, data)
	}
	if err != nil {
		return fail(err)
	}
	return syncDir(filepath.Dir(file))
}

// syncDir makes the new name survive a power cut. Some systems cannot sync a folder, and that is not a failure.
func syncDir(dir string) error {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func sameOrConflict(ctx context.Context, s Store, key string, data []byte) error {
	held, err := s.Read(ctx, key)
	if err != nil {
		return err
	}
	if !bytes.Equal(held, data) {
		return errors.New("archive_conflict", "another archive already has this key")
	}
	return nil
}
