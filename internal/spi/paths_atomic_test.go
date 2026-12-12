package spi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type atomicDocument struct {
	Writer  int    `json:"writer"`
	Content string `json:"content"`
}

func TestWriteJSONAtomicConcurrentWriters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "providers")
	path := filepath.Join(dir, "sample.json")
	const writers = 20
	document := func(id int) atomicDocument {
		return atomicDocument{Writer: id, Content: strings.Repeat(fmt.Sprintf("item %d ", id), 2048)}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for id := range writers {
		wg.Go(func() {
			<-start
			if err := WriteJSONAtomic(path, document(id)); err != nil {
				t.Errorf("writer %d: %v", id, err)
				return
			}
			// A different writer may already have published its own complete file.
			data, err := os.ReadFile(path)
			var got atomicDocument
			if err != nil || json.Unmarshal(data, &got) != nil || got.Writer < 0 || got.Writer >= writers || got != document(got.Writer) {
				t.Errorf("reader %d observed an incomplete document: %v", id, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "sample.json" {
		t.Fatalf("unexpected descriptor directory: %v, %v", entries, err)
	}
	if runtime.GOOS != "windows" {
		for path, mode := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
			if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
				t.Fatalf("unexpected permissions for %s: %v, %v", path, info, err)
			}
		}
	}
}

func TestWriteJSONAtomicIgnoresOldTempSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		return // Creating symlinks can require additional privileges.
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "provider.json")
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.Symlink(target, legacy); err != nil {
		t.Fatal(err)
	}
	want := atomicDocument{Writer: 1, Content: "sample"}
	if err := WriteJSONAtomic(path, want); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "unchanged" {
		t.Fatal("writer followed an unrelated temporary symlink")
	}
	if to, err := os.Readlink(legacy); err != nil || to != target {
		t.Fatal("writer consumed an unrelated temporary symlink")
	}
	data, err := os.ReadFile(path)
	var got atomicDocument
	if err != nil || json.Unmarshal(data, &got) != nil || got != want {
		t.Fatalf("write failed: %+v, %v", got, err)
	}
	linked := filepath.Join(t.TempDir(), "providers")
	if err := os.Symlink(dir, linked); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(linked, "other.json"), want); err == nil {
		t.Fatal("writer accepted a symlinked provider directory")
	}
}

func TestWriteJSONAtomicCleansUpFailedRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "occupied")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(target, atomicDocument{}); err == nil {
		t.Fatal("writer replaced an existing directory")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("temporary file left after failed publication: %v, %v", entries, err)
	}
}
