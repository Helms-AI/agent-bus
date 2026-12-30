package bus

import (
	"context"
	"encoding/json"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/router"
)

// ConfirmedRoomNote uses the same wire contract as send.
type ConfirmedRoomNote struct {
	submissionID string
	result       *router.SendResult
}

func (r ConfirmedRoomNote) MarshalJSON() ([]byte, error) {
	if r.result == nil {
		return nil, buserr.New("not_found", "room submission is unconfirmed")
	}
	return json.Marshal(FormatSendResult(r.result, r.submissionID))
}

// RoomSubmissionStatus opens only the existing authenticated session. No
// enrollment, lease renewal, protocol activation or provisioning is needed.
func RoomSubmissionStatus(ctx context.Context, opts OpenOptions, note router.RoomNoteSubmission) (ConfirmedRoomNote, error) {
	opts.ReadOnly, opts.NoRegister, opts.ExistingSession, opts.NeedProtocol = true, true, true, false
	bc, err := Open(ctx, opts)
	if err != nil {
		return ConfirmedRoomNote{}, buserr.New("not_found", "room submission is unconfirmed")
	}
	defer bc.Close()
	result, err := bc.Router.RoomSubmissionStatus(ctx, note)
	if err != nil {
		return ConfirmedRoomNote{}, err
	}
	return ConfirmedRoomNote{submissionID: note.SubmissionID, result: result}, nil
}

// RoomSent uses the last verified session binding without refreshing it or
// creating a new one. Historical notes still pass normal protocol admission.
func RoomSent(ctx context.Context, opts OpenOptions, query router.SentRoomQuery) (router.SentRoomPage, error) {
	opts.ReadOnly, opts.NoRegister, opts.ExistingSession, opts.NeedProtocol = true, true, true, true
	bc, err := Open(ctx, opts)
	if err != nil {
		return router.SentRoomPage{}, buserr.New("forbidden", "sent room notes unavailable")
	}
	defer bc.Close()
	return bc.Router.RoomSent(ctx, query)
}
