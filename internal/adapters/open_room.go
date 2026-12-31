package adapters

import (
	"context"
	"sync"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// OpenRoomMembers rechecks visibility and membership on the same authority.
// A membership lookup can also succeed for invited users and archived rooms.
// Only return the roster after both reads finish and visibility is confirmed.
// Callers must still check their own active membership in the returned roster.
func OpenRoomMembers(ctx context.Context, source RoomCapable, name string) ([]RoomMember, error) {
	var wg sync.WaitGroup
	var members []RoomMember
	var membershipErr error
	wg.Go(func() { members, membershipErr = source.Members(ctx, name) })
	visible, err := source.VisibleRoom(ctx, name)
	wg.Wait()
	if err != nil || visible == nil || visible.Name != name || visible.State != "open" {
		return nil, buserr.New("forbidden", "room unavailable")
	}
	if membershipErr != nil {
		return nil, membershipErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return members, nil
}
