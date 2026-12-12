package identity

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ListOptions parameterizes ListSessions.
type ListOptions struct {
	Root        string
	Repo        string
	Host        string
	ActorKind   string // "" | agent | operator
	Operator    string // filter by operator handle
	ViewingRoom string // filter by viewing_room
	Active      bool
	Metadata    map[string]string
	Now         func() int64
}

// ListSessions enumerates cryptographically verified directory sessions matching opts.
func ListSessions(ctx context.Context, dir Directory, opts ListOptions) ([]SessionListEntry, error) {
	if dir == nil {
		dir = NewFileDirectory(filepath.Join(opts.Root, "identity", "directory"))
	}
	wantKind := ""
	if strings.TrimSpace(opts.ActorKind) != "" {
		norm, err := NormalizeActorKind(opts.ActorKind)
		if err != nil {
			return nil, err
		}
		wantKind = norm
	}
	wantOp := strings.ToLower(strings.TrimSpace(opts.Operator))
	wantViewing := strings.TrimSpace(opts.ViewingRoom)

	rows, err := loadVerifiedRows(ctx, dir)
	if err != nil {
		return nil, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	nowMs := nowFn()
	normHost := ""
	if opts.Host != "" {
		normHost = NormalizedHost(opts.Host)
	}

	owners := verifiedMailboxOwners(rows)
	seen := map[string]struct{}{}
	out := make([]SessionListEntry, 0, len(rows))
	for _, row := range rows {
		if _, dup := seen[row.Data.ID]; dup {
			continue
		}
		seen[row.Data.ID] = struct{}{}

		rowKind := row.Data.ActorKind
		if rowKind == "" {
			rowKind = ActorKindAgent
		}
		if wantKind != "" && rowKind != wantKind {
			continue
		}
		if wantOp != "" && (row.Data.Operator == nil || strings.ToLower(row.Data.Operator.Handle) != wantOp) {
			continue
		}
		if wantViewing != "" && row.Data.ViewingRoom != wantViewing {
			continue
		}
		if opts.Repo != "" {
			if row.Data.Repository == nil || *row.Data.Repository != opts.Repo {
				continue
			}
		}
		if normHost != "" && NormalizedHost(row.Data.Host) != normHost {
			continue
		}
		leaseActive := row.Data.Lease.Until > nowMs
		if opts.Active && !leaseActive {
			continue
		}
		if len(opts.Metadata) > 0 {
			match := true
			for k, want := range opts.Metadata {
				if row.Data.Metadata == nil || row.Data.Metadata[k] != want {
					match = false
					break
				}
			}
			if !match {
				continue
			}
		}
		var princPtr *string
		if row.Cert.Principal != nil && *row.Cert.Principal != "" {
			p := *row.Cert.Principal
			princPtr = &p
		}
		leaseUntil := ""
		if row.Data.Lease.Until > 0 {
			leaseUntil = time.UnixMilli(row.Data.Lease.Until).UTC().Format("2006-01-02T15:04:05.000Z")
		}
		meta := row.Data.Metadata
		if meta == nil {
			meta = map[string]string{}
		}
		address := row.Data.Mailbox
		if row.Data.Legacy && princPtr != nil {
			address = *princPtr
		}
		out = append(out, SessionListEntry{
			MixedOwners: !owners.allows(address, actorForMailbox(rowKind, row.Data.Operator)),
			Address:     row.Data.Address,
			Legacy:      row.Data.Legacy,
			NeedsName:   row.Data.NeedsName,
			Alias:       row.Data.Alias,
			Host:        row.Data.Host,
			ActorKind:   rowKind,
			Operator:    CloneOperator(row.Data.Operator),
			Presence:    row.Data.Presence,
			ViewingRoom: row.Data.ViewingRoom,
			Repository:  row.Data.Repository,
			Mailbox:     row.Data.Mailbox,
			Principal:   princPtr,
			LeaseActive: leaseActive,
			LeaseUntil:  leaseUntil,
			Metadata:    meta,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Address < out[j].Address
	})
	return out, nil
}

// VisibleSessions lists all verified sessions from this session's Directory.
func (s *Session) VisibleSessions(ctx context.Context) ([]SessionListEntry, error) {
	if s == nil {
		return nil, nil
	}
	return ListSessions(ctx, s.dir, ListOptions{Root: s.root, Now: s.now})
}

// IsViewer reads presence under the same lock as lease renewal.
func (s *Session) IsViewer() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Presence == PresenceViewing || s.ViewingRoom != ""
}

// SupervisingHandle comes only from this session's signed directory entry.
// A display name or an operator attributed to a peer never grants a binding.
func (s *Session) SupervisingHandle() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	self := s.rows[s.ID]
	if self == nil || self.Data.ActorKind != ActorKindAgent || self.Data.Operator == nil {
		return ""
	}
	return strings.ToLower(self.Data.Operator.Handle)
}

// PublicIdentity builds the public summary object returned by `identity ensure|status|rename|join|takeover`.
func PublicIdentity(s *Session) map[string]any {
	if s == nil {
		return nil
	}
	online := s.dir != nil && s.dir.Type() == "nats"
	s.mu.RLock()
	leaseUntilMS := s.LeaseUntil
	meta := cloneStringMap(s.Metadata)
	kind := s.ActorKind
	op := CloneOperator(s.Operator)
	presence := s.Presence
	viewingRoom := s.ViewingRoom
	address := s.Address
	alias := s.Alias
	mailbox := s.Mailbox
	legacy := s.Legacy
	collisionPolicy := s.CollisionPolicy
	writable := s.Writable
	s.mu.RUnlock()

	var leaseUntil any = nil
	if leaseUntilMS > 0 {
		leaseUntil = time.UnixMilli(leaseUntilMS).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if meta == nil {
		meta = map[string]string{}
	}
	if kind == "" {
		kind = ActorKindAgent
	}
	out := map[string]any{
		"agent":            s.Principal,
		"principal":        s.Principal,
		"address":          address,
		"alias":            alias,
		"mailbox":          mailbox,
		"legacy":           legacy,
		"session":          s.ID,
		"device":           s.Device,
		"host":             s.Host,
		"actor_kind":       kind,
		"repository":       s.Repository,
		"source":           s.Source,
		"collision_policy": collisionPolicy,
		"writable":         writable,
		"online":           online,
		"lease_until":      leaseUntil,
		"metadata":         meta,
	}
	if op != nil {
		out["operator"] = OperatorToMap(op)
	}
	if presence != "" {
		out["presence"] = presence
	}
	if viewingRoom != "" {
		out["viewing_room"] = viewingRoom
	}
	return out
}
