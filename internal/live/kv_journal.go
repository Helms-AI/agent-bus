package live

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

const kvJournalMaxCASRetries = 8

type kvJournalState struct {
	Last  uint64            `json:"last"`
	Known map[string]uint64 `json:"known"`
}

// KVJournalOpener opens per-pass PositionJournals backed by `ABLIVE_POS_<ns>`.
type KVJournalOpener struct {
	kv     nats.KeyValue
	bucket string
}

// OpenKVJournalOpener opens (and optionally provisions) `ABLIVE_POS_<ns>`.
func OpenKVJournalOpener(ctx context.Context, js *natsutil.JSClient, namespace string, provision bool) (*KVJournalOpener, error) {
	if js == nil {
		return nil, buserr.New("bad_config", "NATS JetStream client is required for KVJournalOpener")
	}
	buckets, err := natsutil.LiveBuckets(namespace)
	if err != nil {
		return nil, err
	}
	if provision {
		if _, err := js.ProvisionLiveBuckets(namespace); err != nil {
			return nil, err
		}
	}
	kv, err := js.KV(buckets.Positions, false)
	if err != nil {
		return nil, err
	}
	return &KVJournalOpener{kv: kv, bucket: buckets.Positions}, nil
}

// OpenJournal loads or initializes a KVJournal for passID.
func (o *KVJournalOpener) OpenJournal(ctx context.Context, passID string) (PositionJournal, error) {
	j := &KVJournal{
		kv:     o.kv,
		passID: passID,
		known:  map[string]uint64{},
	}
	if err := j.reload(); err != nil {
		return nil, err
	}
	return j, nil
}

// ImportJournalState writes a migrated local journal into `ABLIVE_POS_<ns>` if absent.
func (o *KVJournalOpener) ImportJournalState(ctx context.Context, passID string, state kvJournalState) (bool, error) {
	if state.Known == nil {
		state.Known = map[string]uint64{}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return false, err
	}
	_, err = o.kv.Create(passID, raw)
	if errors.Is(err, nats.ErrKeyExists) {
		return false, nil
	}
	if err != nil {
		return false, buserr.Wrap("network", "import live journal to NATS KV", err)
	}
	return true, nil
}

// KVJournal stores monotonic per-pass positions in `ABLIVE_POS_<ns>` using KV CAS.
type KVJournal struct {
	mu     sync.Mutex
	kv     nats.KeyValue
	passID string
	rev    uint64
	last   uint64
	known  map[string]uint64
}

func (j *KVJournal) reload() error {
	entry, err := j.kv.Get(j.passID)
	if errors.Is(err, nats.ErrKeyNotFound) {
		j.rev = 0
		j.last = 0
		j.known = map[string]uint64{}
		return nil
	}
	if err != nil {
		return buserr.Wrap("network", "read live position journal from NATS KV", err)
	}
	var st kvJournalState
	if err := json.Unmarshal(entry.Value(), &st); err != nil {
		return buserr.Wrap("internal", "decode live position journal", err)
	}
	if st.Known == nil {
		st.Known = map[string]uint64{}
	}
	j.rev = entry.Revision()
	j.last = st.Last
	j.known = st.Known
	return nil
}

func (j *KVJournal) RecordBatch(ctx context.Context, ids []string) (map[string]uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if len(ids) == 0 {
		return map[string]uint64{}, nil
	}

	for attempt := 0; attempt < kvJournalMaxCASRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		allKnown := true
		for _, id := range ids {
			if _, ok := j.known[id]; !ok {
				allKnown = false
				break
			}
		}
		if allKnown {
			out := make(map[string]uint64, len(ids))
			for _, id := range ids {
				out[id] = j.known[id]
			}
			return out, nil
		}

		nextKnown := maps.Clone(j.known)
		nextLast := j.last
		out := make(map[string]uint64, len(ids))
		for _, id := range ids {
			if pos, ok := nextKnown[id]; ok {
				out[id] = pos
				continue
			}
			nextLast++
			nextKnown[id] = nextLast
			out[id] = nextLast
		}
		compactKnownMap(nextKnown)

		raw, err := json.Marshal(kvJournalState{Last: nextLast, Known: nextKnown})
		if err != nil {
			return nil, err
		}

		var newRev uint64
		if j.rev == 0 {
			newRev, err = j.kv.Create(j.passID, raw)
		} else {
			newRev, err = j.kv.Update(j.passID, raw, j.rev)
		}
		if err == nil {
			j.rev = newRev
			j.last = nextLast
			j.known = nextKnown
			return out, nil
		}
		// On CAS conflict (key already exists or wrong last sequence), reload and retry.
		if reloadErr := j.reload(); reloadErr != nil {
			return nil, reloadErr
		}
	}
	return nil, buserr.New("network", "live position journal CAS conflict limit exceeded")
}

func (j *KVJournal) Delivered(id string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.known[id]
	return ok
}

func (j *KVJournal) Latest() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.last
}

func (j *KVJournal) Close() error { return nil }

func compactKnownMap(known map[string]uint64) {
	if len(known) <= journalCompact {
		return
	}
	type pair struct {
		id  string
		pos uint64
	}
	rows := make([]pair, 0, len(known))
	for id, pos := range known {
		rows = append(rows, pair{id: id, pos: pos})
	}
	slices.SortFunc(rows, func(a, b pair) int {
		if a.pos < b.pos {
			return -1
		}
		if a.pos > b.pos {
			return 1
		}
		return 0
	})
	drop := len(rows) - journalKeep
	for i := 0; i < drop; i++ {
		delete(known, rows[i].id)
	}
}
