package state

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/nats-io/nats.go"
)

// A single Submit owns the claim revision. Keep the immutable wire snapshot
// until the receipt arrives so the send callback cannot mutate the CAS input.
type submissionJournal struct {
	rows     KVRows
	key      string
	revision uint64
	snapshot []byte
	fallback bool
}

// The mutation is the existing KVRows.Change boundary for encoded journal rows.
type submissionMutation func(any) (any, bool, any, error)

func (j *submissionJournal) change(ctx context.Context, fn submissionMutation) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store, ok := j.rows.(*NatsKVRows)
	if !ok || j.fallback {
		return j.rows.Change(ctx, j.key, fn)
	}
	var prior any
	if j.revision != 0 {
		if err := json.Unmarshal(j.snapshot, &prior); err != nil {
			return nil, err
		}
	}
	next, keep, result, err := fn(prior)
	if err != nil || keep {
		return result, err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	var rev uint64
	if j.revision == 0 {
		rev, err = store.kv.Create(j.key, data)
	} else {
		rev, err = store.kv.Update(j.key, data, j.revision)
	}
	if errors.Is(err, nats.ErrKeyExists) {
		// A replay or a concurrent update needs a fresh read, including the
		// original signature comparison and any already confirmed receipts.
		j.fallback = true
		return j.rows.Change(ctx, j.key, fn)
	}
	if err != nil {
		return nil, err
	}
	j.revision, j.snapshot = rev, data
	return result, nil
}
