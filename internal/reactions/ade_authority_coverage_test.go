package reactions

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestADEAuthorityRoundTrip(t *testing.T) {
	ctx := t.Context()
	var requests []RoomRequest
	input := MutateInput{Room: "review", TargetID: "note", Actor: "alice", Emoji: "eyes"}
	row := ReactionSummary{TargetID: "note", Room: "review", Total: 1}
	store := ViaAuthority(nil, func(_ context.Context, req RoomRequest) (json.RawMessage, error) {
		requests = append(requests, req)
		response := RoomResponse{}
		switch req.Action {
		case "add", "remove":
			response.Mutation = &MutateResult{TargetID: req.ID, Actor: "alice", Changed: true}
		case "list":
			response.Rows = []ReactionSummary{row}
		case "get":
			if req.ID == "note" {
				response.Rows = []ReactionSummary{row}
			}
		default:
			t.Fatalf("unexpected operation %+v", req)
		}
		return json.Marshal(response)
	})
	if got, err := store.Add(ctx, input); err != nil || !got.Changed || got.Actor != input.Actor {
		t.Fatal(got, err)
	}
	if got, err := store.Get(ctx, "note"); err != nil || !reflect.DeepEqual(*got, row) {
		t.Fatal(got, err)
	}
	if got, err := store.Get(ctx, "empty"); err != nil || got.TargetID != "empty" || got.Groups == nil || got.Total != 0 {
		t.Fatal(got, err)
	}
	if got, err := store.List(ctx, ListFilter{Room: "review", Actor: "alice", Limit: 2}); err != nil || !reflect.DeepEqual(got, []ReactionSummary{row}) {
		t.Fatal(got, err)
	}
	if got, err := store.Remove(ctx, input); err != nil || !got.Changed {
		t.Fatal(got, err)
	}
	want := []RoomRequest{{Action: "add", ID: "note", Room: "review", Emoji: "eyes"}, {Action: "get", ID: "note"}, {Action: "get", ID: "empty"}, {Action: "list", Room: "review", FilterActor: "alice", Limit: 2}, {Action: "remove", ID: "note", Room: "review", Emoji: "eyes"}}
	if !reflect.DeepEqual(want, requests) {
		t.Fatal(requests)
	}
}

func TestADEAuthorityReceipts(t *testing.T) {
	ctx := t.Context()
	in := MutateInput{Room: "review", TargetID: "note", Actor: "alice", Emoji: "eyes"}
	for _, tc := range []struct {
		name  string
		data  string
		fault error
	}{
		{"empty", "{}", nil},
		{"wrong actor", `{"mutation":{"target_id":"note","actor":"bob"}}`, nil},
		{"wrong target", `{"mutation":{"target_id":"other","actor":"alice"},"rows":[{"target_id":"other"}]}`, nil},
		{"duplicate", `{"rows":[{"target_id":"note"},{"target_id":"note"}]}`, nil},
		{"malformed", "{", nil},
		{"ordinary error", "", errors.New("unknown authority RPC op")},
		{"usage", "", buserr.New("usage", "missing target")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := ViaAuthority(nil, func(context.Context, RoomRequest) (json.RawMessage, error) { return json.RawMessage(tc.data), tc.fault })
			if got, err := authority.Add(ctx, in); err == nil || got != nil || tc.fault != nil && !errors.Is(err, tc.fault) {
				t.Fatal("unexpected mutation", got, err)
			}
			if tc.name != "empty" && tc.name != "wrong actor" {
				if got, err := authority.Get(ctx, in.TargetID); err == nil || got != nil {
					t.Fatal("unexpected result", got, err)
				}
			}
		})
	}
}

func TestADEAuthorityLegacyFallback(t *testing.T) {
	store := ViaAuthority(NewMemoryReactionStore(), func(context.Context, RoomRequest) (json.RawMessage, error) {
		return nil, buserr.New("usage", "unknown authority RPC op")
	})
	ctx := t.Context()
	in := MutateInput{TargetID: "message", Room: "review", Actor: "alice", Emoji: "eyes"}
	if got, err := store.Add(ctx, in); err != nil || !got.Changed {
		t.Fatal(got, err)
	}
	if got, err := store.Get(ctx, "message"); err != nil || got.Total != 1 {
		t.Fatal(got, err)
	}
	if got, err := store.List(ctx, ListFilter{Room: "review"}); err != nil || len(got) != 1 || got[0].TargetID != in.TargetID {
		t.Fatal(got, err)
	}
	if got, err := store.Remove(ctx, in); err != nil || !got.Changed || got.Summary.Total != 0 {
		t.Fatal(got, err)
	}
}

func TestADEAuthorityGlyphsAndLegacyActors(t *testing.T) {
	if s := Summarize(nil); s.Total != 0 || s.Groups == nil {
		t.Fatal(s)
	}
	s := Summarize(&TargetRecord{Entries: []ReactionEntry{{Emoji: "eyes", Actor: "guest"}}})
	if len(s.Groups) != 1 || s.Groups[0].Unicode != "👀" || s.Groups[0].Actors[0].ActorKind != "agent" {
		t.Fatal(s)
	}
	if name, glyph, err := NormalizeEmoji("👀\ufe0f"); err != nil || name != "eyes" || glyph != "👀" {
		t.Fatal(name, glyph, err)
	}
	for _, item := range []string{"", "a", string([]byte{0xff}), "ñ", "\u200d\ufe0f\u20e3", "字", "𐀀", "😄😄😄😄😄"} {
		if isCompactUnicodeEmoji(item) {
			t.Errorf("non-emoji sequence %q accepted", item)
		}
	}
	for _, item := range []string{"🧑‍💻", "👍🏽", "⭐️", "➊"} {
		if !isCompactUnicodeEmoji(item) {
			t.Errorf("emoji %q rejected", item)
		}
	}
	if _, _, err := NormalizeEmoji("字"); !buserr.HasCode(err, "invalid_reaction") {
		t.Fatal("expected invalid reaction", err)
	}
}
