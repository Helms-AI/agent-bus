package storage

import (
	"context"
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// unfinished marks a file that is still being written.
const unfinished = ".saving-"

// local keeps files in a folder that only its own user can read.
type local struct{ root string }

func newLocal(settings map[string]any, _ map[string]string) (Store, error) {
	root, _ := settings["path"].(string)
	if !filepath.IsAbs(root) {
		return nil, errors.New("bad_config", "path must be an absolute folder")
	}
	return local{root: filepath.Clean(root)}, nil
}

func (f local) Read(_ context.Context, key string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(key)))
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errors.Wrap("storage_unavailable", "read the storage folder", err)
	}
	return data, nil
}

func (f local) Save(ctx context.Context, key string, data []byte) error {
	fail := func(err error) error { return errors.Wrap("storage_unavailable", "write the storage folder", err) }
	file := filepath.Join(f.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fail(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), unfinished+"*")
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

func (f local) List(ctx context.Context, folder string) ([]string, error) {
	var keys []string
	err := filepath.WalkDir(filepath.Join(f.root, filepath.FromSlash(folder)), func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || strings.HasPrefix(d.Name(), unfinished) {
			return ctx.Err()
		}
		key, err := filepath.Rel(f.root, file)
		keys = append(keys, filepath.ToSlash(key))
		return err
	})
	if err != nil && !stderrors.Is(err, fs.ErrNotExist) {
		return nil, errors.Wrap("storage_unavailable", "list the storage folder", err)
	}
	slices.Sort(keys)
	return keys, nil
}
