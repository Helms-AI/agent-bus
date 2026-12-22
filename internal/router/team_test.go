package router

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type teamWorld struct {
	ctx  context.Context
	root string
	dir  *identity.FileDirectory
}

func newTeamWorld(t *testing.T) *teamWorld {
	t.Helper()
	root := t.TempDir()
	return &teamWorld{ctx: t.Context(), root: root, dir: identity.NewFileDirectory(filepath.Join(root, "identities"))}
}

// join creates a session and a router on the shared local adapter root.
func (w *teamWorld) join(t *testing.T, name, kind string, op *identity.OperatorInfo) *Router {
	t.Helper()
	sess, err := identity.EnsureIdentity(w.ctx, identity.EnsureOptions{
		Root: filepath.Join(w.root, "sess", name), Principal: name, Host: "test-host",
		Session: "sess-" + name, Directory: w.dir, ActorKind: kind, Operator: op, Title: name,
	})
	if err != nil {
		t.Fatalf("ensure %s: %v", name, err)
	}
	ad, err := adapters.NewLocalAdapter(adapters.LocalOptions{Name: "local", Root: filepath.Join(w.root, "local"), Agent: sess.Address})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.BuiltinDefaults()
	cfg["agent"] = name
	cfg["routes"] = []any{"local"}
	return New(Options{
		Self: sess.Address, State: state.NewFileState(filepath.Join(w.root, "state", name)),
		Adapters: map[string]adapters.Adapter{"local": ad}, Routes: []string{"local"},
		Identity: sess, RawConfig: cfg,
	})
}

var (
	opCasey = &identity.OperatorInfo{Handle: "casey", Name: "Casey Doe"}
	opRiley = &identity.OperatorInfo{Handle: "riley", Name: "Riley Roe"}
)

