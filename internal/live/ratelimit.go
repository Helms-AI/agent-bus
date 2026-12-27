package live

import (
	"container/list"
	"net"
	"sync"

	"golang.org/x/time/rate"
)

const (
	defaultHandshakeRate  = rate.Limit(5)
	defaultHandshakeBurst = 15
	maxTrackedIPs         = 4096
)

type ipEntry struct {
	ip      string
	limiter *rate.Limiter
}

// ipRateLimiter enforces a per-IP token bucket with bounded LRU memory.
type ipRateLimiter struct {
	mu    sync.Mutex
	rate  rate.Limit
	burst int
	max   int
	order *list.List
	items map[string]*list.Element
}

func newIPRateLimiter(r rate.Limit, burst, maxIPs int) *ipRateLimiter {
	if r <= 0 {
		r = defaultHandshakeRate
	}
	if burst <= 0 {
		burst = defaultHandshakeBurst
	}
	if maxIPs <= 0 {
		maxIPs = maxTrackedIPs
	}
	return &ipRateLimiter{
		rate:  r,
		burst: burst,
		max:   maxIPs,
		order: list.New(),
		items: make(map[string]*list.Element, min(maxIPs, 64)),
	}
}

func (l *ipRateLimiter) allow(remoteAddr string) bool {
	ip := extractClientIP(remoteAddr)
	l.mu.Lock()
	defer l.mu.Unlock()

	if elem, ok := l.items[ip]; ok {
		l.order.MoveToFront(elem)
		return elem.Value.(*ipEntry).limiter.Allow()
	}
	if l.order.Len() >= l.max {
		if oldest := l.order.Back(); oldest != nil {
			l.order.Remove(oldest)
			delete(l.items, oldest.Value.(*ipEntry).ip)
		}
	}
	lim := rate.NewLimiter(l.rate, l.burst)
	elem := l.order.PushFront(&ipEntry{ip: ip, limiter: lim})
	l.items[ip] = elem
	return lim.Allow()
}

func extractClientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}
