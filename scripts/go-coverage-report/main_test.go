package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const exampleProgram = `package demo
func first() {
	println("first")
}
func second() { println("second") }
`

func writeFixture(t *testing.T, root, name, data string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReportDeduplicatesSharedCoverageBlocksAndKeepsUncoveredFunctions(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeFixture(t, root, "example.go", exampleProgram)
	profile := writeFixture(t, root, "cover.out", `mode: atomic
example.invalid/bus/example.go:2.14,4.2 1 0
example.invalid/bus/example.go:2.14,4.2 1 3
example.invalid/bus/example.go:5.15,5.36 1 0
`)
	var output bytes.Buffer
	if err := run([]string{"example.invalid/bus", profile}, &output); err != nil {
		t.Fatal(err)
	}
	var summary report
	if err := json.Unmarshal(output.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	want := counts{Covered: 1, Total: 2}
	if summary.Total.Statements != want || summary.Total.Lines != want || summary.Total.Functions != want {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if strings.Contains(output.String(), "branches") {
		t.Fatal("statement instrumentation reported unmeasured branches")
	}
}

func TestRejectsMissingAndInconsistentProfiles(t *testing.T) {
	for _, profile := range []string{
		"",
		"mode: invalid\n",
		"mode: set\n",
		"mode: count\ninvalid\n",
		"mode: atomic\nf.go:0.1,2.2 1 2\n",
		"mode: atomic\nf.go:1.1,2.2 2 1\nf.go:1.1,2.2 1 2\n",
	} {
		if _, err := readProfile(strings.NewReader(profile)); err == nil {
			t.Errorf("accepted malformed profile %q", profile)
		}
	}
	for _, filename := range []string{"outside/copied.go", "example.invalid/bus/../escape.go"} {
		if _, err := summarize(nativeProfile{filename: nil}, t.TempDir(), "example.invalid/bus"); err == nil {
			t.Errorf("accepted file outside scope: %q", filename)
		}
	}
	if err := run(nil, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted missing module and report arguments")
	}
	if err := run([]string{"example.invalid/bus", filepath.Join(t.TempDir(), "absent")}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted a missing profile file")
	}
}
