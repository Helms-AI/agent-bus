package presence

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"golang.org/x/time/rate"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

// NatsPublisherOptions configures NewNatsPublisher.
type NatsPublisherOptions struct {
	Conn      *nats.Conn
	Namespace string
	Session   *identity.Session
	Debounce  time.Duration // Minimum interval per (session, room); defaults to 2s.
	TTL       time.Duration // Presence expiration; defaults to 15s, clamped <= 15s.
	Now       func() time.Time
}

// NatsPublisher publishes Ed25519-signed ephemeral presence frames directly to
// core NATS `<ns>.presence.<room>` (zero JetStream disk writes).
type NatsPublisher struct {
	conn      *nats.Conn
	namespace string
	session   *identity.Session
	debounce  time.Duration
	ttl       time.Duration
	now       func() time.Time

	mu       sync.Mutex
	lastSent map[string]time.Time
}

// NewNatsPublisher constructs a debounced core-NATS presence publisher.
func NewNatsPublisher(opts NatsPublisherOptions) *NatsPublisher {
	debounce := opts.Debounce
	if debounce < DefaultDebounce {
		debounce = DefaultDebounce
	}
	ttl := opts.TTL
	if ttl <= 0 || ttl > MaxTTL {
		ttl = DefaultTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &NatsPublisher{
		conn:      opts.Conn,
		namespace: opts.Namespace,
		session:   opts.Session,
		debounce:  debounce,
		ttl:       ttl,
		now:       now,
		lastSent:  make(map[string]time.Time),
	}
}

// Publish emits a signed PresenceEvent on `<ns>.presence.<room>`, debounced
// per (session, room) by at least DefaultDebounce (2s).
func (p *NatsPublisher) Publish(ctx context.Context, room string, state PresenceState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p == nil || p.conn == nil || p.session == nil {
		return buserr.New("unavailable", "presence publisher is not configured")
	}
	if err := ValidateState(state); err != nil {
		return err
	}
	subject, err := natsutil.PresenceSubject(p.namespace, room)
	if err != nil {
		return err
	}
	cleanRoom := strings.TrimSpace(room)
	now := p.now().UTC()
	debounceKey := p.session.ID + "\x00" + cleanRoom

	p.mu.Lock()
	if prev, ok := p.lastSent[debounceKey]; ok && now.Sub(prev) < p.debounce {
		p.mu.Unlock()
		return nil
	}
	p.lastSent[debounceKey] = now
	p.mu.Unlock()

	payload, err := json.Marshal(wirePayload{
		Address:     p.session.Address,
		Room:        cleanRoom,
		State:       state,
		ExpiresAtMS: now.Add(p.ttl).UnixMilli(),
	})
	if err != nil {
		return buserr.Wrap("invalid_envelope", "marshal presence payload", err)
	}
	frame, err := wire.SignFrameWith(wire.DomainPresenceV2, p.session.ID, payload, p.session.SignRaw)
	if err != nil {
		return err
	}
	raw, err := wire.MarshalSignedFrame(frame)
	if err != nil {
		return err
	}
	if err := p.conn.Publish(subject, raw); err != nil {
		return buserr.Wrap("network", "publish ephemeral presence", err)
	}
	return nil
}

// NatsSubscriberOptions configures NewNatsSubscriber.
type NatsSubscriberOptions struct {
	Conn        *nats.Conn
	Namespace   string
	Directory   identity.Directory
	Rate        rate.Limit    // Per-sender token bucket rate (default 1/s).
	Burst       int           // Per-sender token bucket burst (default 3).
	RingCap     int           // Bounded drop-oldest ring buffer cap (default 64).
	DirCacheTTL time.Duration // DirRow key cache TTL (default 30s).
	Now         func() time.Time
}

// SubscriberStats reports non-blocking counters for NatsSubscriber observability.
type SubscriberStats struct {
	Received    uint64
	Dropped     uint64
	RateLimited uint64
}

// NatsSubscriber verifies, rate-limits, and buffers ephemeral presence frames
// arriving on core NATS `<ns>.presence.<room>`.
type NatsSubscriber struct {
	conn      *nats.Conn
	namespace string
	cache     *dirKeyCache
	limiter   *senderLimiter
	ringCap   int
	now       func() time.Time

	received    atomic.Uint64
	dropped     atomic.Uint64
	rateLimited atomic.Uint64
}

// Stats returns a snapshot of verified, dropped, and rate-limited frame counters.
func (s *NatsSubscriber) Stats() SubscriberStats {
	return SubscriberStats{
		Received:    s.received.Load(),
		Dropped:     s.dropped.Load(),
		RateLimited: s.rateLimited.Load(),
	}
}

// NewNatsSubscriber constructs a hardened core-NATS presence subscriber.
func NewNatsSubscriber(opts NatsSubscriberOptions) *NatsSubscriber {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	ringCap := opts.RingCap
	if ringCap <= 0 {
		ringCap = DefaultRingCap
	}
	return &NatsSubscriber{
		conn:      opts.Conn,
		namespace: opts.Namespace,
		cache:     newDirKeyCache(opts.Directory, opts.DirCacheTTL, now),
		limiter:   newSenderLimiter(opts.Rate, opts.Burst, maxTrackedSender, now),
		ringCap:   ringCap,
		now:       now,
	}
}

// Subscribe listens on `<ns>.presence.<room>` for each room in rooms, verifying
// every frame against cached `AGENT_BUS_IDENTITIES` `DirRow` public keys and
// invoking onEvent from a bounded drop-on-pressure ring buffer until ctx is canceled.
func (s *NatsSubscriber) Subscribe(ctx context.Context, rooms []string, onEvent func(PresenceEvent)) error {
	if s == nil || s.conn == nil || onEvent == nil {
		return buserr.New("unavailable", "presence subscriber is not configured")
	}
	subMeta, err := natsutil.Subjects(s.namespace)
	if err != nil {
		return err
	}

	uniqueRooms := make([]string, 0, len(rooms))
	seen := make(map[string]struct{}, len(rooms))
	for _, r := range rooms {
		clean := strings.TrimSpace(r)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		if _, err := natsutil.PresenceSubject(s.namespace, clean); err != nil {
			return err
		}
		seen[clean] = struct{}{}
		uniqueRooms = append(uniqueRooms, clean)
	}
	if len(uniqueRooms) == 0 {
		<-ctx.Done()
		return nil
	}

	ring := newEventRing(s.ringCap)
	subs := make([]*nats.Subscription, 0, len(uniqueRooms))
	cleanup := func() {
		for _, sub := range subs {
			_ = sub.Unsubscribe()
		}
	}

	for _, room := range uniqueRooms {
		subject := subMeta.Presence + room
		expectedRoom := room
		sub, subErr := s.conn.Subscribe(subject, func(msg *nats.Msg) {
			ev, ok := s.verifyMessage(ctx, expectedRoom, msg.Data)
			if !ok {
				return
			}
			s.received.Add(1)
			if ring.Push(ev) {
				s.dropped.Add(1)
			}
		})
		if subErr != nil {
			cleanup()
			return buserr.Wrap("network", "subscribe to presence channel", subErr)
		}
		subs = append(subs, sub)
	}
	defer cleanup()

	// Dispatch loop drains the bounded drop-on-pressure ring buffer in FIFO order.
	for {
		for {
			if ctx.Err() != nil {
				return nil
			}
			ev, ok := ring.Pop()
			if !ok {
				break
			}
			onEvent(ev)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ring.Notify():
		}
	}
}

func (s *NatsSubscriber) verifyMessage(ctx context.Context, expectedRoom string, raw []byte) (PresenceEvent, bool) {
	if len(raw) == 0 || len(raw) > MaxFrameBytes {
		return PresenceEvent{}, false
	}
	var resolved cachedDirEntry
	frame, err := wire.UnmarshalAndVerifyFrameWithLookup(raw, wire.DomainPresenceV2, func(keyID string) (ed25519.PublicKey, error) {
		ent, err := s.cache.Lookup(ctx, keyID)
		if err != nil {
			return nil, err
		}
		resolved = ent
		return ent.pub, nil
	})
	if err != nil || frame == nil || resolved.row == nil {
		return PresenceEvent{}, false
	}

	// Enforce per-sender token bucket AFTER cryptographic signature verification
	// so unsigned spoofed traffic cannot starve a legitimate sender's bucket.
	if !s.limiter.Allow(frame.KeyId) {
		s.rateLimited.Add(1)
		return PresenceEvent{}, false
	}

	var payload wirePayload
	if err := json.Unmarshal(frame.Payload, &payload); err != nil {
		return PresenceEvent{}, false
	}
	if err := ValidateState(payload.State); err != nil {
		return PresenceEvent{}, false
	}
	if payload.Room != expectedRoom {
		return PresenceEvent{}, false
	}
	if payload.Address == "" || payload.Address != resolved.row.Data.Address {
		return PresenceEvent{}, false
	}

	now := s.now().UTC()
	exp := time.UnixMilli(payload.ExpiresAtMS).UTC()
	if !exp.After(now) {
		return PresenceEvent{}, false
	}
	maxExp := now.Add(MaxTTL)
	if exp.After(maxExp) {
		exp = maxExp
	}

	// ActorKind is derived strictly from the verified DirRow, never trusted from sender.
	return PresenceEvent{
		Address:   resolved.row.Data.Address,
		ActorKind: resolved.actorKind,
		Room:      expectedRoom,
		State:     payload.State,
		ExpiresAt: exp,
	}, true
}
