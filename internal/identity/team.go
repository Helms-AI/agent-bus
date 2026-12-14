package identity

import (
	"context"
	"slices"
	"sort"
	"strings"
)

// TeamMember is the verified, display-only view of one mailbox: who it is,
// which operator owns it and what it is doing. It grants no authority.
type TeamMember struct {
	Address  string       // mailbox address used by rooms and delivery
	Alias    string       // display alias of the representative session
	Kind     string       // agent | operator
	Handle   string       // operator handle, operators only
	Name     string       // operator name for operators, alias for agents
	Owner    *string      // owning operator mailbox, agents only; nil when unknown or unverified
	Activity ActivityView // derived offline when no session holds a lease
}

// Team is one verified directory snapshot projected by mailbox address.
type Team struct {
	members map[string]TeamMember
	aliases map[string]string // session address -> mailbox address
}

type teamCandidate struct {
	row      *DirRow
	mixed    bool
	activity *ActivityRecord
}

func mailboxOf(row *DirRow) string {
	if row.Data.Legacy && row.Cert.Principal != nil && *row.Cert.Principal != "" {
		return *row.Cert.Principal
	}
	return row.Data.Mailbox
}

func actorKindOf(row *DirRow) string {
	if row.Data.ActorKind == "" {
		return ActorKindAgent
	}
	return row.Data.ActorKind
}

func handleOf(row *DirRow) string {
	if row.Data.Operator == nil || !OperatorHandleRe.MatchString(row.Data.Operator.Handle) {
		return ""
	}
	return row.Data.Operator.Handle
}

// LoadTeam builds a Team from the verified rows and signed activity records in dir.
func LoadTeam(ctx context.Context, dir Directory, nowMS int64) (Team, error) {
	team := Team{members: map[string]TeamMember{}, aliases: map[string]string{}}
	if dir == nil {
		return team, nil
	}
	rows, err := loadVerifiedRows(ctx, dir)
	if err != nil {
		return team, err
	}
	activities := loadActivities(ctx, dir, rows)
	owners := verifiedMailboxOwners(rows)

	byMailbox := map[string][]teamCandidate{}
	for key, row := range rows {
		if key != row.Data.ID || row.Data.NeedsName {
			continue // rows are also indexed by address
		}
		mailbox := mailboxOf(row)
		if mailbox == "" {
			continue
		}
		candidate := teamCandidate{
			row:   row,
			mixed: !owners.allows(mailbox, actorForMailbox(actorKindOf(row), row.Data.Operator)),
		}
		if record, ok := activities[row.Data.ID]; ok {
			candidate.activity = &record
		}
		byMailbox[mailbox] = append(byMailbox[mailbox], candidate)
		if row.Data.Address != "" {
			team.aliases[row.Data.Address] = mailbox
		}
	}

	operatorsByHandle := map[string][]string{}
	for mailbox, candidates := range byMailbox {
		for _, c := range candidates {
			if !c.mixed && actorKindOf(c.row) == ActorKindOperator && handleOf(c.row) != "" &&
				!slices.Contains(operatorsByHandle[handleOf(c.row)], mailbox) {
				operatorsByHandle[handleOf(c.row)] = append(operatorsByHandle[handleOf(c.row)], mailbox)
			}
		}
	}

	for mailbox, candidates := range byMailbox {
		team.members[mailbox] = projectMember(mailbox, candidates, operatorsByHandle, nowMS)
	}
	return team, nil
}

// pickRepresentative prefers a leased session, then the most recent report.
func pickRepresentative(candidates []teamCandidate, nowMS int64) teamCandidate {
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		la, lb := a.row.Data.Lease.Until > nowMS, b.row.Data.Lease.Until > nowMS
		if la != lb {
			return la
		}
		var at, bt int64
		if a.activity != nil {
			at = a.activity.At
		}
		if b.activity != nil {
			bt = b.activity.At
		}
		if at != bt {
			return at > bt
		}
		return a.row.Data.ID < b.row.Data.ID
	})
	return candidates[0]
}

func projectMember(mailbox string, candidates []teamCandidate, operatorsByHandle map[string][]string, nowMS int64) TeamMember {
	rep := pickRepresentative(candidates, nowMS)
	member := TeamMember{
		Address:  mailbox,
		Alias:    rep.row.Data.Alias,
		Kind:     actorKindOf(rep.row),
		Activity: ResolveActivity(rep.row.Data.Lease.Until > nowMS, rep.activity, nowMS),
	}
	if member.Kind == ActorKindOperator {
		member.Handle = handleOf(rep.row)
		if rep.row.Data.Operator != nil && rep.row.Data.Operator.Name != "" {
			member.Name = rep.row.Data.Operator.Name
		}
	}
	if member.Name == "" {
		member.Name = member.Alias
	}
	if member.Name == "" {
		member.Name = mailbox
	}
	if member.Kind == ActorKindAgent {
		member.Owner = ownerOf(candidates, operatorsByHandle)
	}
	return member
}

// ownerOf returns the owning operator mailbox only when every session on this
// mailbox is a verified agent naming the same handle, and exactly one verified
// operator mailbox holds that handle. Anything else is unknown.
func ownerOf(candidates []teamCandidate, operatorsByHandle map[string][]string) *string {
	handle := ""
	for _, c := range candidates {
		h := handleOf(c.row)
		if c.mixed || actorKindOf(c.row) != ActorKindAgent || h == "" || (handle != "" && h != handle) {
			return nil
		}
		handle = h
	}
	matches := operatorsByHandle[handle]
	if len(matches) != 1 {
		return nil
	}
	owner := matches[0]
	return &owner
}

// Member returns the projection for a mailbox or session address.
func (t Team) Member(address string) (TeamMember, bool) {
	if m, ok := t.members[address]; ok {
		return m, true
	}
	if mailbox, ok := t.aliases[address]; ok {
		m, ok := t.members[mailbox]
		return m, ok
	}
	return TeamMember{}, false
}

// Members returns every projected mailbox sorted by address.
func (t Team) Members() []TeamMember {
	out := make([]TeamMember, 0, len(t.members))
	for _, m := range t.members {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// Operators returns operator mailboxes sorted by address.
func (t Team) Operators() []TeamMember {
	return slices.DeleteFunc(t.Members(), func(m TeamMember) bool { return m.Kind != ActorKindOperator })
}

// AgentsOf returns the agents whose verified owner is operator, sorted by address.
func (t Team) AgentsOf(operator string) []TeamMember {
	return slices.DeleteFunc(t.Members(), func(m TeamMember) bool {
		return m.Kind != ActorKindAgent || m.Owner == nil || *m.Owner != operator
	})
}

// Matches reports whether query appears in the address, alias, name or handle.
func (m TeamMember) Matches(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return true
	}
	for _, field := range []string{m.Address, m.Alias, m.Name, m.Handle} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

// Team loads this session's directory as a Team.
func (s *Session) Team(ctx context.Context) (Team, error) {
	if s == nil {
		return Team{members: map[string]TeamMember{}, aliases: map[string]string{}}, nil
	}
	return LoadTeam(ctx, s.dir, s.now())
}
