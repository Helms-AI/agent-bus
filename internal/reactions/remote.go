package reactions

import (
	"context"
	"encoding/json"
	"strings"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// RoomRequest has no actor or attribution fields. Only the authority can
// establish those from a signed operation on a message in the caller's history.
type RoomRequest struct {
	Action      string `json:"action"`
	ID          string `json:"id,omitempty"`
	Emoji       string `json:"emoji,omitempty"`
	Room        string `json:"room,omitempty"`
	FilterActor string `json:"filter_actor,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

// PassiveRequest deliberately carries no selector or endpoint.
type PassiveRequest struct{}

type RoomResponse struct {
	Mutation *MutateResult     `json:"mutation,omitempty"`
	Rows     []ReactionSummary `json:"rows,omitempty"`
}
type Operation func(context.Context, RoomRequest) (json.RawMessage, error)
type roomStore struct {
	ReactionStore
	call Operation
}

func ViaAuthority(base ReactionStore, call Operation) ReactionStore { return &roomStore{base, call} }
func (s *roomStore) request(ctx context.Context, req RoomRequest) (RoomResponse, bool, error) {
	var out RoomResponse
	raw, err := s.call(ctx, req)
	if err != nil {
		// Earlier authorities leave access to their explicitly granted KV clients.
		legacy := buserr.HasCode(err, "usage") && strings.Contains(err.Error(), "unknown authority RPC op")
		return out, legacy, err
	}
	err = json.Unmarshal(raw, &out)
	return out, false, err
}
func (s *roomStore) change(ctx context.Context, in MutateInput, action string) (*MutateResult, error) {
	out, legacy, err := s.request(ctx, RoomRequest{Action: action, ID: in.TargetID, Room: in.Room, Emoji: in.Emoji})
	if legacy {
		if action == "add" {
			return s.ReactionStore.Add(ctx, in)
		}
		return s.ReactionStore.Remove(ctx, in)
	}
	if err != nil {
		return nil, err
	}
	if out.Mutation == nil || out.Mutation.TargetID != in.TargetID || out.Mutation.Actor != in.Actor {
		return nil, buserr.New("network", "mismatched reaction receipt")
	}
	return out.Mutation, nil
}
func (s *roomStore) Add(ctx context.Context, in MutateInput) (*MutateResult, error) {
	return s.change(ctx, in, "add")
}
func (s *roomStore) Remove(ctx context.Context, in MutateInput) (*MutateResult, error) {
	return s.change(ctx, in, "remove")
}
func (s *roomStore) Get(ctx context.Context, id string) (*ReactionSummary, error) {
	out, legacy, err := s.request(ctx, RoomRequest{Action: "get", ID: id})
	if legacy {
		return s.ReactionStore.Get(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	if len(out.Rows) == 0 {
		return &ReactionSummary{TargetID: id, Groups: []ReactionGroup{}}, nil
	}
	if len(out.Rows) != 1 || out.Rows[0].TargetID != id {
		return nil, buserr.New("network", "mismatched reaction target")
	}
	return &out.Rows[0], nil
}
func (s *roomStore) List(ctx context.Context, f ListFilter) ([]ReactionSummary, error) {
	out, legacy, err := s.request(ctx, RoomRequest{Action: "list", Room: f.Room, FilterActor: f.Actor, Limit: f.Limit})
	if legacy {
		return s.ReactionStore.List(ctx, f)
	}
	return out.Rows, err
}
