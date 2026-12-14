package identity

import (
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestIdentityMetadataValidationRejectsInvalidWireShapesAndCopiesInput(t *testing.T) {
	for _, input := range []any{
		[]string{"label"}, map[string]any{"test": false}, map[string]string{"Uppercase": "valid"},
		map[string]string{"label": "two words"}, map[string]string{"label": strings.Repeat("a", 65)},
	} {
		if result, err := NormalizeMetadata(input); result != nil || !buserr.HasCode(err, "bad_metadata") {
			t.Fatalf("invalid metadata was accepted: %v", err)
		}
	}
	for _, invalid := range []string{"name", "=value", " =value", "name="} {
		if result, err := ParseMetadataList([]string{invalid}); result != nil || !buserr.HasCode(err, "bad_metadata") {
			t.Fatalf("invalid metadata flag was accepted: %q, %v", invalid, err)
		}
	}
	source := map[string]any{"build": "release/1", "channel": "review"}
	got, err := NormalizeMetadata(source)
	if err != nil || len(got) != 2 || got["build"] != "release/1" {
		t.Fatalf("wire metadata normalization: %v, %v", got, err)
	}
	source["build"] = "replacement"
	if got["build"] != "release/1" {
		t.Fatal("normalization aliased decoded input")
	}
}

func TestIdentityListFormatsOperatorAttributionAndStableMetadataOrder(t *testing.T) {
	repo, principal := "fixture-repo", "fixture-agent"
	entries := []SessionListEntry{
		{
			ActorKind: ActorKindOperator, Operator: &OperatorInfo{Handle: "fixture", Name: "Fixture User"},
			Address: "fixture-address", Alias: "fixture", Host: "operator", Mailbox: "personal",
			Presence: PresenceViewing, ViewingRoom: "review", Repository: &repo, Principal: &principal,
			Metadata: map[string]string{"z": "last", "a": "first"}, LeaseActive: true, LeaseUntil: "soon",
		},
		{Address: "idle", Alias: "component", Host: "cli", Mailbox: "idle"},
	}
	want := "fixture-address  kind=operator  alias=fixture  host=operator  operator=fixture(Fixture User)  presence=viewing  viewing=review  repo=fixture-repo  mailbox=personal  principal=fixture-agent  meta=a=first,z=last  lease=active  until=soon\n" +
		"idle  alias=component  host=cli  mailbox=idle  lease=inactive"
	if got := FormatIdentityList(entries); got != want {
		t.Fatalf("unexpected identity list:\n%s", got)
	}
}
