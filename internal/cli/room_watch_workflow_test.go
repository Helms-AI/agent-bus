package cli

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
)

func TestCLIRoomMetadataMembershipAndWatch(t *testing.T) {
	owner := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	guest := adminFixture{Root: owner.Root, Env: maps.Clone(owner.Env)}
	guest.Env["AGENT_BUS_AGENT"] = "room-guest"
	guest.Env["AGENT_BUS_SESSION_ID"] = "cli-room-guest"
	who := adminJSON[cliThreadIdentity](t, guest, "identity", "ensure")
	if who.Address == "" {
		t.Fatal("guest does not have a mailbox")
	}
	const room = "release-review"
	const firstRef = "https://docs.example.test/checklist"
	id := adminJSON[cliThreadIdentity](t, owner, "identity", "ensure")
	if id.Address == "" {
		t.Fatal("owner does not have a mailbox")
	}
	adminJSON[json.RawMessage](t, owner, "room", "create", "--name", room, "--public", "--ref", firstRef, "--invite", who.Address)
	adminJSON[json.RawMessage](t, guest, "room", "join", "--room", room)

	const secondRef = "https://docs.example.test/updates"
	updated := adminJSON[adapters.Room](t, owner, "room", "update", "--room", room, "--purpose", "Review the release",
		"--subject", "Final review", "--ref", secondRef)
	if updated.Purpose != "Review the release" || updated.Subject == nil || *updated.Subject != "Final review" ||
		!slices.Equal(updated.Refs, []string{secondRef}) {
		t.Fatalf("unexpected updated room: %+v", updated)
	}
	if cleared := adminJSON[adapters.Room](t, owner, "room", "update", room, "--clear-refs"); len(cleared.Refs) != 0 {
		t.Fatalf("clear refs preserved references: %+v", cleared.Refs)
	}
	if payload := adminJSON[json.RawMessage](t, owner, "room", "info", "--room", room); !strings.Contains(string(payload), "Final review") {
		t.Fatalf("room info lost the updated subject: %s", payload)
	}
	payload := adminJSON[bus.GuestStatusResult](t, owner, "invite", "status", "--room", room, "--ids", who.Address+",  other-guest", "--no-register")
	if !slices.Equal(payload.Guests, []bus.GuestState{
		{ID: who.Address, Membership: bus.GuestJoined, Registered: true},
		{ID: "other-guest", Membership: bus.GuestAbsent},
	}) {
		t.Fatalf("unexpected ordered guest status: %+v", payload)
	}

	const subject = "Review request"
	sent := adminJSON[cliSendSummary](t, owner, "send", room, "QUESTION", subject, "Does this fixture work?",
		"--thread", "fixture-review", "--responder", who.Address)
	if sent.Envelope.ID == "" {
		t.Fatal("send omitted the envelope id")
	}
	code, stdout, stderr := runCLITest(t, guest.Root, guest.Env, "", "watch", "--room", room,
		"--thread", "fixture-review", "--marker", "answer,question", "--interval", "25", "--timeout", "2", "--once")
	if code != ExitOK || stderr != "" || !strings.Contains(stdout, subject+" [mentioned] [reply requested]") ||
		!strings.Contains(stdout, sent.Envelope.ID) {
		t.Fatalf("watch did not show only the matching directed message: %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	emptyCode, empty, errOut := runCLITest(t, guest.Root, guest.Env, "", "watch", "--thread", "different-thread", "--once", "--timeout", "0")
	if emptyCode != ExitTimeout || empty != "" || errOut != "" {
		t.Fatalf("empty watch should time out without emitting a message: %d %q %q", emptyCode, empty, errOut)
	}
	adminJSON[json.RawMessage](t, owner, "room", "sync", "--room", room)
	adminJSON[json.RawMessage](t, owner, "room", "members", "--room", room)
	adminJSON[json.RawMessage](t, owner, "room", "viewers", "--room", room)
	adminJSON[json.RawMessage](t, guest, "room", "leave", "--room", room)
	after := adminJSON[bus.GuestStatusResult](t, owner, "invite", "status", "--room", room, "--ids", who.Address)
	if len(after.Guests) != 1 || after.Guests[0].Membership != bus.GuestLeft {
		t.Fatalf("leave did not update guest state: %+v", after)
	}
	adminJSON[json.RawMessage](t, owner, "room", "archive", "--room", room)

	for _, sub := range []string{"show", "create", "update", "invite", "join", "members", "viewers", "leave", "archive"} {
		code, stdout, stderr := runCLITest(t, owner.Root, owner.Env, "", "room", sub)
		if code != ExitUsage || stdout != "" || !strings.Contains(stderr, "usage: agent-bus room "+sub) {
			t.Fatalf("missing room rejected incorrectly for %s: %d %q %q", sub, code, stdout, stderr)
		}
	}
}
