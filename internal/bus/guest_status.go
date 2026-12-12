package bus

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// MaxGuestIDs bounds the work and result size of one room status request.
const MaxGuestIDs = 256

// GuestStatusRequest selects explicit mailbox IDs, never aliases or display names.
type GuestStatusRequest struct {
	Room string   `json:"room"`
	IDs  []string `json:"ids"`
}

// GuestMembership distinguishes a pending invitation from a joined mailbox.
type GuestMembership string

const (
	GuestAbsent  GuestMembership = "absent"
	GuestInvited GuestMembership = "invited"
	GuestJoined  GuestMembership = "joined"
	GuestLeft    GuestMembership = "left"
)

// GuestState reports membership independently of a signed directory entry.
// Registration does not imply an active lease, device trust or broker access.
type GuestState struct {
	ID         string          `json:"id"`
	Membership GuestMembership `json:"membership"`
	Registered bool            `json:"registered"`
}

// GuestStatusResult preserves request order and omits all unrelated members.
type GuestStatusResult struct {
	Room   string       `json:"room"`
	Guests []GuestState `json:"guests"`
}

// GuestStatus reads through the existing signed session and room visibility
// checks. It cannot register a session, renew a lease, join a room or read mail.
func GuestStatus(ctx context.Context, opts OpenOptions, req GuestStatusRequest) (GuestStatusResult, error) {
	if err := ctx.Err(); err != nil {
		return GuestStatusResult{}, err
	}
	if !envelope.RoomRe.MatchString(req.Room) || len(req.IDs) == 0 || len(req.IDs) > MaxGuestIDs {
		return GuestStatusResult{}, buserr.New("usage", "provide a room and 1 to 256 distinct mailbox IDs")
	}
	result := GuestStatusResult{Room: req.Room, Guests: make([]GuestState, len(req.IDs))}
	requested := make(map[string]*GuestState, len(req.IDs))
	for i, id := range req.IDs {
		if !envelope.AgentRe.MatchString(id) || canonical.UnsafeKeys[id] || requested[id] != nil {
			return GuestStatusResult{}, buserr.New("usage", "expected distinct valid mailbox IDs")
		}
		result.Guests[i] = GuestState{ID: id, Membership: GuestAbsent}
		requested[id] = &result.Guests[i]
	}

	opts.ReadOnly, opts.NoRegister, opts.ExistingSession = true, true, true
	bc, err := Open(ctx, opts)
	if err != nil {
		return GuestStatusResult{}, guestStatusError(ctx, err, "could not open the existing signed host session. Verify the profile and resume its identity first")
	}
	defer bc.Close()
	members, err := bc.Router.Rooms.Members(ctx, req.Room)
	if err != nil {
		return GuestStatusResult{}, guestStatusError(ctx, err, "room membership unavailable to this session")
	}
	for _, row := range members {
		guest := requested[row.Address]
		if guest == nil {
			continue
		}
		switch row.Status {
		case "member":
			guest.Membership = GuestJoined
		case "invited":
			guest.Membership = GuestInvited
		case "left":
			guest.Membership = GuestLeft
		default:
			return GuestStatusResult{}, buserr.New("bad_status", "unsupported room membership status")
		}
	}
	sessions, err := bc.Identity.VisibleSessions(ctx)
	if err != nil {
		return GuestStatusResult{}, guestStatusError(ctx, err, "could not verify the session directory")
	}
	for _, row := range sessions {
		if row.MixedOwners || row.NeedsName {
			continue
		}
		id := row.Mailbox
		if row.Legacy && row.Principal != nil {
			id = *row.Principal
		}
		if guest := requested[id]; guest != nil {
			guest.Registered = true
		}
	}
	return result, nil
}

// Keep the canonical error class while withholding raw backend details.
func guestStatusError(ctx context.Context, err error, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return buserr.New(buserr.Classify(err).Code, message)
}
