// Package coveragescope discovers buildable and platform-specific Go source files.
package coveragescope

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
)

type module struct {
	Path string
	Dir  string
}

type listedPackage struct {
	Dir            string
	GoFiles        []string
	CgoFiles       []string
	IgnoredGoFiles []string
	Module         *module
}

type Package struct {
	Directory  string
	ModulePath string
	Compiled   []string
	Uncompiled []string
}

type ModuleRoot string

// Discover lists production sources in this module, including files belonging
// to a different build constraint and excluding test fixtures.
func Discover(root ModuleRoot) ([]Package, error) {
	absolute, err := filepath.Abs(string(root))
	if err != nil {
		return nil, err
	}
	directory, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	command := exec.Command("go", "list", "-json", "./...")
	command.Dir = directory
	data, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("list Go packages: %w", err)
	}
	var packages []Package
	decoder := json.NewDecoder(bytes.NewReader(data))
	for {
		var pkg listedPackage
		err := decoder.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if pkg.Module == nil || pkg.Module.Dir != directory {
			return nil, fmt.Errorf("Go package outside coverage module: %s", pkg.Dir)
		}
		item := Package{
			Directory: pkg.Dir, ModulePath: pkg.Module.Path,
			Compiled: append(pkg.GoFiles, pkg.CgoFiles...),
		}
		for _, filename := range pkg.IgnoredGoFiles {
			if !strings.HasSuffix(filename, "_test.go") {
				item.Uncompiled = append(item.Uncompiled, filename)
			}
		}
		packages = append(packages, item)
	}
	return packages, nil
}
