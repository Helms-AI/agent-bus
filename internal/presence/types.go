// Package presence implements the ephemeral core-NATS room presence channel
// (`<ns>.presence.<room>`) with Ed25519 SignedFrame verification against
// `AGENT_BUS_IDENTITIES`, per-sender rate limiting, drop-on-pressure buffering,
// and graceful local FileDirectory fallback for `routes: ["local"]`.
package presence

import (
	"context"
	"fmt"
	"strings"
	"time"

	"golang.org/x/time/rate"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// PresenceState is the strictly 3-state transport-only presence enum.
// Zero cursor coordinates or canvas state are permitted.
type PresenceState string

const (
	StateActive    PresenceState = "active"
	StateViewing   PresenceState = "viewing"
	StateComposing PresenceState = "composing"
)

const (
	// MaxTTL caps ephemeral presence event lifetimes to 15 seconds.
	MaxTTL = 15 * time.Second
	// DefaultTTL is the default ephemeral presence lifetime.
	DefaultTTL = 15 * time.Second
	// DefaultDebounce enforces >= 2s debounce per (session, room) on publishers.
	DefaultDebounce = 2 * time.Second
	// DefaultSenderRate is the per-sender subscriber token bucket refill rate (1/s).
	DefaultSenderRate = rate.Limit(1)
	// DefaultSenderBurst is the per-sender subscriber token bucket burst size.
	DefaultSenderBurst = 3
	// DefaultRingCap is the bounded drop-on-pressure subscriber ring buffer capacity.
	DefaultRingCap = 64
	// DefaultDirCacheTTL caches verified DirRow public keys to avoid KV reads per frame.
	DefaultDirCacheTTL = 30 * time.Second
	// MaxFrameBytes rejects oversized frames prior to protobuf unmarshaling.
	MaxFrameBytes = 4096

	maxCachedDirRows = 2048
	maxTrackedSender = 4096
)

// ValidateState enforces the strictly 3-state transport-only presence boundary.
func ValidateState(state PresenceState) error {
	switch state {
	case StateActive, StateViewing, StateComposing:
		return nil
	default:
		return buserr.New("usage", fmt.Sprintf("invalid presence state %q (expected active, viewing, or composing)", state))
	}
}

// ParseState normalizes and validates a raw presence state string.
func ParseState(raw string) (PresenceState, error) {
	s := PresenceState(strings.ToLower(strings.TrimSpace(raw)))
	if err := ValidateState(s); err != nil {
		return "", err
	}
	return s, nil
}

// PresenceEvent is a cryptographically verified, room-scoped ephemeral presence update.
type PresenceEvent struct {
	Address   string        `json:"address"`
	ActorKind string        `json:"actor_kind"` // verified against DirRow, never trusted from sender
	Room      string        `json:"room"`
	State     PresenceState `json:"state"`
	ExpiresAt time.Time     `json:"expires_at"` // <= now + 15s
}

// PresencePublisher publishes debounced ephemeral presence updates for a room.
type PresencePublisher interface {
	Publish(ctx context.Context, room string, state PresenceState) error
}

// PresenceSubscriber streams verified, rate-limited presence updates for authorized rooms.
type PresenceSubscriber interface {
	Subscribe(ctx context.Context, rooms []string, onEvent func(PresenceEvent)) error
}

type wirePayload struct {
	Address     string        `json:"address"`
	Room        string        `json:"room"`
	State       PresenceState `json:"state"`
	ExpiresAtMS int64         `json:"expires_at_unix_ms"`
}
