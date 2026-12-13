package authority

import (
	"context"
	"encoding/json"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/reactions"
	"github.com/ryanhelms/agent-bus/internal/secrets"
	"time"
)

// Take the target and its room from the canonical journal. A room hint on a
// direct reply must never make either its ID or a receipt visible to the room.
func (a *Authority) reactionTargets(endpoint string, req reactions.RoomRequest) map[string]*envelope.Envelope {
	a.mu.RLock()
	defer a.mu.RUnlock()
	targets := make(map[string]*envelope.Envelope)
	for _, rows := range [][]storedRow{a.inboxes[endpoint], a.outboxes[endpoint]} {
		for i := len(rows) - 1; i >= 0; i-- {
			e := rows[i].envelope
			if e == nil || e.Room == nil || *e.Room == "" || (e.To != *e.Room && e.To != "room:"+*e.Room) || (req.Room != "" && req.Room != *e.Room) || (req.ID != "" && req.ID != e.ID) {
				continue
			}
			room := a.rooms[*e.Room]
			if room == nil || room.members[endpoint].Status != "member" {
				continue
			}
			if room.room.State == "archived" && (req.Action == "add" || req.Action == "remove") {
				continue
			}
			targets[e.ID] = e
			if req.ID != "" {
				return targets
			}
		}
	}
	return targets
}
func (a *Authority) roomReactions(ctx context.Context, endpoint string, session *identity.SessionData, raw json.RawMessage) (reactions.RoomResponse, error) {
	var req reactions.RoomRequest
	var out reactions.RoomResponse
	if session == nil || session.Address == "" || session.Presence == identity.PresenceViewing || (session.Mailbox != endpoint && session.Address != endpoint) {
		return out, errors.New("identity", "bound participant required")
	}
	if json.Unmarshal(raw, &req) != nil || req.Limit < 0 || req.Limit > 500 || (req.Action != "list" && !envelope.IDRe.MatchString(req.ID)) {
		return out, errors.New("usage", "invalid reaction request")
	}
	targets := a.reactionTargets(endpoint, req)
	if len(targets) == 0 {
		if req.Action == "list" {
			return out, nil
		}
		return out, errors.New("not_member", "reaction target unavailable")
	}
	store, err := reactions.NewNatsReactionStoreWithClient(a.js, a.paths.Namespace)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	switch req.Action {
	case "list":
		ids := make([]string, 0, len(targets))
		for id := range targets {
			ids = append(ids, id)
		}
		limit := req.Limit
		if limit == 0 {
			limit = 500
		}
		out.Rows, err = store.List(ctx, reactions.ListFilter{TargetIDs: ids, Room: req.Room, Actor: req.FilterActor, Limit: limit})
	case "get":
		var sum *reactions.ReactionSummary
		sum, err = store.Get(ctx, req.ID)
		if err == nil && sum != nil && sum.Total > 0 {
			out.Rows = []reactions.ReactionSummary{*sum}
		}
	case "add", "remove":
		e := targets[req.ID]
		if e == nil || len(secrets.ScanFields(map[string]any{"emoji": req.Emoji})) > 0 {
			return out, errors.New("usage", "invalid reaction")
		}
		in := reactions.MutateInput{TargetID: e.ID, Room: *e.Room, Thread: e.Thread, Emoji: req.Emoji, Actor: session.Address, ActorKind: session.ActorKind, Operator: identity.CloneOperator(session.Operator)}
		if req.Action == "add" {
			out.Mutation, err = store.Add(ctx, in)
		} else {
			out.Mutation, err = store.Remove(ctx, in)
		}
	default:
		return out, errors.New("usage", "invalid reaction action")
	}
	return out, err
}

// roomSeen returns only reader addresses and times for the principal's own
// room history. No arbitrary selectors, operator profiles or mutations.
func (a *Authority) roomSeen(ctx context.Context, actor string) (reactions.RoomResponse, error) {
	targets := a.reactionTargets(actor, reactions.RoomRequest{Action: "list"})
	var result reactions.RoomResponse
	if len(targets) == 0 {
		return result, nil
	}
	ids := make([]string, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	store, err := reactions.NewNatsReactionStoreWithClient(a.js, a.paths.Namespace)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	rows, err := store.List(ctx, reactions.ListFilter{TargetIDs: ids, Limit: 500})
	if err != nil {
		return result, err
	}
	for _, row := range rows {
		target := targets[row.TargetID]
		if target == nil || row.Room != *target.Room {
			continue
		}
		for _, group := range row.Groups {
			if group.Emoji != "eyes" {
				continue
			}
			for i := range group.Actors {
				group.Actors[i].Operator = nil
			}
			result.Rows = append(result.Rows, reactions.ReactionSummary{Room: row.Room, TargetID: row.TargetID, Total: len(group.Actors), Groups: []reactions.ReactionGroup{group}})
		}
	}
	return result, nil
}
