package identity

import (
	"context"
	"sync"

	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// Normal directory discovery tolerates partial results. For a subscribed
// operation a failed peer read can hide a conflicting mailbox owner. Keep the
// bounded parallel reads and check the first error after the batch has joined.
type subscriptionReads struct {
	state.KVRows
	once sync.Once
	err  error
}

func (r *subscriptionReads) Value(ctx context.Context, key string) (any, error) {
	value, err := r.KVRows.Value(ctx, key)
	if err != nil {
		r.once.Do(func() { r.err = err })
	}
	return value, err
}

// Only an unchanged active operator may use the subscription. The source
// heartbeats concurrently and supplies constraints, never credentials or rows.
func (s *Session) checkSubscription(opts EnsureOptions, row *DirRow) error {
	if opts.Takeover || opts.Join != "" || opts.Rename != "" || opts.HasMetadata || opts.Metadata != nil || opts.ClearMeta {
		return errors.New("forbidden", "room subscription cannot change identity")
	}
	d := row.Data
	if s.ActorKind != ActorKindOperator || s.Presence == PresenceViewing || s.ViewingRoom != "" ||
		d.ActorKind != ActorKindOperator || d.Presence != PresenceActive || d.ViewingRoom != "" ||
		!operatorsEqual(s.Operator, d.Operator) || s.endorse != row.Endorsement || s.cert.Device != row.Cert.Device {
		return errors.New("forbidden", "room subscription requires its active operator")
	}
	source := opts.Subscription
	source.mu.RLock()
	defer source.mu.RUnlock()
	if !source.Writable || source.NeedsName || source.ActorKind != ActorKindOperator ||
		source.Presence != PresenceActive || source.ViewingRoom != "" || !operatorsEqual(source.Operator, s.Operator) ||
		source.ID != s.ID || source.Device != s.Device || source.Principal != s.Principal ||
		source.LeaseOwner != s.LeaseOwner || source.Address != d.Address || source.Mailbox != d.Mailbox ||
		source.CollisionPolicy != d.Policy || source.Legacy != d.Legacy {
		return errors.New("forbidden", "subscribed operator changed")
	}
	if d.Lease.Owner != s.LeaseOwner || d.Lease.Until <= s.now() {
		return errors.New("lease_held", "subscribed operator no longer holds this lease")
	}
	return nil
}
