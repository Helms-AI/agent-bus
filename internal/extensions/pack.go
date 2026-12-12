package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// PackOptions selects a single-file extension source and a new release directory.
type PackOptions struct {
	Source string
	Output string
	// Workspace is supplied by a host that restricts both paths to its root.
	// A direct CLI invocation can instead use paths selected by the operator.
	Workspace *os.Root
}

// PackResult describes the three assets consumed by FetchGitHubReleasePackage.
type PackResult struct {
	Name      string                `json:"name"`
	Version   string                `json:"version"`
	Directory string                `json:"directory"`
	Artifact  ExtensionArtifactSpec `json:"artifact"`
}

// PackExtension builds a reproducible package without running the entrypoint, probing
// the interpreter, reading bus credentials, or recursively including developer files.
func PackExtension(opts PackOptions) (PackResult, error) {
	var result PackResult
	openSource := os.OpenRoot
	if opts.Workspace != nil {
		for _, name := range []string{opts.Source, opts.Output} {
			if !fs.ValidPath(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, `\:`) {
				return result, buserr.New("bad_package", "use workspace-relative paths with forward slashes and no parent components")
			}
		}
		openSource = opts.Workspace.OpenRoot
	}
	source, err := openSource(opts.Source)
	if err != nil {
		return result, err
	}
	defer source.Close()
	template, err := readPackInput(source, "extension.template.json", maxMetadataBytes)
	if err != nil {
		return result, err
	}
	var manifest ExtensionManifest
	dec := json.NewDecoder(bytes.NewReader(template))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return result, buserr.Wrap("bad_package", "invalid extension.template.json", err)
	}
	artifact := manifest.Artifact
	if dec.Decode(new(json.RawMessage)) != io.EOF || artifact.Filename != "" || artifact.SHA256 != "" ||
		artifact.EntrypointSHA256 != "" || artifact.FilesSHA256 != nil {
		return result, buserr.New("bad_package", "expected one template without a generated artifact")
	}
	repo, tag, err := ParsePackageSpec(manifest.Repository + "@" + manifest.ReleaseTag)
	if err != nil || repo != manifest.Repository || tag != manifest.ReleaseTag || !releaseTagRe.MatchString(manifest.Version) {
		return result, buserr.New("bad_package", "provide repository owner/repo, release_tag and a filename-safe version")
	}
	ep := manifest.Runtime.Entrypoint
	if ep == "" || strings.HasPrefix(ep, ".") || strings.ContainsAny(ep, "/\\") || ep == "extension.template.json" {
		return result, buserr.New("bad_package", "pack requires a single non-hidden entrypoint in the source directory")
	}
	data, err := readPackInput(source, ep, maxTarballBytes)
	if err != nil {
		return result, err
	}
	archive, err := packEntrypoint(ep, data)
	if err != nil {
		return result, err
	}
	if len(archive) > maxTarballBytes {
		return result, buserr.New("bad_package", "compressed artifact exceeds package size limit")
	}
	digest := packDigest(data)
	manifest.Artifact = ExtensionArtifactSpec{
		Filename:         fmt.Sprintf("%s-%s.tar.gz", manifest.Name, manifest.Version),
		EntrypointSHA256: digest, FilesSHA256: map[string]string{ep: digest},
		SHA256: packDigest(archive),
	}
	if err := ValidateExtensionManifest(&manifest); err != nil {
		return result, err
	}
	if manifest.Type != "subprocess" || manifest.Runtime.Kind != "subprocess" {
		return result, buserr.New("bad_package", "pack supports only subprocess packages")
	}
	if err := validateBlobKey(PackageBlobKey(manifest.Name, manifest.Version, manifest.Artifact.SHA256)); err != nil {
		return result, err
	}
	// Exercise the same mode and capability checks as the runtime without starting it.
	if _, err := NewSubprocessExtension(SubprocessOptions{
		Name: manifest.Name, Mode: manifest.DefaultMode, Command: manifest.Runtime.Command,
		Projection: manifest.Projection, Capabilities: &manifest.Capabilities,
	}); err != nil {
		return result, err
	}
	metadata, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return result, err
	}
	metadata = append(metadata, '\n')
	if len(metadata) > maxMetadataBytes {
		return result, buserr.New("bad_package", "extension.json exceeds metadata size limit")
	}
	checksums := fmt.Sprintf("%s  extension.json\n%s  %s\n", packDigest(metadata), manifest.Artifact.SHA256, manifest.Artifact.Filename)
	if err := writePackOutput(opts.Workspace, opts.Output, map[string][]byte{
		"extension.json": metadata, manifest.Artifact.Filename: archive, "checksums.txt": []byte(checksums),
	}); err != nil {
		return result, err
	}
	return PackResult{Name: manifest.Name, Version: manifest.Version, Directory: opts.Output, Artifact: manifest.Artifact}, nil
}

func readPackInput(root *os.Root, name string, limit int64) ([]byte, error) {
	stat, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Size() == 0 || stat.Size() > limit {
		return nil, buserr.New("bad_package", "expected a nonempty, regular file within package limits: "+name)
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(stat, opened) {
		return nil, buserr.New("bad_package", "pack input changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != stat.Size() {
		return nil, buserr.New("bad_package", "pack input changed during read")
	}
	return data, nil
}

func packDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func packEntrypoint(name string, data []byte) ([]byte, error) {
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(data); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func writePackOutput(workspace *os.Root, dir string, assets map[string][]byte) error {
	if workspace != nil {
		return writeWorkspacePack(workspace, dir, assets)
	}
	if _, err := os.Lstat(dir); err == nil {
		return buserr.New("bad_package", "choose a new output directory")
	} else if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".pack-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for name, data := range assets {
		if err := os.WriteFile(filepath.Join(stage, name), data, 0600); err != nil {
			return err
		}
	}
	return os.Rename(stage, dir)
}

// Directory creation claims the output name exclusively, even under competing
// requests. Keep every operation rooted and never replace files or follow a
// preexisting output symlink. Publish the checksums last.
func writeWorkspacePack(workspace *os.Root, dir string, assets map[string][]byte) error {
	if err := workspace.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := workspace.Mkdir(dir, 0o700); err != nil {
		if os.IsExist(err) {
			return buserr.New("bad_package", "choose a new output directory")
		}
		return err
	}
	out, err := workspace.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer out.Close()
	write := func(name string, data []byte) error {
		f, err := out.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, writeErr := f.Write(data)
		return errors.Join(writeErr, f.Close())
	}
	for name, data := range assets {
		if name != "checksums.txt" {
			if err := write(name, data); err != nil {
				return err
			}
		}
	}
	return write("checksums.txt", assets["checksums.txt"])
}
