// Command go-coverage-branches instruments Go decisions in an isolated compiler overlay.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	coveragescope "github.com/Helms-AI/agent-bus/scripts/coverage-scope"
)

const probeDirectory = "internal/coverageprobe"

type overlay struct {
	Replace map[string]string
}

type branchCounts struct {
	Covered int `json:"covered"`
	Total   int `json:"total"`
}

type overlayDocument interface{ overlay | []string }

func writeJSON[T overlayDocument](path string, data T) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

func generate(root, target string, packages []coveragescope.Package) error {
	overlays := overlay{Replace: make(map[string]string)}
	var expected []string
	for _, pkg := range packages {
		if pkg.Directory == filepath.Join(root, probeDirectory) {
			// The overlay itself imports this test transport. It is absent from the shipped runtime.
			continue
		}
		for _, filename := range slices.Concat(pkg.Compiled, pkg.Uncompiled) {
			path := filepath.Join(pkg.Directory, filename)
			relative, err := filepath.Rel(root, path)
			if err != nil || !filepath.IsLocal(relative) {
				return fmt.Errorf("Go coverage source outside module: %s", path)
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			updated, outcomes, err := instrumentSource(filepath.ToSlash(relative), pkg.ModulePath+"/"+probeDirectory, source)
			if err != nil {
				return err
			}
			if len(outcomes) == 0 {
				continue
			}
			alternate := filepath.Join(target, "source", relative)
			if err := os.MkdirAll(filepath.Dir(alternate), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(alternate, updated, 0o600); err != nil {
				return err
			}
			overlays.Replace[path] = alternate
			expected = append(expected, outcomes...)
		}
	}
	if len(expected) == 0 {
		return errors.New("no Go branch outcomes were instrumented")
	}
	slices.Sort(expected)
	for i := 1; i < len(expected); i++ {
		if expected[i] == expected[i-1] {
			return fmt.Errorf("duplicate branch outcome %q", expected[i])
		}
	}
	if err := writeJSON(filepath.Join(target, "overlay.json"), overlays); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(target, "expected.json"), expected); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(target, "hits"), nil, 0o600)
}

func reportBranches(expected []string, observations io.Reader) (branchCounts, error) {
	if len(expected) == 0 {
		return branchCounts{}, errors.New("no Go branch outcomes to report")
	}
	seen := make(map[string]bool, len(expected))
	for _, id := range expected {
		if _, duplicate := seen[id]; duplicate {
			return branchCounts{}, fmt.Errorf("duplicate branch outcome %q", id)
		}
		seen[id] = false
	}
	totals := branchCounts{Total: len(expected)}
	scanner := bufio.NewScanner(observations)
	for scanner.Scan() {
		id := scanner.Text()
		covered, exists := seen[id]
		if !exists {
			return branchCounts{}, fmt.Errorf("unexpected branch observation %q", id)
		}
		if !covered {
			seen[id] = true
			totals.Covered++
		}
	}
	return totals, scanner.Err()
}

func collect(dir string, output io.Writer) error {
	data, err := os.ReadFile(filepath.Join(dir, "expected.json"))
	if err != nil {
		return err
	}
	var expected []string
	if err := json.Unmarshal(data, &expected); err != nil {
		return err
	}
	hits, err := os.Open(filepath.Join(dir, "hits"))
	if err != nil {
		return err
	}
	defer func() { _ = hits.Close() }()
	totals, err := reportBranches(expected, hits)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(totals)
}

func run(args []string, output io.Writer) error {
	if len(args) != 2 {
		return errors.New("usage: go run ./scripts/go-coverage-branches generate|report OUTPUT_DIRECTORY")
	}
	target, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}
	switch args[0] {
	case "generate":
		root, err := os.Getwd()
		if err != nil {
			return err
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}
		packages, err := coveragescope.Discover(coveragescope.ModuleRoot(root))
		if err != nil {
			return err
		}
		return generate(root, target, packages)
	case "report":
		return collect(target, output)
	default:
		return fmt.Errorf("unknown Go branch coverage action %q", args[0])
	}
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
