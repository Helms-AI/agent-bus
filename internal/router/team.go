package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

// ParticipantKind is the closed set of roster kinds.
type ParticipantKind string

const (
	ParticipantAgent    ParticipantKind = "agent"
	ParticipantOperator ParticipantKind = "operator"
	ParticipantUnknown  ParticipantKind = "unknown"
)

// RoomStatus is a participant's relation to one room.
type RoomStatus string

const (
	RoomStatusMember  RoomStatus = "member"
	RoomStatusInvited RoomStatus = "invited"
	RoomStatusNone    RoomStatus = "none"
)

// MaxInviteCandidates bounds one invite_candidates answer.
const MaxInviteCandidates = 50

// RosterEntry is one present room participant. Owner is set for agents and
// unknown participants, and null when the owner is unknown, unverified or ambiguous.
// Operators never carry an owner. Activity is null for unknown participants.
type RosterEntry struct {
	Address  string
	Status   RoomStatus
	Kind     ParticipantKind
	Name     string
	Owner    *string
	Activity *identity.ActivityView
}

type rosterEntryWire struct {
	Address  string                 `json:"address"`
	Status   RoomStatus             `json:"status"`
	Kind     ParticipantKind        `json:"kind"`
	Name     string                 `json:"name"`
	Owner    *string                `json:"owner"`
	Activity *identity.ActivityView `json:"activity"`
}

type operatorEntryWire struct {
	Address  string                 `json:"address"`
	Status   RoomStatus             `json:"status"`
	Kind     ParticipantKind        `json:"kind"`
	Name     string                 `json:"name"`
	Activity *identity.ActivityView `json:"activity"`
}

// MarshalJSON emits "owner" for every non-operator row, so a client can tell
// an unknown owner (null) from an older server that sends no field at all.
func (e RosterEntry) MarshalJSON() ([]byte, error) {
	if e.Kind == ParticipantOperator {
		return json.Marshal(operatorEntryWire{Address: e.Address, Status: e.Status, Kind: e.Kind, Name: e.Name, Activity: e.Activity})
	}
	return json.Marshal(rosterEntryWire(e))
}

// Roster is a room's present participants with ownership and activity.
type Roster struct {
	Room         string        `json:"room"`
	Revision     string        `json:"revision"`
	Participants []RosterEntry `json:"participants"`
}

// InviteAgent is one agent of an invite candidate.
type InviteAgent struct {
	Address    string                `json:"address"`
	Name       string                `json:"name"`
	RoomStatus RoomStatus            `json:"room_status"`
	Activity   identity.ActivityView `json:"activity"`
}

// InviteCandidate is an operator who has not joined the room, with the agents
// that operator owns.
type InviteCandidate struct {
	Address    string                `json:"address"`
	Handle     string                `json:"handle"`
	Name       string                `json:"name"`
	RoomStatus RoomStatus            `json:"room_status"`
	Activity   identity.ActivityView `json:"activity"`
	Agents     []InviteAgent         `json:"agents"`
}

// InviteCandidates is the answer to room_invite_candidates.
type InviteCandidates struct {
	Room      string            `json:"room"`
	Operators []InviteCandidate `json:"operators"`
	Truncated bool              `json:"truncated"`
}

