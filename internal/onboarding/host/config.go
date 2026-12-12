// Package host provisions a private, single-project Agent Bus deployment.
// Host state and login credentials stay outside the shared project checkout.
package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// Config is the credential-free, operator-owned host descriptor.
type Config struct {
	Name        string   `json:"name"`
	Namespace   string   `json:"namespace"`
	Room        string   `json:"room"`
	Owner       string   `json:"owner"`
	LocalAgents []string `json:"local_agents"`
	StateDir    string   `json:"state_dir"`
	Listen      string   `json:"listen"`
	ServerName  string   `json:"server_name"`
}

// Guest identifies one restricted login and all addresses it controls.
// The first agent is always the guest's own operator address.
type Guest struct {
	Login  string   `json:"login"`
	Agents []string `json:"agents"`
}

type inventory struct {
	Host   Config  `json:"host"`
	Guests []Guest `json:"guests"`
}

var (
	nameRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	dnsLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

func validName(s string) bool {
	return nameRE.MatchString(s) && !canonical.UnsafeKeys[s] && s != "authority" && s != "ops" && filepath.IsLocal(s)
}

func validHost(s string) bool {
	if ip, err := netip.ParseAddr(s); err == nil {
		return ip.Zone() == "" && !ip.IsUnspecified() && !ip.IsMulticast()
	}
	if len(s) > 253 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func decode[T any](data []byte, out *T) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("invalid host JSON")
	}
	return nil
}

// Load resolves a relative state directory against the descriptor, never the process CWD.
func Load(filename string) (Config, error) {
	var c Config
	info, e := os.Lstat(filename)
	if e != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return Config{}, errors.New("expected a regular host descriptor up to 64 KiB")
	}
	data, e := os.ReadFile(filename)
	if e != nil || decode(data, &c) != nil {
		return Config{}, errors.New("cannot read host configuration")
	}
	listen, e := netip.ParseAddrPort(c.Listen)
	if e != nil || !listen.Addr().IsLoopback() || listen.Addr().Zone() != "" || listen.Port() == 0 {
		return Config{}, errors.New("listen must be a numeric loopback address and nonzero port")
	}
	if !validHost(c.ServerName) || !nameRE.MatchString(c.Name) || strings.TrimSpace(c.StateDir) == "" || !natsutil.NamespaceRe.MatchString(c.Namespace) || c.Room == "" {
		return Config{}, errors.New("invalid host name, server_name, state_dir, room or namespace")
	}
	if _, e := invitation.Create(invitation.CreateOptions{Server: "tls://" + net.JoinHostPort(c.ServerName, strconv.Itoa(int(listen.Port()))), Namespace: c.Namespace, Room: c.Room}); e != nil {
		return Config{}, errors.New("invalid invitation route")
	}
	if !filepath.IsAbs(c.StateDir) {
		c.StateDir = filepath.Join(filepath.Dir(filename), c.StateDir)
	}
	c.StateDir, e = filepath.Abs(c.StateDir)
	if e != nil || filepath.Dir(c.StateDir) == c.StateDir {
		return Config{}, errors.New("invalid private state directory")
	}
	if err := (inventory{Host: c}).validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func (c Config) local() []string { return append([]string{c.Owner}, c.LocalAgents...) }
func (c Config) file(parts ...string) string {
	return filepath.Join(c.StateDir, filepath.Join(parts...))
}

func (s inventory) principals() []natsutil.PrincipalSpec {
	var people []natsutil.PrincipalSpec
	for _, id := range s.Host.local() {
		people = append(people, natsutil.PrincipalSpec{Login: id, Agents: []string{id}})
	}
	for _, g := range s.Guests {
		people = append(people, natsutil.PrincipalSpec{Login: g.Login, Agents: g.Agents})
	}
	return people
}

func (s inventory) spec() natsutil.BrokerSpec {
	ops := false
	return natsutil.BrokerSpec{Namespace: s.Host.Namespace, People: s.principals(), Ops: &ops}
}

func (s inventory) validate() error {
	for _, entry := range s.principals() {
		if len(entry.Agents) < 1 || len(entry.Agents) > 32 || entry.Login != entry.Agents[0] {
			return errors.New("invalid operator and agent assignment")
		}
		for _, id := range entry.Agents {
			if !validName(id) {
				return errors.New("invalid or reserved operator or agent name")
			}
		}
	}
	if _, e := natsutil.CheckSpec(s.spec()); e != nil {
		return errors.New("duplicate login, password variable or agent assignment")
	}
	return nil
}

func (c Config) load() (inventory, error) {
	var s inventory
	data, e := privateRead(c.file("guests.json"))
	if e != nil {
		return s, e
	}
	if decode(data, &s) != nil {
		return inventory{}, errors.New("invalid host inventory")
	}
	before, _ := json.Marshal(s.Host)
	after, _ := json.Marshal(c)
	if !bytes.Equal(before, after) {
		return inventory{}, errors.New("host configuration does not match its private state")
	}
	return s, s.validate()
}

// Guest returns only an approved remote login. Local identities never qualify for pickup.
func (c Config) Guest(login string) (Guest, error) {
	if !validName(login) || slices.Contains(c.local(), login) {
		return Guest{}, errors.New("guest login required")
	}
	if e := privateDir(c.StateDir, false); e != nil {
		return Guest{}, e
	}
	s, e := c.load()
	if e != nil {
		return Guest{}, e
	}
	for _, g := range s.Guests {
		if g.Login == login {
			return g, nil
		}
	}
	return Guest{}, errors.New("guest has not been provisioned")
}
