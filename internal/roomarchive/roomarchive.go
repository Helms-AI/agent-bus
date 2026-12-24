// Package roomarchive keeps the conversations of closed rooms in a store that the operator chooses,
// so that the authority can remove them from its live log.
package roomarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

// ErrNotFound reports that a store holds no archive under a key.
var ErrNotFound = errors.New("archive_not_found", "no archive exists for this room")

// Store keeps one immutable document per key. Every provider must pass storetest_test.go.
type Store interface {
	// Save stores data under key. It returns an archive_conflict error when the key already holds other data.
	Save(ctx context.Context, key string, data []byte) error
	// Read returns ErrNotFound when the key holds nothing.
	Read(ctx context.Context, key string) ([]byte, error)
}

// Message is one room message with its position in the live log.
type Message struct {
	Seq      uint64             `json:"seq"`
	Envelope *envelope.Envelope `json:"envelope"`
}

// Record is the archived form of a room.
type Record struct {
	Version   int                   `json:"v"`
	Namespace string                `json:"namespace"`
	Room      adapters.Room         `json:"room"`
	Members   []adapters.RoomMember `json:"members"`
	Messages  []Message             `json:"messages"`
}

var partRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Key returns the place of a room's archive in a store.
func Key(namespace, room string) (string, error) {
	if !partRe.MatchString(namespace) || !partRe.MatchString(room) {
		return "", errors.New("bad_address", "this room name cannot be used as an archive key")
	}
	return namespace + "/" + room + ".json", nil
}

// Load reads and checks a room's archive.
func Load(ctx context.Context, s Store, namespace, room string) (*Record, error) {
	key, err := Key(namespace, room)
	if err != nil {
		return nil, err
	}
	data, err := s.Read(ctx, key)
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, errors.Wrap("archive_invalid", "read the archive of "+room, err)
	}
	if rec.Version != 1 || rec.Namespace != namespace || rec.Room.Name != room {
		return nil, errors.New("archive_invalid", "the stored archive belongs to another room or version")
	}
	return &rec, nil
}

// Keep makes sure that a store holds every message in rec, and proves it by reading the archive back.
// An archive from an earlier, interrupted run may hold more messages than rec. Keep never replaces it.
func Keep(ctx context.Context, s Store, rec Record) error {
	key, err := Key(rec.Namespace, rec.Room.Name)
	if err != nil {
		return err
	}
	rec.Version = 1
	stored, err := Load(ctx, s, rec.Namespace, rec.Room.Name)
	if errors.HasCode(err, ErrNotFound.Code) {
		data, mErr := json.Marshal(rec)
		if mErr != nil {
			return mErr
		}
		if err := s.Save(ctx, key, data); err != nil {
			return err
		}
		stored, err = Load(ctx, s, rec.Namespace, rec.Room.Name)
	}
	if err != nil {
		return err
	}
	held := make(map[uint64]*envelope.Envelope, len(stored.Messages))
	for _, m := range stored.Messages {
		held[m.Seq] = m.Envelope
	}
	for _, m := range rec.Messages {
		want, wErr := json.Marshal(m.Envelope)
		got, gErr := json.Marshal(held[m.Seq])
		if wErr != nil || gErr != nil || !bytes.Equal(want, got) {
			return errors.New("archive_incomplete", fmt.Sprintf("the archive of %s does not match message %d", rec.Room.Name, m.Seq))
		}
	}
	return nil
}

// Rule says where the rooms that match a pattern go, and how long they stay after they close.
type Rule struct {
	Rooms string
	Store string
	Keep  time.Duration
}

// Policy holds the configured stores and rules.
type Policy struct {
	Stores map[string]Store
	Rules  []Rule
}

// For returns the first rule that matches a room. Rooms without a rule stay in the live log.
func (p *Policy) For(room string) (Rule, Store, bool) {
	if p == nil {
		return Rule{}, nil, false
	}
	for _, r := range p.Rules {
		if ok, _ := path.Match(r.Rooms, room); ok {
			return r, p.Stores[r.Store], true
		}
	}
	return Rule{}, nil, false
}

// Provider builds a store from its settings. Secrets come from env, never from the settings.
type Provider func(settings map[string]any, env map[string]string) (Store, error)

// Providers lists the stores that an operator can name in rooms.archive.stores.
var Providers = map[string]Provider{"folder": newFolder, "s3": newS3}

// number reads a setting from either JSON decoder: the bus configuration keeps numbers as json.Number.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// PolicyFromConfig reads rooms.archive. It returns nil when nothing is configured.
func PolicyFromConfig(raw map[string]any, env map[string]string) (*Policy, error) {
	rooms, _ := raw["rooms"].(map[string]any)
	value, present := rooms["archive"]
	if !present {
		return nil, nil
	}
	bad := func(format string, args ...any) (*Policy, error) {
		return nil, errors.New("bad_config", "rooms.archive: "+fmt.Sprintf(format, args...))
	}
	cfg, ok := value.(map[string]any)
	if !ok {
		return bad("must be an object")
	}
	p := &Policy{Stores: map[string]Store{}}
	stores, _ := cfg["stores"].(map[string]any)
	for name, v := range stores {
		settings, _ := v.(map[string]any)
		kind, _ := settings["provider"].(string)
		build := Providers[kind]
		if build == nil {
			return bad("store %q has an unknown provider %q", name, kind)
		}
		s, err := build(settings, env)
		if err != nil {
			return bad("store %q: %v", name, err)
		}
		p.Stores[name] = s
	}
	rules, _ := cfg["rules"].([]any)
	for i, v := range rules {
		m, _ := v.(map[string]any)
		r := Rule{}
		r.Rooms, _ = m["rooms"].(string)
		r.Store, _ = m["store"].(string)
		days, isNum := number(m["keep_days"])
		if _, err := path.Match(r.Rooms, ""); err != nil || r.Rooms == "" {
			return bad("rule %d needs a valid rooms pattern", i+1)
		}
		if p.Stores[r.Store] == nil {
			return bad("rule %d names an unknown store %q", i+1, r.Store)
		}
		if !isNum || days < 1 || days > 3650 {
			return bad("rule %d needs keep_days from 1 to 3650", i+1)
		}
		r.Keep = time.Duration(days * float64(24*time.Hour))
		p.Rules = append(p.Rules, r)
	}
	if len(p.Rules) == 0 {
		return bad("needs at least one rule")
	}
	return p, nil
}
