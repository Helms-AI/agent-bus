// Package live serves Agent Bus messaging over one WebSocket per agent.
// Clients see passes, rooms, messages and positions. They never see the
// transport, its addresses, its credentials or its error text.
package live

import (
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
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

const (
	passPrefix  = "abl"
	passIDBytes = 8
	// MaxPassLifetime bounds how long a leaked pass can stay useful.
	MaxPassLifetime = 90 * 24 * time.Hour
)

var errDenied = buserr.New("unauthorized", "the pass is unknown, expired or revoked")

// Pass describes what one agent may do through the gateway. The secret itself
// is shown once and only its digest is stored.
type Pass struct {
	ID        string    `json:"id"`
	Agent     string    `json:"agent"`
	Rooms     []string  `json:"rooms"`
	Direct    bool      `json:"direct"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type storedPass struct {
	Pass
	Digest string `json:"secret_sha256"`
}

// Allows reports whether the pass covers a room.
func (p Pass) Allows(room string) bool { return slices.Contains(p.Rooms, room) }

// PassRequest holds the operator's choices for a new pass.
type PassRequest struct {
	Agent    string
	Rooms    []string
	Direct   bool
	Lifetime time.Duration
}

// PassStore keeps one private file per pass, so separate processes can add and
// revoke passes while a gateway is running.
type PassStore struct {
	dir string
	now func() time.Time
}

// NewPassStore stores passes below the Agent Bus state root.
func NewPassStore(root string, now func() time.Time) *PassStore {
	if now == nil {
		now = time.Now
	}
	return &PassStore{dir: filepath.Join(root, "live", "passes"), now: now}
}

func validPassID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == passIDBytes && id == strings.ToLower(id)
}

func (s *PassStore) path(id string) string { return filepath.Join(s.dir, id+".json") }

func checkLifetime(d time.Duration) error {
	if d <= 0 || d > MaxPassLifetime {
		return buserr.New("usage", "a pass must last between one second and 90 days")
	}
	return nil
}

func (s *PassStore) save(p Pass) (string, error) {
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

// Create saves a pass and returns its secret text. The text can't be read again.
func (s *PassStore) Create(req PassRequest) (Pass, string, error) {
	if !envelope.AgentRe.MatchString(req.Agent) {
		return Pass{}, "", buserr.New("bad_agent", "a pass needs a valid agent name")
	}
	if err := checkLifetime(req.Lifetime); err != nil {
		return Pass{}, "", err
	}
	rooms := slices.Compact(slices.Sorted(slices.Values(req.Rooms)))
	for _, room := range rooms {
		if !envelope.RoomRe.MatchString(room) {
			return Pass{}, "", buserr.New("bad_room_name", "invalid room name in the pass")
		}
	}
	if len(rooms) == 0 && !req.Direct {
		return Pass{}, "", buserr.New("usage", "a pass needs at least one room or direct messages")
	}
	if rooms == nil {
		rooms = []string{}
	}
	id := make([]byte, passIDBytes)
	if _, err := rand.Read(id); err != nil {
		return Pass{}, "", err
	}
	now := s.now().UTC()
	pass := Pass{ID: hex.EncodeToString(id), Agent: req.Agent, Rooms: rooms, Direct: req.Direct, CreatedAt: now, ExpiresAt: now.Add(req.Lifetime)}
	text, err := s.save(pass)
	return pass, text, err
}

func (s *PassStore) load(id string) (storedPass, error) {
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

// Renew replaces the secret and expiry. The agent keeps its address and history.
func (s *PassStore) Renew(id string, lifetime time.Duration) (Pass, string, error) {
	if err := checkLifetime(lifetime); err != nil {
		return Pass{}, "", err
	}
	p, err := s.load(id)
	if err != nil {
		return Pass{}, "", err
	}
	p.ExpiresAt = s.now().UTC().Add(lifetime)
	text, err := s.save(p.Pass)
	return p.Pass, text, err
}

// Revoke ends a pass. A connected agent is disconnected at the next check.
func (s *PassStore) Revoke(id string) error {
	if _, err := s.load(id); err != nil {
		return err
	}
	return os.Remove(s.path(id))
}

// List returns every stored pass without its secret, oldest first.
func (s *PassStore) List() ([]Pass, error) {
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
func (s *PassStore) Verify(text string) (Pass, error) {
	parts := strings.SplitN(text, "_", 3)
	if len(parts) != 3 || parts[0] != passPrefix {
		return Pass{}, errDenied
	}
	p, err := s.load(parts[1])
	if err != nil {
		return Pass{}, err
	}
	if subtle.ConstantTimeCompare([]byte(digest(parts[2])), []byte(p.Digest)) != 1 || !s.now().Before(p.ExpiresAt) {
		return Pass{}, errDenied
	}
	return p.Pass, nil
}
