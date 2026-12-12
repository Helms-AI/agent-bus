package spi

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var (
	contractIDRe = regexp.MustCompile(`^(?:(?:@[a-z0-9][a-z0-9-]{0,38}|local|[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+)/)?[a-z][a-z0-9-]{1,62}@(?:[1-9][0-9]*|0\.(?:0|[1-9][0-9]*))$`)
	providerIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// IsValidContractID validates Option C contract channel IDs.
func IsValidContractID(id string) bool {
	return contractIDRe.MatchString(id)
}

// IsValidProviderID validates provider IDs without path traversal.
func IsValidProviderID(id string) bool {
	return providerIDRe.MatchString(id) && !strings.Contains(id, "..")
}

// ResolveHomeDir resolves the home directory from env with OS fallback.
func ResolveHomeDir(env map[string]string) string {
	if env != nil {
		if h := strings.TrimSpace(env["HOME"]); h != "" {
			return filepath.Clean(h)
		}
		if h := strings.TrimSpace(env["USERPROFILE"]); h != "" {
			return filepath.Clean(h)
		}
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return filepath.Clean(h)
	}
	return ""
}

// ResolveSPIHome resolves the Harness SPI root directory honoring HARNESS_SPI_HOME and XDG_CONFIG_HOME.
func ResolveSPIHome(env map[string]string) string {
	if env != nil {
		if v := strings.TrimSpace(env["HARNESS_SPI_HOME"]); v != "" {
			return filepath.Clean(v)
		}
		if v := strings.TrimSpace(env["XDG_CONFIG_HOME"]); v != "" {
			return filepath.Join(filepath.Clean(v), "harness-spi")
		}
		if runtime.GOOS == "windows" {
			if v := strings.TrimSpace(env["LOCALAPPDATA"]); v != "" {
				return filepath.Join(filepath.Clean(v), "harness-spi")
			}
		}
	}
	home := ResolveHomeDir(env)
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "harness-spi")
}

// BindingsPath returns the user bindings.json path under SPI home.
func BindingsPath(env map[string]string) string {
	root := ResolveSPIHome(env)
	if root == "" {
		return ""
	}
	return filepath.Join(root, "bindings.json")
}

// ContractSlug normalizes scoped contract IDs for directory paths.
func ContractSlug(contractID string) string {
	return strings.ReplaceAll(contractID, "/", "__")
}

// ContractProvidersDir returns ~/.config/harness-spi/contracts/<slug>/providers.
func ContractProvidersDir(contractID string, env map[string]string) string {
	root := ResolveSPIHome(env)
	if root == "" {
		return ""
	}
	return filepath.Join(root, "contracts", ContractSlug(contractID), "providers")
}

// DefaultSocketPath returns the Unix domain socket path for agent-messaging@1 IPC.
func DefaultSocketPath(env map[string]string) string {
	root := ResolveSPIHome(env)
	if root == "" {
		return ""
	}
	return filepath.Join(root, "run", "agent-bus-messaging.sock")
}

// ExpandTilde expands a leading ~ or ~/ using env HOME.
func ExpandTilde(val string, env map[string]string) string {
	home := ResolveHomeDir(env)
	if home == "" {
		return val
	}
	if val == "~" {
		return home
	}
	if strings.HasPrefix(val, "~/") || strings.HasPrefix(val, `~\`) {
		return filepath.Join(home, val[2:])
	}
	return val
}

// RealUserHomeDir returns the OS user's real home directory (ignoring overridden HOME env).
func RealUserHomeDir() string {
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.HomeDir) != "" {
		return filepath.Clean(u.HomeDir)
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return filepath.Clean(h)
	}
	return ""
}

// IsIsolatedSPIEnv returns true when env isolates SPI storage away from the user's real home,
// or when running inside a Go test binary without an explicit HARNESS_SPI_HOME override.
func IsIsolatedSPIEnv(env map[string]string) bool {
	if env != nil {
		if strings.TrimSpace(env["HARNESS_SPI_HOME"]) != "" {
			return true
		}
		if strings.TrimSpace(env["XDG_CONFIG_HOME"]) != "" {
			return true
		}
	}
	realHome := RealUserHomeDir()
	envHome := ""
	if env != nil {
		envHome = strings.TrimSpace(env["HOME"])
	}
	if envHome != "" && realHome != "" && filepath.Clean(envHome) != filepath.Clean(realHome) {
		return true
	}
	return false
}

// CanWriteGlobalSPIRegistry guards against test processes accidentally writing to the real user's ~/.config/harness-spi/.
func CanWriteGlobalSPIRegistry(env map[string]string) bool {
	if env != nil && strings.TrimSpace(env["HARNESS_SPI_NO_REGISTER"]) == "1" {
		return false
	}
	if IsIsolatedSPIEnv(env) {
		return true
	}
	// Running under `go test` without an isolated HOME or HARNESS_SPI_HOME must never touch global ~/.config/harness-spi/.
	if len(os.Args) > 0 && strings.HasSuffix(os.Args[0], ".test") {
		return false
	}
	return true
}

// CanReadGlobalSPIRegistry prevents un-isolated `go test` runs from reading the developer's personal ~/.config/harness-spi/.
func CanReadGlobalSPIRegistry(env map[string]string) bool {
	if IsIsolatedSPIEnv(env) {
		return true
	}
	if len(os.Args) > 0 && strings.HasSuffix(os.Args[0], ".test") {
		return false
	}
	return true
}

// PermissionCheck describes descriptor file permission validation.
type PermissionCheck struct {
	OK     bool
	Reason string
}

// CheckDescriptorPermissions enforces non-symlink, uid-owned, non-group/world-writable descriptors.
func CheckDescriptorPermissions(filePath string) PermissionCheck {
	if filePath == "" {
		return PermissionCheck{OK: false, Reason: "descriptor-missing"}
	}
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(filePath); err != nil {
			return PermissionCheck{OK: false, Reason: "descriptor-missing"}
		}
		return PermissionCheck{OK: true}
	}
	st, err := os.Lstat(filePath)
	if err != nil {
		return PermissionCheck{OK: false, Reason: "descriptor-missing"}
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return PermissionCheck{OK: false, Reason: "invalid-permissions: symlink descriptor rejected"}
	}
	if !st.Mode().IsRegular() || !descriptorOwnedByUser(st) {
		return PermissionCheck{OK: false, Reason: "invalid-permissions: expected a user-owned regular file"}
	}
	if st.Mode().Perm()&0o022 != 0 {
		return PermissionCheck{
			OK:     false,
			Reason: fmt.Sprintf("invalid-permissions: group/world writable mode %#o", st.Mode().Perm()),
		}
	}
	return PermissionCheck{OK: true}
}

// WriteJSONAtomic writes JSON with 0700 parent dir and 0600 file permissions atomically.
func WriteJSONAtomic[T any](filePath string, payload T) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	parent, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if opened, err := root.Stat("."); err != nil || !parent.IsDir() || !os.SameFile(parent, opened) {
		return errors.New("expected a stable SPI directory")
	}
	if err := root.Chmod(".", 0o700); err != nil {
		return err
	}

	// Multiple MCP requests can register the same descriptor concurrently.
	// Each writer owns a private sibling file until it publishes by rename.
	tmp := ".spi-" + rand.Text() + ".tmp"
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, filepath.Base(filePath))
}

// EnvFromOS snapshots os.Environ() into a map.
func EnvFromOS() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}
