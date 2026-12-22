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
	members   map[string]TeamMember
	aliases   map[string]string        // session address -> mailbox address
	claims    map[string]operatorClaim // mailbox address -> signed operator
	operators map[string][]string      // handle -> verified operator mailboxes
}

// operatorClaim is the operator that every session on a mailbox names in its
// signed row. name is empty when the sessions agree on the handle only.
type operatorClaim struct {
	handle string
	name   string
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
	team := Team{
		members: map[string]TeamMember{}, aliases: map[string]string{},
		claims: map[string]operatorClaim{}, operators: map[string][]string{},
	}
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

	for mailbox, candidates := range byMailbox {
		for _, c := range candidates {
			handle := handleOf(c.row)
			if !c.mixed && actorKindOf(c.row) == ActorKindOperator && handle != "" &&
				!slices.Contains(team.operators[handle], mailbox) {
				team.operators[handle] = append(team.operators[handle], mailbox)
			}
		}
		if claim, ok := claimOf(candidates); ok {
			team.claims[mailbox] = claim
		}
		team.members[mailbox] = projectMember(mailbox, candidates, nowMS)
	}
	return team.InRoom(nil), nil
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

func projectMember(mailbox string, candidates []teamCandidate, nowMS int64) TeamMember {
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
	return member
}

// claimOf returns the operator a mailbox names. It reports false unless every
// session on the mailbox is verified, has the same kind and names one handle.
func claimOf(candidates []teamCandidate) (operatorClaim, bool) {
	var claim operatorClaim
	for i, c := range candidates {
		handle := handleOf(c.row)
		if c.mixed || handle == "" || actorKindOf(c.row) != actorKindOf(candidates[0].row) {
			return operatorClaim{}, false
		}
		if i == 0 {
			claim = operatorClaim{handle: handle, name: c.row.Data.Operator.Name}
			continue
		}
		if handle != claim.handle {
			return operatorClaim{}, false
		}
		if c.row.Data.Operator.Name != claim.name {
			claim.name = ""
		}
	}
	return claim, claim.handle != ""
}

// ownerOf returns the operator mailbox that owns an agent mailbox, or nil when
// the signed rows do not settle it. When several verified operator mailboxes
// hold the agent's handle, it keeps those in the room, then the one whose
// signed operator name matches the agent's. It never guesses between equals.
func (t Team) ownerOf(agent string, inRoom map[string]bool) *string {
	claim, ok := t.claims[agent]
	if !ok {
		return nil
	}
	matches := t.operators[claim.handle]
	if len(matches) > 1 {
		if joined := filterMailboxes(matches, func(m string) bool { return inRoom[m] }); len(joined) > 0 {
			matches = joined
		}
	}
	if len(matches) > 1 && claim.name != "" {
		matches = filterMailboxes(matches, func(m string) bool { return t.claims[m].name == claim.name })
	}
	if len(matches) != 1 {
		return nil
	}
	owner := matches[0]
	return &owner
}

func filterMailboxes(mailboxes []string, keep func(string) bool) []string {
	var out []string
	for _, m := range mailboxes {
		if keep(m) {
			out = append(out, m)
		}
	}
	return out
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

// InRoom returns the team as one room sees it. Where several operator
// mailboxes share a handle, those in joined take precedence as owners.
// joined holds the addresses of the room's members, not its invitees.
func (t Team) InRoom(joined []string) Team {
	inRoom := map[string]bool{}
	for _, address := range joined {
		if m, ok := t.Member(address); ok {
			inRoom[m.Address] = true
		}
	}
	out := t
	out.members = make(map[string]TeamMember, len(t.members))
	for mailbox, m := range t.members {
		if m.Kind == ActorKindAgent {
			m.Owner = t.ownerOf(mailbox, inRoom)
		}
		out.members[mailbox] = m
	}
	return out
}