// visibleMembers returns a visible room's members, refusing rooms the caller
// cannot see with the same no_room answer Viewers and ShowRoom give.
func (rm *RoomManager) visibleMembers(ctx context.Context, roomName string) ([]adapters.RoomMember, error) {
	if strings.TrimSpace(roomName) == "" {
		return nil, errors.New("usage", "room is required")
	}
	vis, _, hasCap, err := rm.visibleRoomFromAdapters(ctx, roomName)
	if err != nil {
		return nil, err
	}
	if !hasCap || vis == nil {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	return rm.Members(ctx, roomName)
}

// roomTeam loads the team with ownership resolved for a room's joined members.
func (rm *RoomManager) roomTeam(ctx context.Context, members []adapters.RoomMember) (identity.Team, error) {
	team, err := rm.team(ctx)
	if err != nil {
		return identity.Team{}, err
	}
	joined := []string{}
	for _, m := range members {
		if RoomStatus(m.Status) == RoomStatusMember {
			joined = append(joined, m.Address)
		}
	}
	return team.InRoom(joined), nil
}

func (rm *RoomManager) team(ctx context.Context) (identity.Team, error) {
	if rm.router == nil || rm.router.Identity == nil {
		return identity.Team{}, nil
	}
	return rm.router.Identity.Team(ctx)
}

// Roster returns the room's members and invitees with kind, verified owner and activity.
func (rm *RoomManager) Roster(ctx context.Context, roomName string) (Roster, error) {
	members, err := rm.visibleMembers(ctx, roomName)
	if err != nil {
		return Roster{}, err
	}
	team, err := rm.roomTeam(ctx, members)
	if err != nil {
		return Roster{}, err
	}
	out := Roster{Room: roomName, Participants: []RosterEntry{}}
	seen := map[string]bool{}
	for _, m := range members {
		status := RoomStatus(m.Status)
		if (status != RoomStatusMember && status != RoomStatusInvited) || seen[m.Address] {
			continue
		}
		seen[m.Address] = true
		entry := RosterEntry{Address: m.Address, Status: status, Kind: ParticipantUnknown, Name: m.Address}
		if tm, ok := team.Member(m.Address); ok {
			activity := tm.Activity
			entry.Kind = ParticipantKind(tm.Kind)
			entry.Name = tm.Name
			entry.Owner = tm.Owner
			entry.Activity = &activity
		}
		out.Participants = append(out.Participants, entry)
	}
	data, err := json.Marshal(out.Participants)
	if err != nil {
		return Roster{}, err
	}
	digest := sha256.Sum256(data)
	out.Revision = hex.EncodeToString(digest[:])
	return out, nil
}

// InviteCandidates lists operators who have not joined the room, each with
// the agents they own. An optional query matches address, alias, name or
// handle of the operator or any of their agents. Listing grants nothing.
func (rm *RoomManager) InviteCandidates(ctx context.Context, roomName, query string) (InviteCandidates, error) {
	members, err := rm.visibleMembers(ctx, roomName)
	if err != nil {
		return InviteCandidates{}, err
	}
	team, err := rm.roomTeam(ctx, members)
	if err != nil {
		return InviteCandidates{}, err
	}
	statusOf := map[string]RoomStatus{}
	for _, m := range members {
		status := RoomStatus(m.Status)
		if status != RoomStatusMember && status != RoomStatusInvited {
			continue
		}
		key := m.Address
		if tm, ok := team.Member(m.Address); ok {
			key = tm.Address
		}
		if statusOf[key] != RoomStatusMember {
			statusOf[key] = status
		}
	}
	lookup := func(address string) RoomStatus {
		if s, ok := statusOf[address]; ok {
			return s
		}
		return RoomStatusNone
	}
	out := InviteCandidates{Room: roomName, Operators: []InviteCandidate{}}
	for _, op := range team.Operators() {
		status := lookup(op.Address)
		if status == RoomStatusMember {
			continue
		}
		operatorMatches := op.Matches(query)
		agents := []InviteAgent{}
		for _, ag := range team.AgentsOf(op.Address) {
			if !operatorMatches && !ag.Matches(query) {
				continue
			}
			agents = append(agents, InviteAgent{Address: ag.Address, Name: ag.Name, RoomStatus: lookup(ag.Address), Activity: ag.Activity})
		}
		if !operatorMatches && len(agents) == 0 {
			continue
		}
		if len(out.Operators) == MaxInviteCandidates {
			out.Truncated = true
			break
		}
		out.Operators = append(out.Operators, InviteCandidate{
			Address: op.Address, Handle: op.Handle, Name: op.Name, RoomStatus: status, Activity: op.Activity, Agents: agents,
		})
	}
	return out, nil
}

// TeamEntry is one visible mailbox in the team activity snapshot. Owner
// follows the RosterEntry rule: present for agents, absent for operators.
type TeamEntry struct {
	Address  string
	Kind     ParticipantKind
	Name     string
	Owner    *string
	Activity identity.ActivityView
}

type teamAgentWire struct {
	Address  string                `json:"address"`
	Kind     ParticipantKind       `json:"kind"`
	Name     string                `json:"name"`
	Owner    *string               `json:"owner"`
	Activity identity.ActivityView `json:"activity"`
}

type teamOperatorWire struct {
	Address  string                `json:"address"`
	Kind     ParticipantKind       `json:"kind"`
	Name     string                `json:"name"`
	Activity identity.ActivityView `json:"activity"`
}

// MarshalJSON keeps "owner" off operator rows and explicit on agent rows.
func (e TeamEntry) MarshalJSON() ([]byte, error) {
	if e.Kind == ParticipantOperator {
		return json.Marshal(teamOperatorWire{Address: e.Address, Kind: e.Kind, Name: e.Name, Activity: e.Activity})
	}
	return json.Marshal(teamAgentWire(e))
}

// TeamActivity is the observable snapshot behind agent-bus://operator/team-activity.
type TeamActivity struct {
	Revision     string      `json:"revision"`
	Participants []TeamEntry `json:"participants"`
}

// NewTeamActivity projects a Team into its snapshot and content revision.
func NewTeamActivity(team identity.Team) (TeamActivity, error) {
	out := TeamActivity{Participants: []TeamEntry{}}
	for _, m := range team.Members() {
		out.Participants = append(out.Participants, TeamEntry{
			Address: m.Address, Kind: ParticipantKind(m.Kind), Name: m.Name, Owner: m.Owner, Activity: m.Activity,
		})
	}
	data, err := json.Marshal(out.Participants)
	if err != nil {
		return TeamActivity{}, err
	}
	digest := sha256.Sum256(data)
	out.Revision = hex.EncodeToString(digest[:])
	return out, nil
}
