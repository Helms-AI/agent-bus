package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

const (
	inviteVersion = "agent-bus/invite/v1"
	maxInviteSize = 4096
)

var (
	inviteHostLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	inviteEnvName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// Invitations are routing hints. Never merge them into a configuration object.
type brokerInvite struct {
	Version   string `json:"version"`
	Server    string `json:"server"`
	Namespace string `json:"namespace"`
	Room      string `json:"room,omitempty"`
}

type inviteResult struct {
	brokerInvite
	Path    string `json:"path"`
	Profile string `json:"profile,omitempty"`
	Agent   string `json:"agent,omitempty"`
}

func cmdInvite(rt *Runtime, args []string, flags ParsedFlags) error {
	if len(args) != 1 || (args[0] != "create" && args[0] != "join") {
		return buserr.New("usage", "use invite create or invite join (see --help)")
	}
	allowed := []string{"server", "namespace", "room", "out", "json"}
	if args[0] == "join" {
		allowed = []string{"in", "profile", "trust-server", "login", "password-env", "agent", "peers", "ca-file", "config", "json"}
	}
	for key := range flags.Explicit {
		if !slices.Contains(allowed, key) || (key != "json" && (len(flags.Strs(key)) != 1 || flags.Str(key) == "")) {
			return buserr.New("usage", "unexpected, empty or repeated invite option (see --help)")
		}
	}
	if args[0] == "join" {
		return joinInvite(rt, flags)
	}
	if flags.Str("out") == "" {
		return buserr.New("usage", "invite create requires --out FILE")
	}
	invite := brokerInvite{
		Version: inviteVersion, Server: flags.Str("server"), Namespace: flags.Str("namespace"), Room: flags.Str("room"),
	}
	if invite.Namespace == "" {
		invite.Namespace = natsutil.DefaultNamespace
	}
	if err := invite.validate(); err != nil {
		return err
	}
	path := invitePath(rt.CWD, flags.Str("out"))
	if err := writeInviteFile(filepath.Dir(path), filepath.Base(path), invite); err != nil {
		return err
	}
	rt.print(flags, inviteResult{brokerInvite: invite, Path: path},
		fmt.Sprintf("Created %s for %s (%s). Share credentials and verify the broker address separately.", path, invite.Server, invite.Namespace))
	return nil
}

func (i brokerInvite) validate() error {
	if i.Version != inviteVersion || !natsutil.NamespaceRe.MatchString(i.Namespace) || (i.Room != "" && !envelope.RoomRe.MatchString(i.Room)) {
		return buserr.New("usage", "invalid invitation version, namespace or room")
	}
	if !validInviteServer(i.Server) {
		return buserr.New("usage", "expected a single tls://HOST:PORT without credentials, paths or options")
	}
	return nil
}

// Accept only a literal TLS authority. In particular, NATS treats commas as
// additional dial targets, and URL parsers may normalize escaped delimiters.
func validInviteServer(server string) bool {
	authority, ok := strings.CutPrefix(server, "tls://")
	host, port, err := net.SplitHostPort(authority)
	n, parseErr := strconv.ParseUint(port, 10, 16)
	if !ok || err != nil || parseErr != nil || n == 0 || net.JoinHostPort(host, port) != authority {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) > 253 {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if !inviteHostLabel.MatchString(part) {
			return false
		}
	}
	return true
}

func invitePath(cwd, name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(cwd, name)
}

func readInvite(path string) (brokerInvite, error) {
	var invite brokerInvite
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxInviteSize {
		return invite, buserr.New("usage", "expected a regular invitation file up to 4 KiB")
	}
	file, err := os.Open(path)
	if err != nil {
		return invite, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxInviteSize+1))
	invalid := buserr.New("usage", "invalid invitation file, expected only version, server, namespace and optional room")
	if err != nil || len(data) > maxInviteSize {
		return invite, invalid
	}

	// DisallowUnknownFields alone permits duplicates and case-insensitive keys.
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return invite, invalid
	}
	keys := map[string]*string{
		"version": &invite.Version, "server": &invite.Server, "namespace": &invite.Namespace, "room": &invite.Room,
	}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		field := keys[key]
		if err != nil || !ok || field == nil || dec.Decode(field) != nil || *field == "" {
			return invite, invalid
		}
		delete(keys, key)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return invite, invalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return invite, invalid
	}
	return invite, invite.validate()
}

// Restrict writes to a new file under an explicitly selected directory. The
// user profile location is relative to the trusted config root, never the invite.
func writeInviteFile[T brokerInvite | inviteProfile](base, name string, doc T) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	if dir := filepath.Dir(name); dir != "." {
		if err := root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
			return buserr.New("bad_config", "profiles must be a directory, not a symbolic link")
		}
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return buserr.New("usage", "destination already exists, choose a new file or profile name")
	}
	if err != nil {
		return err
	}
	_, writeErr := f.Write(append(data, '\n'))
	return errors.Join(writeErr, f.Close())
}
