// Package invitation validates credential-free broker routing hints shared by
// the CLI and chat. The recipient selects trust, login and peers independently.
package invitation

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

const (
	inviteVersion = "agent-bus/invite/v1"
	// MaxSize limits files and inline invitations to four KiB.
	MaxSize = 4096
)

// Document is the entire public wire format. It must never be merged into config.
type Document struct {
	Version   string `json:"version"`
	Server    string `json:"server"`
	Namespace string `json:"namespace"`
	Room      string `json:"room,omitempty"`
}

// Result reports the destination of an exclusively created file.
type Result struct {
	Document
	Path    string `json:"path"`
	Profile string `json:"profile,omitempty"`
	Agent   string `json:"agent,omitempty"`
}

// CreateOptions selects the public route and optional room hint.
type CreateOptions struct {
	Server    string `json:"server"`
	Namespace string `json:"namespace,omitempty"`
	Room      string `json:"room,omitempty"`
}

// Create validates a route without opening a connection or granting access.
func Create(opts CreateOptions) (Document, error) {
	invite := Document{Version: inviteVersion, Server: opts.Server, Namespace: opts.Namespace, Room: opts.Room}
	if invite.Namespace == "" {
		invite.Namespace = natsutil.DefaultNamespace
	}
	if err := invite.validate(); err != nil {
		return Document{}, err
	}
	return invite, nil
}

// WriteFile creates a new invitation file for the trusted CLI.
func WriteFile(path string, invite Document) error {
	if err := invite.validate(); err != nil {
		return err
	}
	return writeInviteFile(filepath.Dir(path), filepath.Base(path), invite)
}

func (i Document) validate() error {
	if i.Version != inviteVersion || !natsutil.NamespaceRe.MatchString(i.Namespace) || (i.Room != "" && !envelope.RoomRe.MatchString(i.Room)) {
		return buserr.New("usage", "invalid invitation version, namespace or room")
	}
	if !natsutil.ValidTLSServer(i.Server) {
		return buserr.New("usage", "expected a single tls://HOST:PORT without credentials, paths or options")
	}
	return nil
}

// Apply the same bounds and file identity checks to invitations, profiles
// and local CA bundles. Callers supply an error that discloses no contents.
func readRegular(path string, limit int64, invalid error) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, invalid
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, invalid
	}
	return data, nil
}

// ReadFile reads a regular invitation file without following a final symlink.
func ReadFile(path string) (Document, error) {
	data, err := readRegular(path, MaxSize, buserr.New("usage", "expected a regular invitation file up to 4 KiB"))
	if err != nil {
		return Document{}, err
	}
	return Parse(data)
}

// Parse accepts the same strict, size-bounded wire format from files and chat.
func Parse(data []byte) (Document, error) {
	var invite Document
	invalid := buserr.New("usage", "invalid invitation, expected only version, server, namespace and optional room")
	if len(data) > MaxSize {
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
	if err := invite.validate(); err != nil {
		return Document{}, err
	}
	return invite, nil
}

// Restrict writes to a new file under an explicitly selected directory. The
// user profile location is relative to the trusted config root, never the invite.
func writeInviteFile[T Document | Profile](base, name string, doc T) error {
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
