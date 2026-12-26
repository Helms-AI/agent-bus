package live

import (
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// ProxyChannelBinder implements Rule 2 channel-bound proxy identity verification.
// Whenever a pass carries a non-empty ProxySubject, admission fails closed unless
// the TCP peer IP is inside a configured trusted proxy CIDR AND the configured
// proxy user header matches ProxySubject in constant time.
type ProxyChannelBinder struct {
	trusted []netip.Prefix
	header  string
}

// NewProxyChannelBinder validates CIDRs and builds a ProxyChannelBinder.
func NewProxyChannelBinder(cidrs []string, header string) (*ProxyChannelBinder, error) {
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(trimmed)
		if err != nil {
			return nil, buserr.New("usage", fmt.Sprintf("invalid --trust-proxy-cidr %q: %v", trimmed, err))
		}
		prefixes = append(prefixes, pfx)
	}
	return &ProxyChannelBinder{
		trusted: prefixes,
		header:  strings.TrimSpace(header),
	}, nil
}

// Verify checks Rule 2 proxy subject binding for the presented pass.
// Passes without ProxySubject are unaffected.
func (b *ProxyChannelBinder) Verify(pass Pass, remoteAddr string, headers http.Header) error {
	if pass.ProxySubject == "" {
		return nil
	}
	if b == nil || len(b.trusted) == 0 || b.header == "" {
		return errDenied
	}
	addr, ok := parseRemoteAddr(remoteAddr)
	if !ok {
		return errDenied
	}
	trusted := false
	for _, pfx := range b.trusted {
		if pfx.Contains(addr) {
			trusted = true
			break
		}
	}
	if !trusted {
		return errDenied
	}
	vals := headers.Values(b.header)
	if len(vals) != 1 {
		return errDenied
	}
	got := strings.TrimSpace(vals[0])
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(pass.ProxySubject)) != 1 {
		return errDenied
	}
	return nil
}

func parseRemoteAddr(remoteAddr string) (netip.Addr, bool) {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func isLoopbackAddr(remoteAddr string) bool {
	addr, ok := parseRemoteAddr(remoteAddr)
	return ok && addr.IsLoopback()
}
