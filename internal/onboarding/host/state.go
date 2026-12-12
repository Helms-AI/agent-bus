package host

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

type credentials map[string]string

func privateDir(path string, create bool) error {
	if create && os.MkdirAll(path, 0700) != nil {
		return errors.New("cannot create host state")
	}
	info, e := os.Lstat(path)
	if e != nil || !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return errors.New("host state requires a private directory")
	}
	return nil
}

func privateRead(path string) ([]byte, error) {
	info, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe host state file")
	}
	return os.ReadFile(path)
}

func replace(path string, b []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".stage-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func save[T any](filename string, value T) error {
	data, e := json.MarshalIndent(value, "", "  ")
	if e != nil {
		return e
	}
	return replace(filename, append(data, '\n'))
}

func (s inventory) passwords() (credentials, error) {
	data, e := privateRead(s.Host.file("broker.env"))
	if e != nil {
		return nil, errors.New("missing private credentials")
	}
	byKey := map[string]string{}
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !ok || len(value) != 65 || value[0] != 'p' || byKey[key] != "" {
			return nil, errors.New("invalid broker credential file")
		}
		if _, e := hex.DecodeString(value[1:]); e != nil {
			return nil, errors.New("invalid credential encoding")
		}
		byKey[key] = value
	}
	pass := make(credentials)
	for _, id := range s.logins() {
		key := natsutil.PasswordVariable(id)
		if byKey[key] == "" {
			return nil, errors.New("missing broker credential")
		}
		pass[id] = byKey[key]
		delete(byKey, key)
	}
	if len(byKey) > 0 {
		return nil, errors.New("unexpected broker credential, check for interrupted update")
	}
	return pass, nil
}

func (s inventory) logins() []string {
	ids := []string{"authority"}
	for _, p := range s.principals() {
		ids = append(ids, p.Login)
	}
	return ids
}

func (s inventory) encodePasswords(pass credentials) []byte {
	var b bytes.Buffer
	for _, id := range s.logins() {
		fmt.Fprintf(&b, "%s=%s\n", natsutil.PasswordVariable(id), pass[id])
	}
	return b.Bytes()
}

func (s inventory) commit(pass credentials, previous *inventory) error {
	c := s.Host
	if e := replace(c.file("broker.env"), s.encodePasswords(pass)); e != nil {
		return e
	}
	// Publishing guests is the commit point. A pickup can never see a new
	// guest until their private room, mailbox and restricted login are ready.
	if e := save(c.file("guests.json"), s); e != nil {
		if previous == nil {
			_ = os.Remove(c.file("broker.env"))
		} else if restore := replace(c.file("broker.env"), previous.encodePasswords(pass)); restore != nil {
			return errors.New("cannot restore previous broker credentials")
		}
		return errors.New("cannot publish guest inventory")
	}
	return nil
}

func (s inventory) generate(pass credentials) {
	for _, id := range s.logins() {
		if pass[id] == "" {
			var key [32]byte
			rand.Read(key[:])
			pass[id] = "p" + hex.EncodeToString(key[:])
		}
	}
}
