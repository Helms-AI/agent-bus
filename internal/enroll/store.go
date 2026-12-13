package enroll

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

const (
	KeychainPrefix = "agent-bus/"
	B64Marker      = "b64:"
)

var (
	keyRe             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}(?:/[A-Za-z0-9][A-Za-z0-9._-]{0,63}){1,2}$`)
	b64Re             = regexp.MustCompile(`^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$`)
	hexEvenRe         = regexp.MustCompile(`^(?:[0-9a-fA-F]{2})+$`)
	keychainAccountRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
)

// CredentialStore persists agent and adapter secrets without exposing them to callers' logs.
type CredentialStore interface {
	Get(key string) (string, bool, error)
	Set(key, value string) error
	Delete(key string) error
	Describe() string
	Health() map[string]any
}

func checkCredKey(key string) (string, error) {
	if key == "" || !keyRe.MatchString(key) {
		show := key
		if len(show) > 80 {
			show = show[:80]
		}
		return "", buserr.New("bad_key", "bad credential key "+show)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == ".." || seg == "." {
			return "", buserr.New("bad_key", "bad credential key "+key)
		}
	}
	return key, nil
}

// EnvStore is a read-only credential store backed by an environment variable lookup map.
type EnvStore struct {
	Env map[string]string
	Map map[string]string
}

func (e *EnvStore) envGet(name string) string {
	if e.Env != nil {
		return e.Env[name]
	}
	return os.Getenv(name)
}

func (e *EnvStore) Get(key string) (string, bool, error) {
	if _, err := checkCredKey(key); err != nil {
		return "", false, err
	}
	envName := e.Map[key]
	if envName == "" {
		return "", false, nil
	}
	val := e.envGet(envName)
	if val == "" {
		return "", false, nil
	}
	return val, true, nil
}

func (e *EnvStore) Set(string, string) error {
	return buserr.New("store_readonly", "the environment store is read-only")
}

func (e *EnvStore) Delete(string) error {
	return buserr.New("store_readonly", "the environment store is read-only")
}

func (e *EnvStore) Describe() string { return "environment" }
func (e *EnvStore) Health() map[string]any {
	return map[string]any{"ok": true, "type": "env", "readOnly": true}
}

// InsideRepo reports whether dir (or any ancestor below home) sits inside a .git work tree.
func InsideRepo(dir, home string) bool {
	if home == "" {
		h, _ := os.UserHomeDir()
		home = h
	}
	d, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	stop, _ := filepath.Abs(home)
	for {
		if stop != "" && d == stop {
			return false
		}
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return true
		}
		up := filepath.Dir(d)
		if up == d {
			return false
		}
		d = up
	}
}

// CredentialDir resolves the host credential store path purely from environment variables and home.
func CredentialDir(env map[string]string) string {
	lookup := func(k string) string {
		if env != nil {
			return env[k]
		}
		return os.Getenv(k)
	}
	expand := func(p string) string {
		if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
			home := lookup("HOME")
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
		return p
	}
	if d := lookup("AGENT_BUS_CREDENTIAL_DIR"); d != "" {
		abs, err := filepath.Abs(expand(d))
		if err == nil {
			return abs
		}
		return expand(d)
	}
	home := lookup("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	base := lookup("XDG_STATE_HOME")
	if base != "" {
		base = expand(base)
	} else {
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "agent-bus", "credentials")
}

// FileStore stores each credential in its own 0600 file inside a 0700 directory outside any git repo.
type FileStore struct {
	Dir string
}

// NewFileStore constructs a FileStore after verifying dir does not reside inside a git work tree.
func NewFileStore(dir, home string) (*FileStore, error) {
	if InsideRepo(dir, home) {
		return nil, buserr.New("store_in_repo", fmt.Sprintf("refusing to keep credentials under %s: it is inside a git work tree", dir))
	}
	return &FileStore{Dir: dir}, nil
}

func (f *FileStore) filePath(key string) (string, error) {
	clean, err := checkCredKey(key)
	if err != nil {
		return "", err
	}
	parts := append([]string{f.Dir}, strings.Split(clean, "/")...)
	return filepath.Join(parts...), nil
}

func (f *FileStore) Get(key string) (string, bool, error) {
	p, err := f.filePath(key)
	if err != nil {
		return "", false, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, buserr.New("store_failed", "cannot read the credential file for "+key)
	}
	return string(b), true, nil
}

func (f *FileStore) Set(key, value string) error {
	p, err := f.filePath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return buserr.Wrap("store_failed", "cannot create credential store directory", err)
	}
	_ = os.Chmod(f.Dir, 0o700)
	parent := filepath.Dir(p)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return buserr.Wrap("store_failed", "cannot create credential directory", err)
	}
	_ = os.Chmod(parent, 0o700)
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmp := fmt.Sprintf("%s.%d.%s.tmp", p, os.Getpid(), hex.EncodeToString(rb[:]))
	fd, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return buserr.Wrap("store_failed", "cannot stage credential file", err)
	}
	_, werr := fd.WriteString(value)
	cerr := fd.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return buserr.New("store_failed", "cannot write credential file")
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return buserr.Wrap("store_failed", "cannot commit credential file", err)
	}
	return nil
}

func (f *FileStore) Delete(key string) error {
	p, err := f.filePath(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (f *FileStore) Describe() string {
	return fmt.Sprintf("file under %s (mode 0600)", f.Dir)
}

func (f *FileStore) Health() map[string]any {
	st, err := os.Stat(f.Dir)
	if os.IsNotExist(err) {
		return map[string]any{"ok": true, "type": "file", "dir": f.Dir, "exists": false}
	}
	if err != nil {
		return map[string]any{"ok": false, "type": "file", "code": "store_failed", "detail": err.Error()}
	}
	if !st.IsDir() {
		return map[string]any{"ok": false, "type": "file", "code": "store_failed", "detail": "credential store path is not a directory"}
	}
	if runtime.GOOS != "windows" && (st.Mode().Perm()&0o077) != 0 {
		return map[string]any{"ok": false, "type": "file", "code": "insecure_permissions", "detail": "credential store directory must be mode 0700"}
	}
	return map[string]any{"ok": true, "type": "file", "dir": f.Dir, "exists": true}
}

// CommandResult captures the outcome of running an OS credential backend helper.
type CommandResult struct {
	Status int
	Stdout string
	Err    error
}

// CommandRunner allows KeychainStore to be injected with a test runner without touching the real keychain.
type CommandRunner func(args []string, stdin string) CommandResult

func defaultSecurityRun(args []string, stdin string) CommandResult {
	cmd := exec.Command("security", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
			err = nil
		} else {
			code = -1
		}
	}
	return CommandResult{Status: code, Stdout: out.String(), Err: err}
}

// DecodeLegacyHex decodes old hex-printed multi-line macOS keychain values (e.g. PEM keys).
func DecodeLegacyHex(raw string) (string, bool) {
	if !hexEvenRe.MatchString(raw) {
		return "", false
	}
	dec, err := hex.DecodeString(raw)
	if err != nil || !utf8.Valid(dec) {
		return "", false
	}
	text := string(dec)
	if !strings.Contains(text, "\n") {
		return "", false
	}
	for _, r := range text {
		if r != '\n' && r != '\r' && r != '\t' && (r < 0x20 || r == 0x7f) {
			return "", false
		}
	}
	return text, true
}

func isPlainPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// NeedsMarker reports whether value requires b64: wrapping inside macOS keychain storage.
func NeedsMarker(value string) bool {
	if !isPlainPrintableASCII(value) || strings.HasPrefix(value, B64Marker) {
		return true
	}
	_, ok := DecodeLegacyHex(value)
	return ok
}

// KeychainStore backs credentials with macOS security CLI (`security -i`).
type KeychainStore struct {
	Run     CommandRunner
	Account string
}

// NewKeychainStore creates a KeychainStore targeting account (sanitized if needed).
func NewKeychainStore(account string, run CommandRunner) *KeychainStore {
	if run == nil {
		run = defaultSecurityRun
	}
	if account == "" {
		if u := os.Getenv("USER"); u != "" {
			account = u
		} else {
			account = "agent-bus"
		}
	}
	acct := account
	if !keychainAccountRe.MatchString(account) {
		sum := sha256.Sum256([]byte(account))
		acct = "encoded:" + hex.EncodeToString(sum[:])
	}
	return &KeychainStore{Run: run, Account: acct}
}

func (k *KeychainStore) service(key string) (string, error) {
	clean, err := checkCredKey(key)
	if err != nil {
		return "", err
	}
	return KeychainPrefix + clean, nil
}

func (k *KeychainStore) Get(key string) (string, bool, error) {
	svc, err := k.service(key)
	if err != nil {
		return "", false, err
	}
	r := k.Run([]string{"find-generic-password", "-a", k.Account, "-s", svc, "-w"}, "")
	if r.Status == 44 {
		return "", false, nil
	}
	if r.Status != 0 || r.Err != nil {
		return "", false, buserr.New("store_failed", fmt.Sprintf("the keychain could not read %s (exit %d)", key, r.Status))
	}
	raw := strings.TrimSuffix(strings.TrimSuffix(r.Stdout, "\n"), "\r")
	if strings.HasPrefix(raw, B64Marker) {
		body := raw[len(B64Marker):]
		if b64Re.MatchString(body) {
			dec, err := base64.StdEncoding.DecodeString(body)
			if err == nil {
				return string(dec), true, nil
			}
		}
	}
	if dec, ok := DecodeLegacyHex(raw); ok {
		return dec, true, nil
	}
	return raw, true, nil
}

func (k *KeychainStore) Set(key, value string) error {
	svc, err := k.service(key)
	if err != nil {
		return err
	}
	payload := value
	if NeedsMarker(value) {
		payload = B64Marker + base64.StdEncoding.EncodeToString([]byte(value))
	}
	hexPayload := hex.EncodeToString([]byte(payload))
	line := fmt.Sprintf("add-generic-password -U -a %s -s %s -X %s\n", k.Account, svc, hexPayload)
	r := k.Run([]string{"-i"}, line)
	if r.Status != 0 || r.Err != nil {
		return buserr.New("store_failed", fmt.Sprintf("the keychain could not store %s (exit %d)", key, r.Status))
	}
	return nil
}

func (k *KeychainStore) Delete(key string) error {
	svc, err := k.service(key)
	if err != nil {
		return err
	}
	r := k.Run([]string{"delete-generic-password", "-a", k.Account, "-s", svc}, "")
	if r.Status != 0 && r.Status != 44 {
		return buserr.New("store_failed", fmt.Sprintf("the keychain could not delete %s (exit %d)", key, r.Status))
	}
	return nil
}

func (k *KeychainStore) Describe() string { return "macOS keychain" }

func (k *KeychainStore) Health() map[string]any {
	if KeychainAvailable(k.Run) {
		return map[string]any{"ok": true, "type": "keychain"}
	}
	return map[string]any{"ok": false, "type": "keychain", "code": "store_failed", "detail": "macOS security tool is unavailable"}
}

// KeychainAvailable probes whether the macOS `security` tool runs without spawn error.
func KeychainAvailable(run CommandRunner) bool {
	if run == nil {
		run = defaultSecurityRun
	}
	r := run([]string{"help"}, "")
	return r.Err == nil
}

// OpenStoreOptions configures OpenStore.
type OpenStoreOptions struct {
	Type     string
	Env      map[string]string
	Platform string
	Home     string
	Account  string
	Run      CommandRunner
}

// OpenStore opens the configured credential store (`auto` picks keychain on darwin when available, else file).
func OpenStore(opts OpenStoreOptions) (CredentialStore, error) {
	want := opts.Type
	if want == "" {
		if opts.Env != nil {
			want = opts.Env["AGENT_BUS_CREDENTIAL_STORE"]
		} else {
			want = os.Getenv("AGENT_BUS_CREDENTIAL_STORE")
		}
	}
	if want == "" {
		want = "auto"
	}
	platform := opts.Platform
	if platform == "" {
		platform = runtime.GOOS
	}
	switch want {
	case "auto":
		if platform == "darwin" && KeychainAvailable(opts.Run) {
			return NewKeychainStore(opts.Account, opts.Run), nil
		}
		return NewFileStore(CredentialDir(opts.Env), opts.Home)
	case "file":
		return NewFileStore(CredentialDir(opts.Env), opts.Home)
	case "keychain":
		return NewKeychainStore(opts.Account, opts.Run), nil
	default:
		return nil, buserr.New("bad_config", "unknown credential store "+want)
	}
}
