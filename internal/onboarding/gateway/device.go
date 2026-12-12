// Package gateway limits a private broker and credential pickup to approved
// devices. The optional Tailscale adapter is used only by an operator host.
package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type device struct {
	StableID          string
	Machine           string
	User              int64
	Name              string
	MachineAuthorized bool
	Addresses         []netip.Prefix
}

type identity struct {
	Node        device
	UserProfile struct {
		ID        int64
		LoginName string
	}
}

type network struct {
	BackendState string
	Self         struct {
		DNSName      string
		TailscaleIPs []netip.Addr
	}
}

type directory interface {
	lookup(context.Context, netip.Addr) (identity, error)
	status(context.Context) (network, error)
}

type tailnet struct{}

func inspect[T any](ctx context.Context, args ...string) (T, error) {
	var result T
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	binary, err := exec.LookPath("tailscale")
	if err != nil || !filepath.IsAbs(binary) {
		return result, errors.New("install Tailscale and put its executable on PATH")
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	// Never forward broker, extension or harness credentials to the directory.
	cmd.Env = []string{}
	for _, key := range []string{"HOME", "PATH", "USERPROFILE", "SystemRoot", "LOCALAPPDATA", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	data, err := cmd.Output()
	if err != nil || json.Unmarshal(data, &result) != nil {
		return result, denied
	}
	return result, nil
}

func (tailnet) lookup(ctx context.Context, ip netip.Addr) (identity, error) {
	return inspect[identity](ctx, "whois", "--json", ip.String())
}
func (tailnet) status(ctx context.Context) (network, error) {
	return inspect[network](ctx, "status", "--json")
}

type binding struct {
	Login    string    `json:"login"`
	Device   device    `json:"device"`
	Deadline time.Time `json:"pickup_expires"`
}

var idPattern = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,63}$")
var denied = errors.New("device is not authorized")

func (d device) allowed(ip netip.Addr) bool {
	if !ip.IsValid() || !d.MachineAuthorized || len(d.Machine) < 32 || d.User <= 0 || d.StableID == "" || d.Name == "" {
		return false
	}
	return slices.Contains(d.Addresses, netip.PrefixFrom(ip, ip.BitLen()))
}

func (g binding) match(ip netip.Addr, w identity) bool {
	return g.Device.allowed(ip) && w.Node.allowed(ip) && g.Device.Machine == w.Node.Machine &&
		g.Device.User == w.Node.User && w.UserProfile.ID == w.Node.User && g.Device.StableID == w.Node.StableID
}

// Hash independent of guest-provided names. Derive an index for each approved
// device by its stable node ID after a fresh check of the source address.
func bindingPath(id string) string {
	return filepath.Join("devices", fmt.Sprintf("%x.json", sha256.Sum256([]byte(id))))
}

type registry struct {
	root      *os.Root
	directory directory
}

func (r registry) load(id string) (binding, error) {
	name := bindingPath(id)
	info, err := r.root.Lstat(name)
	if err != nil {
		return binding{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 16384 {
		return binding{}, denied
	}
	var b binding
	data, e := r.root.ReadFile(name)
	if e != nil || json.Unmarshal(data, &b) != nil || !idPattern.MatchString(b.Login) || b.Device.StableID != id {
		return binding{}, denied
	}
	return b, nil
}

func (r registry) verify(ctx context.Context, ip netip.Addr) (binding, error) {
	who, err := r.directory.lookup(ctx, ip)
	if err != nil || !who.Node.allowed(ip) {
		return binding{}, denied
	}
	b, err := r.load(who.Node.StableID)
	if err != nil || !b.match(ip, who) {
		return binding{}, denied
	}
	return b, nil
}

func (r registry) pair(ctx context.Context, req pairRequest) (binding, bool, error) {
	who, err := r.directory.lookup(ctx, req.address)
	if err != nil || !who.Node.allowed(req.address) || who.UserProfile.ID != who.Node.User ||
		!strings.EqualFold(who.UserProfile.LoginName, req.account) || req.account == "" || !strings.EqualFold(strings.Split(who.Node.Name, ".")[0], req.device) {
		return binding{}, false, denied
	}
	b, err := r.load(who.Node.StableID)
	if err == nil && b.Login == req.login && b.match(req.address, who) {
		return b, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return binding{}, false, denied
	}
	// Permanent claim marker and device binding are distinct. Re-running a
	// pairing never resets the pickup window or reissues a consumed secret.
	b = binding{req.login, who.Node, time.Now().UTC().Add(24 * time.Hour)}
	if !req.apply {
		return b, false, nil
	}
	data, err := json.Marshal(b)
	if err != nil {
		return binding{}, false, err
	}
	if err := r.root.MkdirAll("devices", 0700); err != nil {
		return binding{}, false, err
	}
	name := bindingPath(who.Node.StableID)
	if err := exclusive(r.root, filepath.Join("devices", req.login+".owner"), []byte(who.Node.StableID)); err != nil {
		return binding{}, false, errors.New("guest already paired or cannot reserve device")
	}
	if err := exclusive(r.root, name, data); err != nil {
		_ = r.root.Remove(filepath.Join("devices", req.login+".owner"))
		return binding{}, false, err
	}
	return b, true, nil
}

func exclusive(root *os.Root, path string, data []byte) error {
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = root.Remove(path)
	}
	return err
}