func TestRosterGroupsAgentsUnderVerifiedOperators(t *testing.T) {
	w := newTeamWorld(t)
	casey := w.join(t, "casey", identity.ActorKindOperator, opCasey)
	builder := w.join(t, "builder", identity.ActorKindAgent, opCasey)
	stray := w.join(t, "stray", identity.ActorKindAgent, nil)
	outsider := w.join(t, "outsider", identity.ActorKindAgent, nil)

	if _, err := casey.Rooms.Create(w.ctx, adapters.CreateRoomInput{Name: "team-room", Private: true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := casey.Rooms.Invite(w.ctx, "team-room", []string{builder.Self, stray.Self}); err != nil {
		t.Fatal(err)
	}
	if _, err := builder.Rooms.Join(w.ctx, "team-room"); err != nil {
		t.Fatal(err)
	}
	if _, err := builder.Identity.SetActivity(w.ctx, "working", "running tests"); err != nil {
		t.Fatal(err)
	}

	roster, err := casey.Rooms.Roster(w.ctx, "team-room")
	if err != nil {
		t.Fatal(err)
	}
	byAddress := map[string]RosterEntry{}
	for _, p := range roster.Participants {
		byAddress[p.Address] = p
	}
	op := byAddress[casey.Self]
	if op.Kind != ParticipantOperator || op.Status != RoomStatusMember || op.Name != "Casey Doe" || op.Owner != nil || op.Activity == nil {
		t.Fatalf("operator row = %+v", op)
	}
	ag := byAddress[builder.Self]
	if ag.Kind != ParticipantAgent || ag.Owner == nil || *ag.Owner != casey.Self ||
		ag.Activity == nil || ag.Activity.State != identity.ActivityWorking || *ag.Activity.Label != "running tests" {
		t.Fatalf("agent row = %+v activity=%+v", ag, ag.Activity)
	}
	if st := byAddress[stray.Self]; st.Status != RoomStatusInvited || st.Owner != nil {
		t.Fatalf("invited unattributed agent = %+v", st)
	}
	if roster.Revision == "" {
		t.Fatal("missing revision")
	}

	// The wire form keeps "owner" off operators and explicit (null) on agents.
	data, err := json.Marshal(roster)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Participants []map[string]json.RawMessage `json:"participants"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	for _, row := range wire.Participants {
		_, has := row["owner"]
		if kind := string(row["kind"]); (kind == `"operator"`) == has {
			t.Fatalf("owner field presence wrong for %s: %s", kind, data)
		}
	}

	// The revision moves when activity changes.
	if _, err := builder.Identity.SetActivity(w.ctx, "idle", ""); err != nil {
		t.Fatal(err)
	}
	if next, err := casey.Rooms.Roster(w.ctx, "team-room"); err != nil || next.Revision == roster.Revision {
		t.Fatalf("revision did not move: %v", err)
	}

	// A private room stays hidden from a non-member, with the same no_room answer.
	for _, call := range []func() error{
		func() error { _, err := outsider.Rooms.Roster(w.ctx, "team-room"); return err },
		func() error { _, err := outsider.Rooms.InviteCandidates(w.ctx, "team-room", ""); return err },
	} {
		if err := call(); !buserr.HasCode(err, "no_room") {
			t.Fatalf("outsider got %v, want no_room", err)
		}
	}
	if _, err := casey.Rooms.Roster(w.ctx, " "); !buserr.HasCode(err, "usage") {
		t.Fatalf("blank room: %v", err)
	}
}

func TestRosterMarksMembersOutsideTheDirectoryUnknown(t *testing.T) {
	w := newTeamWorld(t)
	casey := w.join(t, "casey", identity.ActorKindOperator, opCasey)
	if _, err := casey.Rooms.Create(w.ctx, adapters.CreateRoomInput{Name: "open-room"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := casey.Rooms.Invite(w.ctx, "open-room", []string{"ghost"}); err != nil {
		t.Fatal(err)
	}
	roster, err := casey.Rooms.Roster(w.ctx, "open-room")
	if err != nil {
		t.Fatal(err)
	}
	var ghost *RosterEntry
	for i := range roster.Participants {
		if roster.Participants[i].Address == "ghost" {
			ghost = &roster.Participants[i]
		}
	}
	if ghost == nil || ghost.Kind != ParticipantUnknown || ghost.Owner != nil || ghost.Activity != nil || ghost.Name != "ghost" {
		t.Fatalf("unknown member = %+v in %+v", ghost, roster.Participants)
	}

	// Without an identity the roster still answers, with every row unknown.
	casey.Identity = nil
	bare, err := casey.Rooms.Roster(w.ctx, "open-room")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range bare.Participants {
		if p.Kind != ParticipantUnknown {
			t.Fatalf("identity-less roster row = %+v", p)
		}
	}
}

func TestInviteCandidatesListOperatorsNotJoinedWithTheirAgents(t *testing.T) {
	w := newTeamWorld(t)
	casey := w.join(t, "casey", identity.ActorKindOperator, opCasey)
	riley := w.join(t, "riley", identity.ActorKindOperator, opRiley)
	rileyBot := w.join(t, "riley-bot", identity.ActorKindAgent, opRiley)
	rileyDocs := w.join(t, "riley-docs", identity.ActorKindAgent, opRiley)
	caseyBot := w.join(t, "casey-bot", identity.ActorKindAgent, opCasey)

	if _, err := casey.Rooms.Create(w.ctx, adapters.CreateRoomInput{Name: "team-room"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := casey.Rooms.Invite(w.ctx, "team-room", []string{rileyDocs.Self}); err != nil {
		t.Fatal(err)
	}

	all, err := casey.Rooms.InviteCandidates(w.ctx, "team-room", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Operators) != 1 || all.Truncated {
		t.Fatalf("candidates = %+v (casey has joined, riley has not)", all)
	}
	cand := all.Operators[0]
	if cand.Address != riley.Self || cand.Handle != "riley" || cand.Name != "Riley Roe" || cand.RoomStatus != RoomStatusNone || len(cand.Agents) != 2 {
		t.Fatalf("riley candidate = %+v", cand)
	}
	statuses := map[string]RoomStatus{}
	for _, a := range cand.Agents {
		statuses[a.Address] = a.RoomStatus
	}
	if statuses[rileyBot.Self] != RoomStatusNone || statuses[rileyDocs.Self] != RoomStatusInvited {
		t.Fatalf("agent statuses = %+v", statuses)
	}
	_ = caseyBot

	// Autocomplete by agent name narrows the operator's agents to matches.
	byAgent, err := casey.Rooms.InviteCandidates(w.ctx, "team-room", "docs")
	if err != nil || len(byAgent.Operators) != 1 || len(byAgent.Operators[0].Agents) != 1 || byAgent.Operators[0].Agents[0].Address != rileyDocs.Self {
		t.Fatalf("query by agent = %+v, %v", byAgent, err)
	}
	if none, err := casey.Rooms.InviteCandidates(w.ctx, "team-room", "nobody-matches"); err != nil || len(none.Operators) != 0 {
		t.Fatalf("query with no match = %+v, %v", none, err)
	}
	if byOp, err := casey.Rooms.InviteCandidates(w.ctx, "team-room", "RILEY ROE"); err != nil || len(byOp.Operators) != 1 || len(byOp.Operators[0].Agents) != 2 {
		t.Fatalf("query by operator name = %+v, %v", byOp, err)
	}
}

func TestInviteCandidatesTruncatesLongLists(t *testing.T) {
	w := newTeamWorld(t)
	casey := w.join(t, "casey", identity.ActorKindOperator, opCasey)
	if _, err := casey.Rooms.Create(w.ctx, adapters.CreateRoomInput{Name: "big-room"}, nil); err != nil {
		t.Fatal(err)
	}
	for i := range MaxInviteCandidates + 1 {
		handle := "op" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if _, err := identity.EnsureIdentity(w.ctx, identity.EnsureOptions{
			Root: filepath.Join(w.root, "sess", handle), Host: "test-host", Session: "s-" + handle, Directory: w.dir,
			ActorKind: identity.ActorKindOperator, Operator: &identity.OperatorInfo{Handle: handle, Name: handle},
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := casey.Rooms.InviteCandidates(w.ctx, "big-room", "")
	if err != nil || len(got.Operators) != MaxInviteCandidates || !got.Truncated {
		t.Fatalf("truncation: %d operators, truncated=%v, %v", len(got.Operators), got.Truncated, err)
	}
}

func TestTeamActivitySnapshotAndEntryWire(t *testing.T) {
	w := newTeamWorld(t)
	casey := w.join(t, "casey", identity.ActorKindOperator, opCasey)
	w.join(t, "builder", identity.ActorKindAgent, opCasey)
	team, err := casey.Identity.Team(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := NewTeamActivity(team)
	if err != nil || len(snap.Participants) != 2 || snap.Revision == "" {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}
	data, _ := json.Marshal(snap)
	if !strings.Contains(string(data), `"owner":"`+casey.Self+`"`) || strings.Count(string(data), `"owner"`) != 1 {
		t.Fatalf("snapshot wire = %s", data)
	}
	empty, err := NewTeamActivity(identity.Team{})
	if err != nil || len(empty.Participants) != 0 {
		t.Fatalf("empty snapshot = %+v, %v", empty, err)
	}
}

func TestTypedMentionsBindExactMailboxesOnly(t *testing.T) {
	d := mentionDirectory{
		byName:    map[string][]string{"beta": {"mb-beta"}},
		humans:    map[string][]string{},
		mailboxes: map[string]bool{"mb-beta": true, "mb-gamma": true},
	}
	got, err := d.bindAddresses(d.mustBind(t, nil), []string{"mb-gamma", "mb-beta", "mb-gamma"})
	if err != nil || strings.Join(got.Mentions, ",") != "mb-beta,mb-gamma" {
		t.Fatalf("bindAddresses = %+v, %v", got, err)
	}
	// An alias or handle is not an address.
	if _, err := d.bindAddresses(d.mustBind(t, nil), []string{"beta"}); !buserr.HasCode(err, "unknown_recipient") {
		t.Fatalf("alias accepted as address: %v", err)
	}
	many := map[string]bool{}
	var addresses []string
	for i := range 40 {
		a := "mb-" + strings.Repeat("z", i+1)
		many[a] = true
		addresses = append(addresses, a)
	}
	d.mailboxes = many
	if _, err := d.bindAddresses(d.mustBind(t, nil), addresses); !buserr.HasCode(err, "usage") {
		t.Fatalf("too many typed mentions: %v", err)
	}
}

func (d mentionDirectory) mustBind(t *testing.T, names []string) envelope.Attention {
	t.Helper()
	got, err := d.bind(names, nil)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPrepareAttentionAcceptsTypedMentionsOfRoomMembers(t *testing.T) {
	w := newTeamWorld(t)
	casey := w.join(t, "casey", identity.ActorKindOperator, opCasey)
	builder := w.join(t, "builder", identity.ActorKindAgent, opCasey)
	room := "team-room"
	post := func() envelope.Envelope {
		return envelope.Envelope{Room: &room, To: room, From: casey.Self, Needs: "none", Marker: "PROGRESS"}
	}
	recipients := []string{builder.Identity.Mailbox}

	e := post()
	if err := casey.prepareAttention(w.ctx, SendRequest{MentionAddresses: []string{builder.Identity.Mailbox}}, &e, recipients, nil); err != nil {
		t.Fatal(err)
	}
	if got := envelope.AttentionFor(&e); len(got.Mentions) != 1 || got.Mentions[0] != builder.Identity.Mailbox || len(got.Responders) != 0 {
		t.Fatalf("typed mention attention = %+v", got)
	}

	for name, test := range map[string]struct {
		req  SendRequest
		code string
		edit func(*envelope.Envelope)
	}{
		"alias is not an address": {SendRequest{MentionAddresses: []string{builder.Identity.Alias}}, "unknown_recipient", nil},
		"non-member address":      {SendRequest{MentionAddresses: []string{casey.Self}}, "unknown_recipient", nil},
		"direct message":          {SendRequest{MentionAddresses: []string{builder.Identity.Mailbox}}, "usage", func(e *envelope.Envelope) { e.Room = nil }},
		"too many":                {SendRequest{MentionAddresses: make([]string, envelope.MaxAttention+1)}, "usage", nil},
	} {
		e := post()
		if test.edit != nil {
			test.edit(&e)
		}
		if err := casey.prepareAttention(w.ctx, test.req, &e, recipients, nil); !buserr.HasCode(err, test.code) {
			t.Errorf("%s: %v, want %s", name, err, test.code)
		}
	}
}

func TestRosterResolvesOwnerAmongOperatorsSharingAHandle(t *testing.T) {
	w := newTeamWorld(t)
	short := &identity.OperatorInfo{Handle: "casey", Name: "casey"}
	app := w.join(t, "app", identity.ActorKindOperator, short)
	shell := w.join(t, "shell", identity.ActorKindOperator, opCasey)
	spare := w.join(t, "spare", identity.ActorKindOperator, opCasey)
	helper := w.join(t, "helper", identity.ActorKindAgent, short)
	other := w.join(t, "other", identity.ActorKindAgent, &identity.OperatorInfo{Handle: "casey", Name: "Other"})

	if _, err := app.Rooms.Create(w.ctx, adapters.CreateRoomInput{Name: "team-room", Private: true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Rooms.Invite(w.ctx, "team-room", []string{helper.Self, other.Self, shell.Self, spare.Self}); err != nil {
		t.Fatal(err)
	}
	check := func(stage string, want map[string]string) {
		t.Helper()
		roster, err := app.Rooms.Roster(w.ctx, "team-room")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range roster.Participants {
			expected, ok := want[p.Address]
			if !ok {
				continue
			}
			got := ""
			if p.Owner != nil {
				got = *p.Owner
			}
			if got != expected {
				t.Errorf("%s: owner of %s = %q, want %q", stage, p.Address, got, expected)
			}
		}
		found, err := app.Rooms.InviteCandidates(w.ctx, "team-room", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range found.Operators {
			for _, ag := range op.Agents {
				if want[ag.Address] != op.Address {
					t.Errorf("%s: candidates list %s under %s, roster says %q", stage, ag.Address, op.Address, want[ag.Address])
				}
			}
		}
	}

	// Invited operators have not joined, so only the app's mailbox counts.
	check("one joined", map[string]string{helper.Self: app.Self, other.Self: app.Self})
	if _, err := shell.Rooms.Join(w.ctx, "team-room"); err != nil {
		t.Fatal(err)
	}
	check("two joined", map[string]string{helper.Self: app.Self, other.Self: ""})
}
