// Package live serves Agent Bus messaging over one WebSocket per agent.
// Clients see passes, rooms, messages and positions. They never see the
// transport, its addresses, its credentials or its error text.
package live

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

const (
	passPrefix  = "abl"
	passIDBytes = 8
	// MaxPassLifetime bounds how long a leaked agent pass can stay useful.
	MaxPassLifetime = 90 * 24 * time.Hour
	// MaxViewerPassLifetime bounds how long a read-only viewer pass can stay useful.
	MaxViewerPassLifetime = 30 * 24 * time.Hour
	// MaxOperatorPassLifetime bounds how long a human operator pass can stay useful.
	MaxOperatorPassLifetime = 24 * time.Hour

	defaultFileWatchInterval = 50 * time.Millisecond
)

// PassRole scopes what a live pass may do through the gateway.
type PassRole string

const (
	// PassRoleAgent is the default single-connection agent role (max 90d, 4409 takeover).
	PassRoleAgent PassRole = "agent"
	// PassRoleViewer is a read-only multi-device observer role (max 30d, never joins room.members).
	PassRoleViewer PassRole = "viewer"
	// PassRoleOperator is a verified human operator role (max 24h, multi-device, requires TLS or proxy).
	PassRoleOperator PassRole = "operator"
)

// NormalizePassRole validates and canonicalizes a pass role ("agent" | "viewer" | "operator").
// An empty value defaults to PassRoleAgent for backward compatibility.
func NormalizePassRole(raw string) (PassRole, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(PassRoleAgent):
		return PassRoleAgent, nil
	case string(PassRoleViewer):
		return PassRoleViewer, nil
	case string(PassRoleOperator):
		return PassRoleOperator, nil
	default:
		return "", buserr.New("usage", "pass role must be agent, viewer, or operator")
	}
}

var errDenied = buserr.New("unauthorized", "the pass is unknown, expired or revoked")

// Pass describes what one agent, viewer, or operator may do through the gateway.
// The secret itself is shown once and only its digest is stored.
type Pass struct {
	ID           string    `json:"id"`
	Role         PassRole  `json:"role,omitempty"` // empty => PassRoleAgent
	Agent        string    `json:"agent"`
	Rooms        []string  `json:"rooms"`
	Direct       bool      `json:"direct"`
	ProxySubject string    `json:"proxy_subject,omitempty"` // optional Rule 2 channel-binding
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	Epoch        PassEpoch `json:"epoch,omitempty"`
}

// EffectiveRole returns the pass's canonical role, defaulting empty to PassRoleAgent.
func (p Pass) EffectiveRole() PassRole {
	if p.Role == "" {
		return PassRoleAgent
	}
	return p.Role
}

type storedPass struct {
	Pass
	Digest string `json:"secret_sha256"`
}

// Allows reports whether the pass covers a room.
func (p Pass) Allows(room string) bool { return slices.Contains(p.Rooms, room) }

// PassRequest holds the operator's choices for a new pass.
type PassRequest struct {
	Role         PassRole
	Agent        string
	Rooms        []string
	Direct       bool
	ProxySubject string
	Lifetime     time.Duration
}

// FilePassStore keeps one private file per pass, so separate processes can add and
// revoke passes while a gateway is running, and implements PassRepository with Watch().
type FilePassStore struct {
	dir           string
	now           func() time.Time
	watchInterval time.Duration

	mu       sync.Mutex
	watchers map[chan RevocationEvent]struct{}
}

// NewFilePassStore returns a PassRepository storing passes below the Agent Bus state root.
func NewFilePassStore(root string, now func() time.Time) *FilePassStore {
	if now == nil {
		now = time.Now
	}
	return &FilePassStore{
		dir:           filepath.Join(root, "live", "passes"),
		now:           now,
		watchInterval: defaultFileWatchInterval,
		watchers:      map[chan RevocationEvent]struct{}{},
	}
}

// PassStore is a backward-compatible facade over FilePassStore.
type PassStore struct {
	repo *FilePassStore
}

// NewPassStore stores passes below the Agent Bus state root.
func NewPassStore(root string, now func() time.Time) *PassStore {
	return &PassStore{repo: NewFilePassStore(root, now)}
}

