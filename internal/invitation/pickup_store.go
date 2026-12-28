package invitation

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const maxPickupSize = 512

var (
	badStorage        = buserr.New("bad_config", "expected a private credentials directory and an exclusive owner-only credential file")
	missingCredential = buserr.New("usage", "supply the dedicated invitation password variable through a secret manager or complete invite pickup first")
)

type pickupScope struct {
	host, login, name string
	roots             *x509.CertPool
}

func trustedPickup(opts CheckOptions, doc Profile) (pickupScope, error) {
	invalid := buserr.New("bad_config", "pickup requires a verified DNS broker and an accepted guest profile with one trusted private CA in the configuration directory")
	host, _, err := net.SplitHostPort(strings.TrimPrefix(opts.TrustServer, "tls://"))
	if err != nil || net.ParseIP(host) != nil || doc.Operator == nil || doc.Operator.Handle != doc.Mailbox.User || doc.Operator.Source != "explicit" || doc.Mailbox.TLS.CAFile == "" {
		return pickupScope{}, invalid
	}
	if _, err := identity.ValidateOperator(doc.Operator); err != nil {
		return pickupScope{}, invalid
	}
	data, err := readRegular(doc.Mailbox.TLS.CAFile, 1<<20, invalid)
	if err != nil {
		return pickupScope{}, invalid
	}
	data = bytes.TrimSpace(data)
	if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
		return pickupScope{}, invalid
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return pickupScope{}, invalid
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
		return pickupScope{}, invalid
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	// Both accepted profiles share one broker login. Changing the broker
	// address or trusted CA selects a different credential, even for that login.
	hash := sha256.Sum256(append([]byte(opts.TrustServer+"\x00"), ca.Raw...))
	name := doc.Mailbox.User + "-" + hex.EncodeToString(hash[:]) + ".password"
	if !filepath.IsLocal(name) {
		return pickupScope{}, invalid
	}
	return pickupScope{host: host, login: doc.Mailbox.User, name: name, roots: roots}, nil
}

func openCredentials(env map[string]string, create bool) (*os.Root, error) {
	path, err := config.TargetUserConfigPath(env, "")
	if err != nil {
		return nil, badStorage
	}
	base, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, badStorage
	}
	defer base.Close()
	if create {
		if err := makeCredentials(base); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, badStorage
		}
	}
	info, err := base.Lstat("credentials")
	if !create && errors.Is(err, os.ErrNotExist) {
		return nil, missingCredential
	}
	if err != nil || !privateCredential(info, true) {
		return nil, badStorage
	}
	dir, err := base.OpenRoot("credentials")
	if err != nil {
		return nil, badStorage
	}
	handle, openErr := dir.Open(".")
	if openErr != nil {
		dir.Close()
		return nil, badStorage
	}
	defer handle.Close()
	current, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, current) || !privateCredential(current, true) || !privateHandle(handle, true) {
		dir.Close()
		return nil, badStorage
	}
	return dir, nil
}

func validPickup(value []byte) bool {
	if len(value) < 24 || len(value) > maxPickupSize {
		return false
	}
	for _, c := range value {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func storedValue(dir *os.Root, name string) ([]byte, error) {
	info, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, missingCredential
	}
	if err != nil || !privateCredential(info, false) || info.Size() < 24 || info.Size() > maxPickupSize {
		return nil, badStorage
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, badStorage
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(current, info) || !privateCredential(current, false) || !privateHandle(f, false) {
		return nil, badStorage
	}
	value, err := io.ReadAll(io.LimitReader(f, maxPickupSize+1))
	if err != nil || !validPickup(value) {
		clear(value)
		return nil, badStorage
	}
	return value, nil
}

// Resolve only a pre-existing scoped file. A check or startup must never issue
// a network claim or create a credential directory on a guest's behalf.
func guestPassword(env map[string]string, opts CheckOptions, doc Profile) (string, error) {
	password, _, err := resolveGuestPassword(env, opts, doc)
	return password, err
}

// Keep the CA used to identify the credential pinned through invite_check.
// A second read by pathname could observe a replacement certificate.
func resolveGuestPassword(env map[string]string, opts CheckOptions, doc Profile) (string, *x509.CertPool, error) {
	if value := env[opts.PasswordEnv]; value != "" {
		return value, nil, nil
	}
	scope, err := trustedPickup(opts, doc)
	if err != nil {
		return "", nil, missingCredential
	}
	dir, err := openCredentials(env, false)
	if err != nil {
		return "", nil, err
	}
	defer dir.Close()
	value, err := storedValue(dir, scope.name)
	if err != nil {
		return "", nil, err
	}
	defer clear(value)
	password := string(value)
	secrets.RegisterSecret(password)
	return password, scope.roots, nil
}

// WithGuestCredential returns an in-process environment scoped to one verified
// isolated profile. Never log or serialize the returned environment.
func WithGuestCredential(env map[string]string, opts CheckOptions) (map[string]string, error) {
	if !natsutil.ValidTLSServer(opts.TrustServer) || opts.TrustServer != env["AGENT_BUS_INVITE_SERVER"] || !PasswordName.MatchString(opts.PasswordEnv) {
		return nil, buserr.New("usage", "pin AGENT_BUS_INVITE_SERVER and supply a dedicated invitation password variable name")
	}
	doc, err := checkedProfile(env, opts)
	if err != nil {
		return nil, err
	}
	pw, err := guestPassword(env, opts, doc)
	if err != nil {
		return nil, err
	}
	local := maps.Clone(env)
	local[opts.PasswordEnv] = pw
	return local, nil
}
