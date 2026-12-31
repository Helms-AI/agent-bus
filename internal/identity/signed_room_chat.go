package identity

import (
	"context"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

// RoomChatSigner holds one verified directory record for an inbox page. It
// never adds its device or principal to the receiver's ordinary trust registry.
type RoomChatSigner struct {
	row *DirRow
}

// RoomChatSigner reads a fresh record from the receiver's own directory.
func (s *Session) RoomChatSigner(ctx context.Context, sessionID string) (RoomChatSigner, error) {
	if s == nil || s.dir == nil || s.dir.Type() != "nats" {
		return RoomChatSigner{}, errors.New("verification_unavailable", "room chat requires the NATS directory")
	}
	row, _, err := LookupVerifiedDirRow(ctx, s.dir, sessionID)
	return RoomChatSigner{row: row}, err
}

// Verify checks the pinned device, certified principal and signed mailbox.
// A separate session alias or a shared mailbox is not a named sender.
func (v RoomChatSigner) Verify(e *envelope.Envelope, device string) bool {
	row := v.row
	return row != nil && e != nil && e.SessionAuth != nil && row.DeviceID == device &&
		row.Data.Policy == "name" && row.Data.Mailbox == e.From && row.verifies(e)
}
