package router

import (
	"slices"
	"sort"
	"time"

	"github.com/ryanhelms/agent-bus/internal/envelope"
)

const (
	TierControl    = "control"
	TierActionable = "actionable"
	TierInfo       = "info"
)

// ControlPriorityMarkers are always prioritized first before actionable/informational traffic.
var ControlPriorityMarkers = []string{
	"INVITE",
	"JOIN",
	"LEAVE",
	"ROOM-CREATED",
	"ROOM-ARCHIVED",
	"ENROLL-REQUEST",
	"ENROLL-GRANT",
	"ENROLL-APPROVED",
	"PROTOCOL CHANGE",
}

// Classification describes an inbox item's priority tier and numeric rank.
type Classification struct {
	Tier string `json:"tier"`
	Rank int    `json:"rank"`
}

// InboxItem pairs a delivered envelope with transport cursor and router triage flags.
type InboxItem struct {
	Adapter           string             `json:"adapter"`
	Cursor            string             `json:"cursor"`
	Kind              string             `json:"kind"` // agent | person
	Held              bool               `json:"held"`
	Handled           bool               `json:"handled"`
	ReplyRequested    bool               `json:"reply_requested,omitempty"`
	Mentioned         bool               `json:"mentioned,omitempty"`
	SignatureVerified bool               `json:"signature_verified,omitempty"`
	Envelope          *envelope.Envelope `json:"envelope"`
}

func (i InboxItem) Attention() envelope.Attention {
	if !i.SignatureVerified {
		return envelope.Attention{}
	}
	return envelope.AttentionFor(i.Envelope)
}

// InboxFilter controls selective retrieval and ordering in Receive / InboxStrategy.
type InboxFilter struct {
	Markers  []string
	Needs    []string
	InfoOnly bool
}

// InboxStrategy abstracts selective triage and inbox ordering (`Priority` vs `Chronological`).
type InboxStrategy interface {
	PreservesTransportOrder() bool
	Classify(item InboxItem) Classification
	Matches(item InboxItem, filter InboxFilter) bool
	Order(items []InboxItem) []InboxItem
}

// PriorityInboxStrategy orders Control (0) -> Actionable (1) -> Info (2), preserving transport order within each tier.
type PriorityInboxStrategy struct{}

func (PriorityInboxStrategy) PreservesTransportOrder() bool { return false }

func (PriorityInboxStrategy) Classify(item InboxItem) Classification {
	if item.Envelope != nil {
		if slices.Contains(ControlPriorityMarkers, item.Envelope.Marker) {
			return Classification{Tier: TierControl, Rank: 0}
		}
		a := item.Attention()
		if item.Mentioned || (len(a.Responders) == 0 && (item.Envelope.Needs == "ack" || item.Envelope.Needs == "answer")) {
			return Classification{Tier: TierActionable, Rank: 1}
		}
	}
	return Classification{Tier: TierInfo, Rank: 2}
}

func (p PriorityInboxStrategy) Matches(item InboxItem, filter InboxFilter) bool {
	if item.Envelope == nil {
		return false
	}
	if len(filter.Markers) > 0 && !slices.Contains(filter.Markers, item.Envelope.Marker) {
		return false
	}
	needs := item.Envelope.Needs
	if len(item.Attention().Responders) != 0 && !item.ReplyRequested {
		needs = "none"
	}
	if len(filter.Needs) > 0 && !slices.Contains(filter.Needs, needs) {
		return false
	}
	if filter.InfoOnly && (p.Classify(item).Tier != TierInfo || item.Kind == "person") {
		return false
	}
	return true
}

func (p PriorityInboxStrategy) Order(items []InboxItem) []InboxItem {
	out := slices.Clone(items)
	sort.SliceStable(out, func(i, j int) bool {
		return p.Classify(out[i]).Rank < p.Classify(out[j]).Rank
	})
	return out
}

// ChronologicalInboxStrategy preserves adapter arrival order while sharing tier classification & filtering.
type ChronologicalInboxStrategy struct {
	PriorityInboxStrategy
}

func (ChronologicalInboxStrategy) PreservesTransportOrder() bool { return true }

func (ChronologicalInboxStrategy) Order(items []InboxItem) []InboxItem {
	return slices.Clone(items)
}

// A route's cursor and delivery order are meaningful only within that route.
// Compare the exposed tails by envelope time, never sort a route by sender time.
type routeTail struct {
	items []InboxItem
	at    time.Time
}

func (tail *routeTail) last() InboxItem {
	return tail.items[len(tail.items)-1]
}

func (tail *routeTail) refresh() {
	tail.at, _ = envelope.ParseTimestamp(tail.last().Envelope.TS)
}

// latestPage receives admitted, deduplicated rows in contiguous adapter groups.
// Selecting backwards bounds the merge to one page and preserves transport order
// even when timestamps repeat or a sender's clock moves backwards.
func latestPage(items []InboxItem, limit int) []InboxItem {
	size := min(len(items), limit)
	if size == 0 || items[0].Adapter == items[len(items)-1].Adapter {
		return slices.Clone(items[len(items)-size:])
	}
	var tails []routeTail
	for start := 0; start < len(items); {
		end := start + 1
		for end < len(items) && items[end].Adapter == items[start].Adapter {
			end++
		}
		tail := routeTail{items: items[start:end]}
		tail.refresh()
		tails = append(tails, tail)
		start = end
	}
	page := make([]InboxItem, size)
	for pos := size - 1; pos >= 0; pos-- {
		best := 0
		for i := 1; i < len(tails); i++ {
			a, b := &tails[i], &tails[best]
			if a.at.After(b.at) || (a.at.Equal(b.at) && a.last().Envelope.ID > b.last().Envelope.ID) {
				best = i
			}
		}
		chosen := &tails[best]
		page[pos] = chosen.last()
		chosen.items = chosen.items[:len(chosen.items)-1]
		if len(chosen.items) == 0 {
			tails = slices.Delete(tails, best, best+1)
		} else {
			chosen.refresh()
		}
	}
	return page
}

// WaitMetadata projects safe wake/triage summary metadata for `wait` without exposing full bodies unnecessarily.
func WaitMetadata(items []InboxItem) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		e := it.Envelope
		if e == nil {
			continue
		}
		var roomVal any
		if e.Room != nil {
			roomVal = *e.Room
		}
		kind := it.Kind
		if kind == "" {
			kind = "agent"
		}
		refs := e.Refs
		if refs == nil {
			refs = []string{}
		}
		row := map[string]any{
			"id":      e.ID,
			"from":    e.From,
			"to":      e.To,
			"room":    roomVal,
			"thread":  e.Thread,
			"marker":  e.Marker,
			"needs":   e.Needs,
			"subject": e.Subject,
			"kind":    kind,
			"ts":      e.TS,
			"refs":    refs,
		}
		if it.Held {
			row["held"] = true
		}
		if a := it.Attention(); len(a.Mentions) > 0 {
			row["reply_requested"] = it.ReplyRequested
			row["mentions"] = a.Mentions
			row["responders"] = append([]string{}, a.Responders...)
			row["mentioned"] = it.Mentioned
		}
		out = append(out, row)
	}
	return out
}