// Repository returns the underlying PassRepository.
func (s *PassStore) Repository() PassRepository { return s.repo }

// Create saves a pass and returns its secret text. The text can't be read again.
func (s *PassStore) Create(req PassRequest) (Pass, string, error) {
	return s.repo.Create(context.Background(), req)
}

// Renew replaces the secret and expiry. The agent keeps its address and history.
func (s *PassStore) Renew(id string, lifetime time.Duration) (Pass, string, error) {
	return s.repo.Renew(context.Background(), id, lifetime)
}

// Revoke ends a pass. A connected agent is disconnected immediately via Watch().
func (s *PassStore) Revoke(id string) error {
	return s.repo.Revoke(context.Background(), id)
}

// List returns every stored pass without its secret, oldest first.
func (s *PassStore) List() ([]Pass, error) {
	return s.repo.List(context.Background())
}

// Verify checks a presented pass against the stored digest and expiry.
func (s *PassStore) Verify(text string) (Pass, error) {
	p, _, err := s.repo.Verify(context.Background(), text)
	return p, err
}

func validPassID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == passIDBytes && id == strings.ToLower(id)
}

func (s *FilePassStore) path(id string) string { return filepath.Join(s.dir, id+".json") }

func checkLifetimeForRole(role PassRole, d time.Duration) error {
	maxLife := PolicyForRole(role).MaxLifetime()
	if d <= 0 || d > maxLife {
		switch role {
		case PassRoleOperator:
			return buserr.New("usage", "an operator pass must last between one second and 24 hours")
		case PassRoleViewer:
			return buserr.New("usage", "a viewer pass must last between one second and 30 days")
		default:
			return buserr.New("usage", "a pass must last between one second and 90 days")
		}
	}
	return nil
}

func validatePassRequest(req PassRequest) error {
	role, err := NormalizePassRole(string(req.Role))
	if err != nil {
		return err
	}
	if !envelope.AgentRe.MatchString(req.Agent) {
		return buserr.New("bad_agent", "a pass needs a valid agent name")
	}
	if err := checkLifetimeForRole(role, req.Lifetime); err != nil {
		return err
	}
	if subject := strings.TrimSpace(req.ProxySubject); subject != "" {
		if len(subject) > 256 || strings.ContainsAny(subject, "\r\n\x00") {
			return buserr.New("usage", "invalid proxy subject")
		}
	}
	for _, room := range req.Rooms {
		if !envelope.RoomRe.MatchString(room) {
			return buserr.New("bad_room_name", "invalid room name in the pass")
		}
	}
	if len(req.Rooms) == 0 && !req.Direct {
		return buserr.New("usage", "a pass needs at least one room or direct messages")
	}
	return nil
}

func validAgentAndRooms(req PassRequest) bool {
	return validatePassRequest(req) == nil
}

func (s *FilePassStore) save(p Pass) (string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(secret)
	if err := spi.WriteJSONAtomic(s.path(p.ID), storedPass{Pass: p, Digest: digest(token)}); err != nil {
		return "", err
	}
	return passPrefix + "_" + p.ID + "_" + token, nil
}

