package extensions

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleTemplate = `{
  "schema_version":1,"name":"counts","version":"0.1.0","protocol_version":1,
  "repository":"example/counts","release_tag":"v0.1.0","default_mode":"tap",
  "projection":"metrics","runtime":{"command":"node","entrypoint":"main.mts"},
  "capabilities":{"tap":true}
}`

func writePackFixture(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func readPackFixture(t *testing.T, root, name string) []byte {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func TestPackReproducibleAndInstallable(t *testing.T) {
	source := t.TempDir()
	writePackFixture(t, source, "extension.template.json", sampleTemplate)
	writePackFixture(t, source, "main.mts", "throw new Error('never execute when packaging')")
	writePackFixture(t, source, ".env", "never include")
	writePackFixture(t, source, "untracked", "never include")
	dist := filepath.Join(source, "dist")
	out, err := PackExtension(PackOptions{Source: source, Output: dist})
	if err != nil {
		t.Fatal(err)
	}
	again := filepath.Join(source, "second")
	if _, err := PackExtension(PackOptions{Source: source, Output: again}); err != nil {
		t.Fatal(err)
	}
	if _, err := PackExtension(PackOptions{Source: source, Output: dist}); err == nil {
		t.Fatal("overwrote existing output")
	}
	sums, err := ParseChecksums(readPackFixture(t, dist, "checksums.txt"))
	if err != nil || len(sums) != 2 {
		t.Fatalf("invalid checksums: %v", err)
	}
	for _, name := range []string{"extension.json", out.Artifact.Filename, "checksums.txt"} {
		raw := readPackFixture(t, dist, name)
		if !bytes.Equal(raw, readPackFixture(t, again, name)) {
			t.Errorf("%s is not deterministic", name)
		}
		if name != "checksums.txt" && verifyBytesSHA256(raw, sums[name], name) != nil {
			t.Errorf("invalid hash for %s", name)
		}
	}
	var manifest ExtensionManifest
	if err := json.Unmarshal(readPackFixture(t, dist, "extension.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Projection != ProjectionMetrics || manifest.Artifact.Filename != out.Artifact.Filename {
		t.Fatal("lost manifest settings")
	}
	installed := filepath.Join(source, "installed")
	archive := readPackFixture(t, dist, out.Artifact.Filename)
	if err := ExtractAndVerifyPackage(archive, &manifest, installed); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(installed)
	if err != nil || len(files) != 1 || files[0].Name() != "main.mts" {
		t.Fatalf("unexpected package contents: %v %v", files, err)
	}
	archive[0] ^= 1
	if err := ExtractAndVerifyPackage(archive, &manifest, installed); err == nil {
		t.Fatal("accepted corrupt archive")
	}
}

func TestPackRejectsUnsafeInputs(t *testing.T) {
	for _, tc := range []struct{ name, template string }{
		{"unknown", strings.Replace(sampleTemplate, "projection", "projetion", 1)},
		{"trailing", sampleTemplate + " {}"},
		{"traversal", strings.Replace(sampleTemplate, "main.mts", "../main.mts", 1)},
		{"hidden", strings.Replace(sampleTemplate, "main.mts", ".env", 1)},
		{"unsafe-version", strings.Replace(sampleTemplate, "0.1.0", "../../other", 1)},
		{"invalid-repository", strings.Replace(sampleTemplate, "example/counts", "example/abc..counts", 1)},
		{"invalid-key", strings.Replace(sampleTemplate, "0.1.0", "0..1", 1)},
		{"capabilities", strings.Replace(strings.Replace(sampleTemplate, `"projection":"metrics",`, "", 1), `"tap":true`, `"tap":false`, 1)},
		{"invalid-mode", strings.Replace(sampleTemplate, "tap", "bridge", 1)},
		{"link", sampleTemplate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "src")
			if err := os.Mkdir(src, 0700); err != nil {
				t.Fatal(err)
			}
			writePackFixture(t, src, "extension.template.json", tc.template)
			writePackFixture(t, root, "main.mts", "outside")
			writePackFixture(t, src, ".env", "private")
			if tc.name == "link" {
				if err := os.Symlink(filepath.Join(root, "main.mts"), filepath.Join(src, "main.mts")); err != nil {
					t.Fatal(err)
				}
			} else {
				writePackFixture(t, src, "main.mts", "entrypoint")
			}
			out := filepath.Join(root, "output")
			if _, err := PackExtension(PackOptions{Source: src, Output: out}); err == nil {
				t.Fatal("accepted unsafe inputs")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("left partial assets")
			}
		})
	}
}
