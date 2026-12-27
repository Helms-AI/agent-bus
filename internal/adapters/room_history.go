package adapters

import (
	"encoding/json"
	"slices"
	"sort"
)

// ClampRoomHistoryLimit bounds a requested room history limit to [1, MaxRoomHistoryLimit].
// Zero or negative values default to MaxRoomHistoryLimit.
func ClampRoomHistoryLimit(limit int) int {
	if limit <= 0 || limit > MaxRoomHistoryLimit {
		return MaxRoomHistoryLimit
	}
	return limit
}

// ClampReplayOnJoin bounds an explicit replay_on_join setting to [0, capLimit].
func ClampReplayOnJoin(n int, policyMax int) int {
	if n < 0 {
		return 0
	}
	capLimit := MaxRoomHistoryLimit
	if policyMax > 0 && policyMax < capLimit {
		capLimit = policyMax
	}
	if n > capLimit {
		return capLimit
	}
	return n
}

// DefaultReplayOnJoin returns the default pre-join replay ceiling for a new room:
// 0 on private rooms (explicit opt-in only) and 25 on public rooms (clamped by policyMax).
func DefaultReplayOnJoin(private bool, policyMax int) int {
	if private {
		return DefaultPrivateReplayOnJoin
	}
	return ClampReplayOnJoin(DefaultPublicReplayOnJoin, policyMax)
}

// EffectiveReplayOnJoin returns the maximum number of pre-join messages that may be
// replayed when joining room under the given optional policy ceiling.
func EffectiveReplayOnJoin(room Room, policyMax int) int {
	capLimit := MaxRoomHistoryLimit
	if policyMax > 0 && policyMax < capLimit {
		capLimit = policyMax
	}
	if room.Private {
		if room.ReplayOnJoin <= 0 {
			return 0
		}
		if room.ReplayOnJoin > capLimit {
			return capLimit
		}
		return room.ReplayOnJoin
	}
	allowed := room.ReplayOnJoin
	if allowed <= 0 {
		allowed = DefaultPublicReplayOnJoin
	}
	if allowed > capLimit {
		return capLimit
	}
	return allowed
}

func historyRowBytes(row HistoryRow) int {
	b, err := json.Marshal(row)
	if err != nil {
		return 0
	}
	return len(b)
}

// SliceRoomHistory applies bounded backward/forward cursor pagination, MaxRoomHistoryLimit,
// and the MaxRoomHistoryBytes (1 MiB) cumulative serialized payload budget over an ascending
// sequence of room HistoryRows. Returned rows are always ordered chronologically (ascending Seq).
func SliceRoomHistory(room string, all []HistoryRow, q RoomHistoryQuery, archivedBefore uint64) RoomHistoryPage {
	page := RoomHistoryPage{
		Room:           room,
		Rows:           []HistoryRow{},
		ArchivedBefore: archivedBefore,
	}
	if len(all) == 0 {
		return page
	}
	if q.BeforeSeq > 0 && q.AfterSeq > 0 && q.AfterSeq >= q.BeforeSeq {
		return page
	}
	limit := ClampRoomHistoryLimit(q.Limit)

	// Forward catch-up mode: AfterSeq > 0 and BeforeSeq == 0.
	if q.AfterSeq > 0 && q.BeforeSeq == 0 {
		lower := sort.Search(len(all), func(i int) bool { return all[i].Seq > q.AfterSeq })
		if lower >= len(all) {
			return page
		}
		chosen := make([]HistoryRow, 0, min(limit, len(all)-lower))
		totalBytes := 0
		nextIdx := lower
		for i := lower; i < len(all); i++ {
			if len(chosen) >= limit {
				break
			}
			row := cloneHistoryRow(all[i])
			sz := historyRowBytes(row)
			if len(chosen) > 0 && totalBytes+sz > MaxRoomHistoryBytes {
				break
			}
			totalBytes += sz
			chosen = append(chosen, row)
			nextIdx = i + 1
		}
		page.Rows = chosen
		page.HasMore = nextIdx < len(all)
		if len(chosen) > 0 {
			page.NextBefore = chosen[0].Seq
			page.NextAfter = chosen[len(chosen)-1].Seq
		}
		return page
	}

	// Backward (or latest-N) mode: BeforeSeq > 0 or both cursors unset.
	upper := len(all)
	if q.BeforeSeq > 0 {
		upper = sort.Search(len(all), func(i int) bool { return all[i].Seq >= q.BeforeSeq })
	}
	lower := 0
	if q.AfterSeq > 0 {
		lower = sort.Search(upper, func(i int) bool { return all[i].Seq > q.AfterSeq })
	}
	if lower >= upper {
		return page
	}

	chosen := make([]HistoryRow, 0, min(limit, upper-lower))
	totalBytes := 0
	stoppedIdx := upper - 1
	for i := upper - 1; i >= lower; i-- {
		if len(chosen) >= limit {
			break
		}
		row := cloneHistoryRow(all[i])
		sz := historyRowBytes(row)
		if len(chosen) > 0 && totalBytes+sz > MaxRoomHistoryBytes {
			break
		}
		totalBytes += sz
		chosen = append(chosen, row)
		stoppedIdx = i - 1
	}
	slices.Reverse(chosen)
	page.Rows = chosen
	page.HasMore = stoppedIdx >= lower
	if len(chosen) > 0 {
		page.NextBefore = chosen[0].Seq
		page.NextAfter = chosen[len(chosen)-1].Seq
	}
	return page
}

func cloneHistoryRow(r HistoryRow) HistoryRow {
	out := HistoryRow{
		Seq:    r.Seq,
		Cursor: r.Cursor,
	}
	if r.Envelope != nil {
		out.Envelope = r.Envelope.Clone()
	}
	return out
}
