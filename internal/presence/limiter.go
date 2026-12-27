package presence

import (
	"context"
	"crypto/ed25519"
	"sync"
	"time"

	"golang.org/x/time/rate"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

type senderEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// senderLimiter enforces a bounded per-sender token bucket (default 1/s, burst 3).
type senderLimiter struct {
	mu      sync.Mutex
	rate    rate.Limit
	burst   int
	maxSize int
	now     func() time.Time
	entries map[string]*senderEntry
}

func newSenderLimiter(r rate.Limit, burst, maxSize int, now func() time.Time) *senderLimiter {
	if r <= 0 {
		r = DefaultSenderRate
	}
	if burst <= 0 {
		burst = DefaultSenderBurst
	}
	if maxSize <= 0 {
		maxSize = maxTrackedSender
	}
	if now == nil {
		now = time.Now
	}
	return &senderLimiter{
		rate:    r,
		burst:   burst,
		maxSize: maxSize,
		now:     now,
		entries: make(map[string]*senderEntry),
	}
}

func (l *senderLimiter) Allow(senderID string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if e, ok := l.entries[senderID]; ok {
		e.lastSeen = now
		return e.limiter.AllowN(now, 1)
	}
	if len(l.entries) >= l.maxSize {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, v := range l.entries {
			if first || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
				first = false
			}
		}
		if oldestKey != "" {
			delete(l.entries, oldestKey)
		}
	}
	lim := rate.NewLimiter(l.rate, l.burst)
	l.entries[senderID] = &senderEntry{limiter: lim, lastSeen: now}
	return lim.AllowN(now, 1)
}

type cachedDirEntry struct {
	row       *identity.DirRow
	pub       ed25519.PublicKey
	actorKind string
	expiresAt time.Time
}

// dirKeyCache caches cryptographically verified AGENT_BUS_IDENTITIES DirRows
// keyed by session ID (SignedFrame.KeyId) with a bounded TTL.
type dirKeyCache struct {
	dir     identity.Directory
	ttl     time.Duration
	maxSize int
	now     func() time.Time

	mu      sync.RWMutex
	entries map[string]cachedDirEntry
}

func newDirKeyCache(dir identity.Directory, ttl time.Duration, now func() time.Time) *dirKeyCache {
	if ttl <= 0 {
		ttl = DefaultDirCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &dirKeyCache{
		dir:     dir,
		ttl:     ttl,
		maxSize: maxCachedDirRows,
		now:     now,
		entries: make(map[string]cachedDirEntry),
	}
}

func (c *dirKeyCache) Lookup(ctx context.Context, sessionID string) (cachedDirEntry, error) {
	if sessionID == "" {
		return cachedDirEntry{}, buserr.New("unknown_sender", "empty session key id")
	}
	now := c.now()
	c.mu.RLock()
	if ent, ok := c.entries[sessionID]; ok && now.Before(ent.expiresAt) {
		c.mu.RUnlock()
		return ent, nil
	}
	c.mu.RUnlock()

	row, pub, err := identity.LookupVerifiedDirRow(ctx, c.dir, sessionID)
	if err != nil {
		return cachedDirEntry{}, err
	}
	kind, err := identity.NormalizeActorKind(row.Data.ActorKind)
	if err != nil {
		kind = identity.ActorKindAgent
	}
	ent := cachedDirEntry{
		row:       row,
		pub:       pub,
		actorKind: kind,
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Lock()
	if len(c.entries) >= c.maxSize {
		for k, v := range c.entries {
			if !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxSize {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[sessionID] = ent
	c.mu.Unlock()
	return ent, nil
}
