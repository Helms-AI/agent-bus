package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// relay drops unapproved connections before forwarding even the NATS greeting.
type relay struct {
	net.Listener
	ctx       context.Context
	authorize verifyPeer
	pickup    bool
}

func (l relay) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if peer, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
			g, e := l.authorize(l.ctx, peer.AddrPort().Addr().Unmap())
			if e == nil && (!l.pickup || time.Now().Before(g.Deadline)) {
				return conn, nil
			}
		}
		_ = conn.Close()
	}
}

func forward(ctx context.Context, c net.Conn, addr string, verify verifyPeer) {
	defer c.Close()
	peer := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
	backend, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return
	}
	defer backend.Close()
	done := make(chan struct{}, 2)
	copyOne := func(dst, src net.Conn) { _, _ = io.Copy(dst, src); done <- struct{}{} }
	go copyOne(c, backend)
	go copyOne(backend, c)
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			if _, err := verify(ctx, peer); err != nil {
				return
			}
		}
	}
}

func (s service) serveBroker(ctx context.Context, l net.Listener, limit chan struct{}) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		select {
		case limit <- struct{}{}:
			go func() { defer func() { <-limit }(); forward(ctx, c, s.cfg.Listen, s.verify) }()
		default:
			_ = c.Close()
		}
	}
}

func (s service) verify(ctx context.Context, ip netip.Addr) (binding, error) {
	g, err := s.registry.verify(ctx, ip)
	if err != nil || !s.issued(g.Login) {
		return binding{}, denied
	}
	return g, nil
}

func (s service) issued(login string) bool {
	_, err := s.cfg.Guest(login)
	return err == nil
}

func (s service) serve(ctx context.Context, cert tls.Certificate) error {
	n, err := s.directory.status(ctx)
	if err != nil {
		return err
	}
	if n.BackendState != "Running" || !strings.EqualFold(s.cfg.ServerName, strings.TrimSuffix(n.Self.DNSName, ".")) {
		return errors.New("server_name must match this device's Tailscale DNS name")
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	available := make([]netip.Addr, 0, len(local))
	for _, addr := range local {
		if prefix, e := netip.ParsePrefix(addr.String()); e == nil {
			available = append(available, prefix.Addr().Unmap())
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	handler := &pickup{host: s.cfg.ServerName, authority: net.JoinHostPort(s.cfg.ServerName, s.pickupPort), root: s.root, validate: s.verify, issued: s.issued}
	limit := make(chan struct{}, 64)
	errc := make(chan error, 2*len(n.Self.TailscaleIPs))
	started := false
	for _, ip := range n.Self.TailscaleIPs {
		if !slices.Contains(available, ip) {
			continue
		}
		if !netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(ip) {
			return denied
		}
		broker, e := net.Listen("tcp", net.JoinHostPort(ip.String(), s.port))
		if e != nil {
			return e
		}
		defer broker.Close()
		srv, e := net.Listen("tcp", net.JoinHostPort(ip.String(), s.pickupPort))
		if e != nil {
			return e
		}
		defer srv.Close()
		server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 12 * time.Second, MaxHeaderBytes: 4096, ErrorLog: log.New(io.Discard, "", 0)}
		server.SetKeepAlivesEnabled(false)
		defer server.Close()
		secured := tls.NewListener(relay{srv, ctx, s.verify, true}, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
		go func() { errc <- server.Serve(secured) }()
		go func() { errc <- s.serveBroker(ctx, relay{broker, ctx, s.verify, false}, limit) }()
		started = true
	}
	if !started {
		return errors.New("no Tailscale address is bound to a local interface")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errc:
		return err
	}
}
