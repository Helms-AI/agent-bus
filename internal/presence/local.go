package presence

import (
	"context"
	"strings"
	"sync"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

// LocalPresenceOptions configures NewLocalPresenceAdapter for `routes: ["local"]`.
type LocalPresenceOptions struct {
	Session      *identity.Session
	Directory    identity.Directory
	Debounce     time.Duration
	PollInterval time.Duration
	Now          func() time.Time
}

// LocalPresenceAdapter degrades ephemeral presence cleanly to existing
// FileDirectory `viewing_room` metadata with zero NATS daemon required.
type LocalPresenceAdapter struct {
	session      *identity.Session
	dir          identity.Directory
	debounce     time.Duration
	pollInterval time.Duration
	now          func() time.Time

	mu       sync.Mutex
	lastSent map[string]time.Time
}

// NewLocalPresenceAdapter constructs a zero-daemon local presence adapter.
func NewLocalPresenceAdapter(opts LocalPresenceOptions) *LocalPresenceAdapter {
	debounce := opts.Debounce
	if debounce < DefaultDebounce {
		debounce = DefaultDebounce
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 2 * time.Second
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &LocalPresenceAdapter{
		session:      opts.Session,
		dir:          opts.Directory,
		debounce:     debounce,
		pollInterval: poll,
		now:          now,
		lastSent:     make(map[string]time.Time),
	}
}

// Publish degrades to FileDirectory `viewing_room` metadata via Session.SetPresence.
func (a *LocalPresenceAdapter) Publish(ctx context.Context, room string, state PresenceState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a == nil || a.session == nil {
		return buserr.New("unavailable", "local presence adapter has no session")
	}
	if err := ValidateState(state); err != nil {
		return err
	}
	cleanRoom := strings.TrimSpace(room)
	if cleanRoom == "" || len(cleanRoom) > 80 || strings.ContainsAny(cleanRoom, " \t\r\n") {
		return buserr.New("usage", "invalid presence room")
	}

	now := a.now().UTC()
	key := a.session.ID + "\x00" + cleanRoom
	a.mu.Lock()
	if prev, ok := a.lastSent[key]; ok && now.Sub(prev) < a.debounce {
		a.mu.Unlock()
		return nil
	}
	a.lastSent[key] = now
	a.mu.Unlock()

	if state == StateActive {
		return a.session.SetPresence(ctx, identity.PresenceActive, "")
	}
	return a.session.SetPresence(ctx, identity.PresenceViewing, cleanRoom)
}

// Subscribe polls local Directory sessions and emits PresenceEvents for rooms.
func (a *LocalPresenceAdapter) Subscribe(ctx context.Context, rooms []string, onEvent func(PresenceEvent)) error {
	if a == nil || a.dir == nil || onEvent == nil {
		return buserr.New("unavailable", "local presence adapter has no directory")
	}
	allowed := make(map[string]struct{}, len(rooms))
	for _, r := range rooms {
		if clean := strings.TrimSpace(r); clean != "" {
			allowed[clean] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		<-ctx.Done()
		return nil
	}

	seen := make(map[string]string)
	emit := func() {
		entries, err := identity.ListSessions(ctx, a.dir, identity.ListOptions{Active: true})
		if err != nil {
			return
		}
		now := a.now().UTC()
		for _, entry := range entries {
			if entry.ViewingRoom == "" {
				continue
			}
			if _, ok := allowed[entry.ViewingRoom]; !ok {
				continue
			}
			sig := entry.ViewingRoom + "\x00" + entry.Presence + "\x00" + entry.LeaseUntil
			if seen[entry.Address] == sig {
				continue
			}
			seen[entry.Address] = sig
			kind, err := identity.NormalizeActorKind(entry.ActorKind)
			if err != nil {
				kind = identity.ActorKindAgent
			}
			onEvent(PresenceEvent{
				Address:   entry.Address,
				ActorKind: kind,
				Room:      entry.ViewingRoom,
				State:     StateViewing,
				ExpiresAt: now.Add(DefaultTTL),
			})
		}
	}

	emit()
	tick := time.NewTicker(a.pollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			emit()
		}
	}
}