func digest(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func (s *FilePassStore) notify(ev RevocationEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.watchers {
		select {
		case ch <- ev:
		default:
		}
	}
}

// Create saves a pass and returns its secret text. The text can't be read again.
func (s *FilePassStore) Create(ctx context.Context, req PassRequest) (Pass, string, error) {
	pass, err := newPassFromRequest(req, s.now().UTC())
	if err != nil {
		return Pass{}, "", err
	}
	text, err := s.save(pass)
	return pass, text, err
}

func (s *FilePassStore) load(id string) (storedPass, error) {
	var p storedPass
	if !validPassID(id) {
		return p, errDenied
	}
	raw, err := os.ReadFile(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return p, errDenied
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ID != id {
		return storedPass{}, errDenied
	}
	return p, nil
}

// Renew replaces the secret and expiry, incrementing Epoch.
func (s *FilePassStore) Renew(ctx context.Context, id string, lifetime time.Duration) (Pass, string, error) {
	p, err := s.load(id)
	if err != nil {
		if lifetime <= 0 || lifetime > MaxPassLifetime {
			return Pass{}, "", checkLifetimeForRole(PassRoleAgent, lifetime)
		}
		return Pass{}, "", err
	}
	if err := checkLifetimeForRole(p.EffectiveRole(), lifetime); err != nil {
		return Pass{}, "", err
	}
	p.Epoch++
	p.ExpiresAt = s.now().UTC().Add(lifetime)
	text, err := s.save(p.Pass)
	if err != nil {
		return Pass{}, "", err
	}
	s.notify(RevocationEvent{PassID: id, Epoch: p.Epoch, Reason: "renewed"})
	return p.Pass, text, nil
}

// Revoke ends a pass and notifies active watchers immediately.
func (s *FilePassStore) Revoke(ctx context.Context, id string) error {
	p, err := s.load(id)
	if err != nil {
		return err
	}
	if err := os.Remove(s.path(id)); err != nil {
		return err
	}
	s.notify(RevocationEvent{PassID: id, Epoch: p.Epoch + 1, Reason: "revoked"})
	return nil
}

// List returns every stored pass without its secret, oldest first.
func (s *FilePassStore) List(ctx context.Context) ([]Pass, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := []Pass{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		if p, err := s.load(id); err == nil {
			out = append(out, p.Pass)
		}
	}
	slices.SortFunc(out, func(a, b Pass) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

// Verify checks a presented pass against the stored digest and expiry.
func (s *FilePassStore) Verify(ctx context.Context, text string) (Pass, PassEpoch, error) {
	parts := strings.SplitN(text, "_", 3)
	if len(parts) != 3 || parts[0] != passPrefix {
		return Pass{}, 0, errDenied
	}
	p, err := s.load(parts[1])
	if err != nil {
		return Pass{}, 0, err
	}
	if subtle.ConstantTimeCompare([]byte(digest(parts[2])), []byte(p.Digest)) != 1 || !s.now().Before(p.ExpiresAt) {
		return Pass{}, 0, errDenied
	}
	return p.Pass, p.Epoch, nil
}

type filePassSnapshot struct {
	modTime   time.Time
	size      int64
	epoch     PassEpoch
	digest    string
	expiresAt time.Time
	expired   bool
}

func (s *FilePassStore) snapshot() map[string]filePassSnapshot {
	snap := map[string]filePassSnapshot{}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return snap
	}
	now := s.now()
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validPassID(id) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		p, err := s.load(id)
		if err != nil {
			continue
		}
		snap[id] = filePassSnapshot{
			modTime:   info.ModTime(),
			size:      info.Size(),
			epoch:     p.Epoch,
			digest:    p.Digest,
			expiresAt: p.ExpiresAt,
			expired:   !now.Before(p.ExpiresAt),
		}
	}
	return snap
}

// Watch emits RevocationEvents for in-process and cross-process revocations,
// renewals, and expirations until ctx is canceled.
func (s *FilePassStore) Watch(ctx context.Context) (<-chan RevocationEvent, error) {
	ch := make(chan RevocationEvent, 64)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()

	prev := s.snapshot()
	interval := s.watchInterval
	if interval <= 0 {
		interval = defaultFileWatchInterval
	}

	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		defer func() {
			s.mu.Lock()
			delete(s.watchers, ch)
			s.mu.Unlock()
			close(ch)
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			cur := s.snapshot()
			for id, old := range prev {
				next, exists := cur[id]
				if !exists {
					select {
					case ch <- RevocationEvent{PassID: id, Epoch: old.epoch + 1, Reason: "revoked"}:
					default:
					}
					continue
				}
				if next.epoch > old.epoch || next.digest != old.digest {
					epoch := next.epoch
					if epoch == old.epoch {
						epoch = old.epoch + 1
					}
					select {
					case ch <- RevocationEvent{PassID: id, Epoch: epoch, Reason: "renewed"}:
					default:
					}
					continue
				}
				if !old.expired && next.expired {
					select {
					case ch <- RevocationEvent{PassID: id, Epoch: next.epoch + 1, Reason: "expired"}:
					default:
					}
				}
			}
			prev = cur
		}
	}()
	return ch, nil
}
