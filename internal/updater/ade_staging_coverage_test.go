package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestADEStagingDetachedFormats(t *testing.T) {
	defaults, err := resolveVerifyKeys(nil)
	if err != nil || len(defaults) != 1 || len(defaults[0]) != ed25519.PublicKeySize {
		t.Fatal("default verification key unavailable", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("disposable release fixture")
	sig := ed25519.Sign(priv, data)
	trusted := []ed25519.PublicKey{nil, defaults[0], pub}
	for _, value := range [][]byte{sig, []byte(hex.EncodeToString(sig) + "\n"), []byte(" " + base64.StdEncoding.EncodeToString(sig))} {
		if err := VerifyDetachedEd25519(data, value, trusted); err != nil {
			t.Fatal(err)
		}
		if VerifyDetachedEd25519([]byte("unrelated"), value, trusted) == nil {
			t.Fatal("different content verified")
		}
	}
	if VerifyDetachedEd25519(data, sig, nil) == nil {
		t.Fatal("empty trust set accepted")
	}
	for _, bad := range [][]byte{nil, []byte("!"), []byte("YQ=="), bytes.Repeat([]byte("z"), 128)} {
		if err := VerifyDetachedEd25519(data, bad, trusted); err == nil {
			t.Fatal("expected invalid release signature")
		}
	}
}

func adeStagingZip(t *testing.T, include bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, name := range []string{"release/readme", "previous..build/agent-bus.exe", "shortcut/agent-bus.exe", "release/agent-bus.exe"} {
		if !include && name == "release/agent-bus.exe" {
			continue
		}
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		header.SetMode(0755)
		if strings.HasPrefix(name, "shortcut/") {
			header.SetMode(os.ModeSymlink | 0777)
		}
		out, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func adeStagingGzip(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestADEStagingArchiveSelection(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "dist", "worker")
	var tarData bytes.Buffer
	writer := tar.NewWriter(&tarData)
	for _, entry := range []tar.Header{
		{Typeflag: tar.TypeDir, Name: "folder/"},
		{Name: "notes", Typeflag: tar.TypeReg},
		{Name: "previous..build/agent-bus", Typeflag: tar.TypeReg},
		{Name: "release/agent-bus", Typeflag: tar.TypeReg, Size: 6},
	} {
		if err := writer.WriteHeader(&entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Write([]byte("worker")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	validZip := adeStagingZip(t, true)
	for _, tc := range []struct {
		name, platform, want string
		body                 []byte
	}{
		{"fixture.zip", "windows", "release/agent-bus.exe", validZip},
		{"fixture.tgz", "darwin", "worker", adeStagingGzip(t, tarData.Bytes())},
		{"fixture", "linux", "plain", []byte("plain")},
	} {
		if err := extractBinaryFromAsset(tc.name, tc.body, tc.platform, target); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != tc.want {
			t.Fatal("wrong archive member", tc.name, err)
		}
	}
	zr, err := zip.NewReader(bytes.NewReader(validZip), int64(len(validZip)))
	if err != nil {
		t.Fatal(err)
	}
	off, err := zr.File[len(zr.File)-1].DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(validZip)
	damaged[off] ^= 1
	invalidHeader := bytes.Clone(validZip)
	index := bytes.LastIndex(invalidHeader, []byte("PK\x03\x04"))
	if index < 0 {
		t.Fatal("missing local header")
	}
	invalidHeader[index] = 0
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"broken.zip", nil}, {"missing.zip", adeStagingZip(t, false)}, {"crc.zip", damaged}, {"header.zip", invalidHeader},
		{"broken.tar.gz", nil}, {"empty.tgz", adeStagingGzip(t, nil)}, {"invalid.tgz", adeStagingGzip(t, []byte("bad header"))},
		{"short.tgz", adeStagingGzip(t, tarData.Bytes()[:4*512+2])},
	} {
		platform := "linux"
		if strings.HasSuffix(tc.name, ".zip") {
			platform = "windows"
		}
		if err := extractBinaryFromAsset(tc.name, tc.body, platform, target); err == nil {
			t.Errorf("invalid archive %s accepted", tc.name)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "plain" {
			t.Fatal("invalid archive changed staged binary", tc.name, err)
		}
	}
}

func TestADEStagingSwapRecovery(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	target := filepath.Join(root, "current")
	if _, err := swapBinaryWithBackup(stage, target); err == nil {
		t.Fatal("missing stage accepted")
	}
	if err := os.WriteFile(stage, []byte("new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := extractBinaryFromAsset("plain", []byte("data"), "linux", filepath.Join(stage, "child")); err == nil {
		t.Fatal("non-directory parent accepted")
	}
	if err := extractBinaryFromAsset("plain", []byte("data"), "linux", root); err == nil {
		t.Fatal("replaced directory with binary")
	}
	if _, err := os.Stat(fmt.Sprintf("%s.tmp.%d", root, os.Getpid())); !os.IsNotExist(err) {
		t.Fatal("rename leaked staging file", err)
	}
	for _, suffix := range []string{"tmp", "new"} {
		if err := os.Mkdir(fmt.Sprintf("%s.%s.%d", target, suffix, os.Getpid()), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := extractBinaryFromAsset("plain", []byte("data"), "linux", target); err == nil {
		t.Fatal("blocked staging path accepted")
	}
	if _, err := swapBinaryWithBackup(stage, target); err == nil {
		t.Fatal("blocked first install accepted")
	}
	if err := os.WriteFile(target, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := swapBinaryWithBackup(stage, target); err == nil {
		t.Fatal("blocked update accepted")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old" {
		t.Fatal("previous binary not restored", err)
	}
	if err := os.MkdirAll(filepath.Join(target+".old", "existing"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := swapBinaryWithBackup(stage, target); err == nil {
		t.Fatal("blocked backup accepted")
	}
	if err := rollbackBinary(target, target+".missing"); err == nil {
		t.Fatal("nonexistent backup accepted")
	}
	fresh := filepath.Join(root, "fresh")
	backup, err := swapBinaryWithBackup(stage, fresh)
	if err != nil || backup != "" {
		t.Fatal(backup, err)
	}
	if err := rollbackBinary(fresh, backup); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(fresh); err != nil || string(data) != "new" {
		t.Fatal("new install changed", err)
	}
}

func TestADEStagingHealthAndPreflight(t *testing.T) {
	ctx := t.Context()
	bin := filepath.Join(t.TempDir(), "fixture")
	if err := verifyHealthWindow(ctx, bin, 3*time.Second, nil); err == nil {
		t.Fatal("missing binary healthy")
	}
	if err := runPreflight(ctx, bin, "1.0.0", nil); err == nil {
		t.Fatal("missing binary accepted")
	}
	for _, tc := range []struct {
		name, version, detail string
		code                  int
		health, preflight     bool
	}{
		{"malformed", "invalid", "", 0, false, false},
		{"missing", "{}", "", 0, false, false},
		{"mismatch", `{"version":"0.9.0"}`, "", 0, true, false},
		{"warning", `{"version":"v1.0.0"}`, "warning", buserr.CLIExitPartial, true, true},
		{"quiet", `{"version":"1.0.0"}`, "", 1, true, false},
		{"verbose", `{"version":"1.0.0"}`, strings.Repeat("x", 350), 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '%s'; exit 0; fi\necho '%s'\nexit %d\n", tc.version, tc.detail, tc.code)
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := verifyHealthWindow(ctx, bin, 3*time.Second, nil); (err == nil) != tc.health {
				t.Fatal("unexpected health outcome", err)
			}
			err := runPreflight(ctx, bin, "1.0.0", nil)
			if (err == nil) != tc.preflight {
				t.Fatal("unexpected preflight outcome", err)
			}
			if tc.name == "verbose" && (!strings.Contains(err.Error(), strings.Repeat("x", 300)+"...") || strings.Contains(err.Error(), tc.detail)) {
				t.Fatal("unbounded diagnostic")
			}
		})
	}
}
