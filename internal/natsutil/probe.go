package natsutil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

var inviteHostLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// ValidTLSServer accepts one literal TLS authority. NATS treats commas as
// additional dial targets, and URL parsers may normalize escaped delimiters.
func ValidTLSServer(server string) bool {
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

// MailboxProbe selects a single trusted endpoint and one provisioned mailbox.
type MailboxProbe struct {
	Server   string
	Agent    string
	User     string
	Password string `json:"-"`
	RootCAs  *x509.CertPool
}

// The standard NATS dialer has no context. Cancel both the DNS/TCP dial
// and an in-progress protocol or TLS handshake if the caller disconnects.
type probeDialer struct{ ctx context.Context }

func (d probeDialer) Dial(network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(d.ctx, network, address)
	if err == nil {
		context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	}
	return conn, err
}

// ProbeMailbox makes a single TLS connection and checks only stream metadata.
// Long-lived clients handle failover, but this probe must never dial a server
// discovered from the broker or send the password to another address.
func ProbeMailbox(ctx context.Context, opts MailboxProbe) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ValidTLSServer(opts.Server) || opts.User == "" || opts.Agent == "" || opts.Password == "" {
		return buserr.New("usage", "a verified TLS endpoint, login and mailbox are required")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	nc, err := nats.Connect(opts.Server,
		nats.Secure(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.RootCAs}),
		nats.IgnoreDiscoveredServers(), nats.NoReconnect(),
		nats.SkipHostLookup(), nats.SetCustomDialer(probeDialer{ctx}), nats.Timeout(4*time.Second),
		nats.UserInfo(opts.User, opts.Password), nats.CustomInboxPrefix(InboxPrefixFor(opts.User)),
		// Suppress unsolicited broker-supplied error text on the MCP host.
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}),
	)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return buserr.New("network", "broker verification failed, check the TLS address, certificate and login")
	}
	defer nc.Close()
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return buserr.New("network", "could not verify the JetStream mailbox")
	}
	stream := "KV_" + MailboxBuckets(DefaultMailboxBucket, opts.Agent).Mailbox
	info, err := js.StreamInfo(stream, nats.Context(ctx))
	if err != nil || info == nil || info.Config.Name != stream {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return buserr.New("network", "mailbox unavailable, ask the host to verify provisioning and login permissions")
	}
	return nil
}
