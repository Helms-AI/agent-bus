package coveragescope

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDiscoverRetainsProductionBehindBuildConstraints(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod":           "module example.invalid/coverage\n\ngo 1.22.0\n",
		"ready.go":         "package workspace\n",
		"platform.go":      "//go:build coverage_fixture_unused\n\npackage workspace\n",
		"platform_test.go": "//go:build coverage_fixture_unused\n\npackage workspace\n",
	}
	for filename, data := range files {
		if err := os.WriteFile(filepath.Join(root, filename), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	packages, err := Discover(ModuleRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	if len(packages) != 1 || packages[0].ModulePath != "example.invalid/coverage" {
		t.Fatalf("unexpected packages: %+v", packages)
	}
	pkg := packages[0]
	if !slices.Equal(pkg.Compiled, []string{"ready.go"}) || !slices.Equal(pkg.Uncompiled, []string{"platform.go"}) {
		t.Fatalf("unexpected production scope: %+v", pkg)
	}
}
