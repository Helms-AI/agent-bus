package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ryanhelms/agent-bus/internal/invitation"
	"github.com/ryanhelms/agent-bus/internal/onboarding/host"
)

type service struct {
	registry
	cfg              host.Config
	port, pickupPort string
}

type pairRequest struct {
	login, account, device string
	address                netip.Addr
	apply                  bool
}

type pairResult struct {
	Login      string              `json:"login"`
	Agents     []string            `json:"agents"`
	Paired     bool                `json:"paired"`
	Created    bool                `json:"created"`
	Consumed   bool                `json:"consumed"`
	Expires    *time.Time          `json:"pickup_expires,omitempty"`
	Invitation invitation.Document `json:"invitation"`
	PublicCA   string              `json:"public_ca"`
	CASHA256   string              `json:"ca_sha256"`
	Endpoint   string              `json:"pickup_url"`
}

func (s service) certificate() (tls.Certificate, []byte, error) {
	dir := filepath.Join(s.cfg.StateDir, "certs")
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem"))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	ca, err := s.root.ReadFile(filepath.Join("certs", "ca.pem"))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	block, _ := pem.Decode(ca)
	if block == nil || block.Type != "CERTIFICATE" || cert.Leaf == nil {
		return tls.Certificate{}, nil, denied
	}
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !root.IsCA {
		return tls.Certificate{}, nil, denied
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	if _, err = cert.Leaf.Verify(x509.VerifyOptions{DNSName: s.cfg.ServerName, Roots: pool}); err != nil {
		return tls.Certificate{}, nil, err
	}
	// Re-encode only the public certificate. Never return trailing PEM material.
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}), nil
}

func (s service) prepare(ctx context.Context, req pairRequest, ca []byte) (pairResult, error) {
	guest, err := s.cfg.Guest(req.login)
	if err != nil {
		return pairResult{}, err
	}
	doc, err := invitation.Create(invitation.CreateOptions{Namespace: s.cfg.Namespace, Room: s.cfg.Room, Server: "tls://" + net.JoinHostPort(s.cfg.ServerName, s.port)})
	if err != nil {
		return pairResult{}, err
	}
	n, err := s.directory.status(ctx)
	if err != nil {
		return pairResult{}, err
	}
	if n.BackendState != "Running" || n.Self.DNSName != s.cfg.ServerName+"." {
		return pairResult{}, errors.New("verify the local Tailscale DNS name in server_name")
	}
	pw, err := passwordFor(s.root, guest.Login)
	if err != nil {
		return pairResult{}, errors.New("restricted guest login is not ready")
	}
	clear(pw)
	b, created, err := s.pair(ctx, req)
	if err != nil {
		return pairResult{}, err
	}
	out := pairResult{Login: b.Login, Agents: guest.Agents, Created: created, Invitation: doc, PublicCA: string(ca), CASHA256: fingerprint(ca), Endpoint: "https://" + net.JoinHostPort(s.cfg.ServerName, s.pickupPort) + "/pickup"}
	// A dry run must never advertise an active pickup for a planned binding.
	if stored, e := s.load(b.Device.StableID); e == nil && stored.Login == b.Login {
		out.Paired = true
		out.Expires = &stored.Deadline
		_, e = s.root.Lstat(consumedPath(b.Login))
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return pairResult{}, e
		}
		out.Consumed = e == nil
	}
	return out, nil
}

// Run is intentionally restricted to the trusted host process. The caller cannot
// substitute a command, a network interface, a password or an upstream endpoint.
func Run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "gateway" && args[0] != "pair") {
		return errors.New("expected host gateway or host pair")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "operator host configuration")
	pickupPort := flags.Uint("pickup-port", 4443, "private HTTPS pickup port")
	req := pairRequest{}
	var address string
	if args[0] == "pair" {
		flags.StringVar(&req.login, "login", "", "approved guest login")
		flags.StringVar(&req.device, "device", "", "verified machine name")
		flags.StringVar(&req.account, "account", "", "verified Tailscale login")
		flags.StringVar(&address, "address", "", "verified guest address")
		flags.BoolVar(&req.apply, "apply", false, "enable one credential pickup")
		flags.Bool("json", true, "emit JSON")
	}
	if e := flags.Parse(args[1:]); e != nil || flags.NArg() != 0 || *path == "" || *pickupPort == 0 || *pickupPort > 65535 {
		return errors.New("invalid gateway arguments, see agent-bus --help")
	}
	cfg, err := host.Load(*path)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(cfg.StateDir)
	if err != nil {
		return err
	}
	defer root.Close()
	_, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil || port == strconv.Itoa(int(*pickupPort)) {
		return errors.New("choose separate broker and pickup ports")
	}
	s := service{registry{root, tailnet{}}, cfg, port, strconv.Itoa(int(*pickupPort))}
	cert, ca, err := s.certificate()
	if err != nil {
		return err
	}
	if args[0] == "gateway" {
		return s.serve(ctx, cert)
	}
	req.address, err = netip.ParseAddr(address)
	if err != nil || req.address.Zone() != "" || req.account == "" || req.device == "" || !idPattern.MatchString(req.login) {
		return denied
	}
	result, err := s.prepare(ctx, req, ca)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}
