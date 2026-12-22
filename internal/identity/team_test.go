package identity

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type teamFixture struct {
	ctx   context.Context
	base  string
	dir   *FileDirectory
	clock int64
}

func newTeamFixture(t *testing.T) *teamFixture {
	t.Helper()
	base := t.TempDir()
	return &teamFixture{ctx: t.Context(), base: base, dir: NewFileDirectory(filepath.Join(base, "directory")), clock: 1_000_000}
}

func (f *teamFixture) now() int64 { return f.clock }

func (f *teamFixture) ensure(t *testing.T, name, kind string, op *OperatorInfo) *Session {
	t.Helper()
	s, err := EnsureIdentity(f.ctx, EnsureOptions{
		Root: filepath.Join(f.base, "root-"+name), Directory: f.dir, Host: "codex",
		Session: "sess-" + name, Principal: name, ActorKind: kind, Operator: op, Now: f.now,
	})
	if err != nil {
		t.Fatalf("ensure %s: %v", name, err)
	}
	return s
}

var casey = &OperatorInfo{Handle: "casey", Name: "Casey Doe"}

func TestTeamOwnershipNeedsOneVerifiedOperatorMailbox(t *testing.T) {
	f := newTeamFixture(t)
	operator := f.ensure(t, "casey-op", ActorKindOperator, casey)
	owned := f.ensure(t, "builder", ActorKindAgent, casey)
	stray := f.ensure(t, "stray", ActorKindAgent, nil)
	orphan := f.ensure(t, "orphan", ActorKindAgent, &OperatorInfo{Handle: "nobody", Name: "Nobody"})

	team, err := owned.Team(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	op, ok := team.Member(operator.Mailbox)
	if !ok || op.Kind != ActorKindOperator || op.Handle != "casey" || op.Name != "Casey Doe" || op.Owner != nil {
		t.Fatalf("operator projection = %+v ok=%v", op, ok)
	}
	agent, ok := team.Member(owned.Mailbox)
	if !ok || agent.Owner == nil || *agent.Owner != operator.Mailbox || agent.Name != agent.Alias {
		t.Fatalf("owned agent projection = %+v", agent)
	}
	for _, s := range []*Session{stray, orphan} {
		if m, ok := team.Member(s.Mailbox); !ok || m.Owner != nil {
			t.Fatalf("unattributed agent %s got owner %+v", s.Mailbox, m)
		}
	}
	if got := team.AgentsOf(operator.Mailbox); len(got) != 1 || got[0].Address != owned.Mailbox {
		t.Fatalf("AgentsOf = %+v", got)
	}
	if ops := team.Operators(); len(ops) != 1 || ops[0].Address != operator.Mailbox {
		t.Fatalf("Operators = %+v", ops)
	}
	if m, ok := team.Member(owned.Address); !ok || m.Address != owned.Mailbox {
		t.Fatalf("lookup by session address = %+v ok=%v", m, ok)
	}
	if _, ok := team.Member("missing"); ok {
		t.Fatal("unknown address resolved")
	}

	// A second operator mailbox claiming the same handle makes ownership ambiguous.
	f.ensure(t, "casey-laptop", ActorKindOperator, casey)
	team, err = owned.Team(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := team.Member(owned.Mailbox); m.Owner != nil {
		t.Fatalf("ambiguous handle still produced owner %q", *m.Owner)
	}
}

func TestTeamMemberMatchesAddressAliasNameOrHandle(t *testing.T) {
	m := TeamMember{Address: "mb-one", Alias: "repo-codex", Name: "Casey Doe", Handle: "casey"}
	for _, q := range []string{"", "  ", "MB-ONE", "codex", "doe", "case"} {
		if !m.Matches(q) {
			t.Errorf("query %q did not match", q)
		}
	}
	if m.Matches("zz") {
		t.Error("unrelated query matched")
	}
}

func TestTeamOfNilSessionAndNilDirectoryIsEmpty(t *testing.T) {
	var s *Session
	team, err := s.Team(t.Context())
	if err != nil || len(team.Members()) != 0 {
		t.Fatalf("nil session team = %+v, %v", team.Members(), err)
	}
	team, err = LoadTeam(t.Context(), nil, 0)
	if err != nil || len(team.Members()) != 0 {
		t.Fatalf("nil directory team = %+v, %v", team.Members(), err)
	}
}

func TestSetActivityKeepsSinceAndSignsOwnRecordOnly(t *testing.T) {
	f := newTeamFixture(t)
	agent := f.ensure(t, "worker", ActorKindAgent, casey)
	peer := f.ensure(t, "peer", ActorKindAgent, nil)

	view, err := agent.SetActivity(f.ctx, "working", "  running   tests ")
	if err != nil {
		t.Fatal(err)
	}
	if view.State != ActivityWorking || view.Label == nil || *view.Label != "running tests" || view.Source != ActivityReported || view.Since == nil {
		t.Fatalf("working view = %+v", view)
	}
	firstSince := *view.Since
	f.clock += 5_000
	if view, err = agent.SetActivity(f.ctx, "working", "running tests"); err != nil || *view.Since != firstSince {
		t.Fatalf("repeat report moved since: %+v, %v", view, err)
	}
	f.clock += 5_000
	if view, err = agent.SetActivity(f.ctx, "idle", ""); err != nil || view.Since == nil || *view.Since == firstSince {
		t.Fatalf("state change kept old since: %+v, %v", view, err)
	}

	// A peer forges the agent's record with its own key. Readers ignore it.
	forged := ActivityRecord{Session: agent.ID, State: ActivityTyping, Since: f.clock, At: f.clock}
	sig, err := signTuple(peer.sessionKey, []any{ActivityTag, forged})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.dir.Change(f.ctx, ActivityKeyPrefix+agent.ID, func(map[string]any) (map[string]any, any, error) {
		return map[string]any{"data": forged, "sig": sig}, nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	// A record stored under a key that names no verified session is ignored too.
	if _, err := f.dir.Change(f.ctx, ActivityKeyPrefix+"unknown", func(map[string]any) (map[string]any, any, error) {
		return map[string]any{"data": forged, "sig": sig}, nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	team, err := peer.Team(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := team.Member(agent.Mailbox); m.Activity.State != ActivityActive || m.Activity.Source != ActivityDerived {
		t.Fatalf("forged activity accepted: %+v", m.Activity)
	}
}

func TestActivityRecordsStayOutOfSignedSessionRows(t *testing.T) {
	f := newTeamFixture(t)
	agent := f.ensure(t, "worker", ActorKindAgent, nil)
	if _, err := agent.SetActivity(f.ctx, "typing", ""); err != nil {
		t.Fatal(err)
	}
	// Older readers list only "sessions." keys and must still verify every row.
	rows, err := f.dir.List(f.ctx, "sessions.")
	if err != nil {
		t.Fatal(err)
	}
	for key, raw := range rows {
		if strings.HasPrefix(key, ActivityKeyPrefix) {
			t.Fatalf("activity key %s leaked into session listing", key)
		}
		if _, err := parseAndVerifyDirRow(raw); err != nil {
			t.Fatalf("session row %s no longer verifies: %v", key, err)
		}
		data, _ := json.Marshal(raw)
		if strings.Contains(string(data), "typing") {
			t.Fatalf("session row carries activity: %s", data)
		}
	}
}

func TestSetActivityRejectsBadInputAndUnwritableSessions(t *testing.T) {
	f := newTeamFixture(t)
	agent := f.ensure(t, "worker", ActorKindAgent, nil)
	cases := []struct {
		state, label, code string
	}{
		{"sleeping", "", "usage"},
		{"offline", "", "usage"},
		{"typing", "label", "usage"},
		{"working", strings.Repeat("x", MaxActivityLabelRunes+1), "usage"},
		{"working", "tab‮name", "usage"},
		{"working", "ghp_" + strings.Repeat("A", 36), "secret_detected"},
	}
	for _, c := range cases {
		if _, err := agent.SetActivity(f.ctx, c.state, c.label); !buserr.HasCode(err, c.code) {
			t.Errorf("SetActivity(%q, %q) = %v, want %s", c.state, c.label, err, c.code)
		}
	}
	var nilSession *Session
	if _, err := nilSession.SetActivity(f.ctx, "idle", ""); !buserr.HasCode(err, "no_agent") {
		t.Errorf("nil session: %v", err)
	}
	offline := &Session{ID: "x", now: f.now}
	if _, err := offline.SetActivity(f.ctx, "idle", ""); !buserr.HasCode(err, "directory_offline") {
		t.Errorf("no directory: %v", err)
	}
	readOnly := &Session{ID: "x", now: f.now, existingOnly: true, dir: f.dir}
	if _, err := readOnly.SetActivity(f.ctx, "idle", ""); !buserr.HasCode(err, "read_only") {
		t.Errorf("read-only session: %v", err)
	}
}

func TestResolveActivityDerivesOfflineActiveAndDecay(t *testing.T) {
	now := int64(10_000_000)
	typing := &ActivityRecord{State: ActivityTyping, Since: now - 1000, At: now - 1000}
	stale := &ActivityRecord{State: ActivityTyping, Since: now - TypingTTLMS - 1, At: now - TypingTTLMS - 1}
	longWork := &ActivityRecord{State: ActivityWorking, Label: "build", Since: now - WorkingTTLMS - 10, At: now - WorkingTTLMS - 10}
	idle := &ActivityRecord{State: ActivityIdle, Since: now - 720_000, At: now - 720_000}

	cases := []struct {
		name   string
		lease  bool
		record *ActivityRecord
		state  ActivityState
		source ActivitySource
		since  bool
	}{
		{"offline without report", false, nil, ActivityOffline, ActivityDerived, false},
		{"offline keeps last report time", false, typing, ActivityOffline, ActivityDerived, true},
		{"leased without report", true, nil, ActivityActive, ActivityDerived, false},
		{"typing", true, typing, ActivityTyping, ActivityReported, true},
		{"stale typing", true, stale, ActivityIdle, ActivityDerived, true},
		{"stale working", true, longWork, ActivityIdle, ActivityDerived, true},
		{"idle never decays", true, idle, ActivityIdle, ActivityReported, true},
	}
	for _, c := range cases {
		view := ResolveActivity(c.lease, c.record, now)
		if view.State != c.state || view.Source != c.source || (view.Since != nil) != c.since {
			t.Errorf("%s: %+v", c.name, view)
		}
		if view.State == ActivityIdle && view.Label != nil {
			t.Errorf("%s: idle carried a label", c.name)
		}
	}
}

func TestVerifyActivityRecordRejectsMalformedRecords(t *testing.T) {
	f := newTeamFixture(t)
	agent := f.ensure(t, "worker", ActorKindAgent, nil)
	good := ActivityRecord{Session: agent.ID, State: ActivityIdle, Since: 1, At: 1}
	sig, err := signTuple(agent.sessionKey, []any{ActivityTag, good})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := verifyActivityRecord(map[string]any{"data": good, "sig": sig}, agent.ID, agent.cert.Session); !ok {
		t.Fatal("valid record rejected")
	}
	badState := good
	badState.State = "sleeping"
	badLabel := good
	badLabel.Label = "not for idle"
	for name, raw := range map[string]map[string]any{
		"other session": {"data": good, "sig": sig},
		"bad state":     {"data": badState, "sig": sig},
		"bad label":     {"data": badLabel, "sig": sig},
		"bad json":      {"data": func() {}},
	} {
		id := agent.ID
		if name == "other session" {
			id = "someone-else"
		}
		if _, ok := verifyActivityRecord(raw, id, agent.cert.Session); ok {
			t.Errorf("%s accepted", name)
		}
	}
	if _, ok := verifyActivityRecord(map[string]any{"data": good, "sig": sig}, agent.ID, "not-base64!"); ok {
		t.Error("bad session key accepted")
	}
	if _, ok := agent.verifyActivity(nil); ok {
		t.Error("empty record accepted")
	}
}

func TestTeamHelpersPreferLeasedAndRecentSessions(t *testing.T) {
	now := int64(5_000)
	principal := "legacy-name"
	legacy := &DirRow{Cert: Cert{Principal: &principal}, Data: SessionData{ID: "a", Mailbox: "mb", Legacy: true}}
	if mailboxOf(legacy) != "legacy-name" || actorKindOf(legacy) != ActorKindAgent {
		t.Fatalf("legacy row projected as %q/%q", mailboxOf(legacy), actorKindOf(legacy))
	}
	row := func(id string, until int64) *DirRow {
		return &DirRow{Data: SessionData{ID: id, Mailbox: "mb", Lease: Lease{Until: until}}}
	}
	expired := teamCandidate{row: row("a", now-1), activity: &ActivityRecord{At: now}}
	leasedOld := teamCandidate{row: row("b", now+1), activity: &ActivityRecord{At: 1}}
	leasedNew := teamCandidate{row: row("c", now+1), activity: &ActivityRecord{At: 2}}
	leasedSilent := teamCandidate{row: row("d", now+1)}
	tieLow := teamCandidate{row: row("e", now+1)}
	got := pickRepresentative([]teamCandidate{expired, leasedSilent, leasedOld, leasedNew}, now)
	if got.row.Data.ID != "c" {
		t.Fatalf("representative = %s, want the leased session with the newest report", got.row.Data.ID)
	}
	if got := pickRepresentative([]teamCandidate{leasedSilent, tieLow}, now); got.row.Data.ID != "d" {
		t.Fatalf("tie broke to %s, want the lowest session id", got.row.Data.ID)
	}

	team := Team{members: map[string]TeamMember{"mb": {Address: "mb"}}, aliases: map[string]string{"session-addr": "mb", "gone": "missing"}}
	if m, ok := team.Member("session-addr"); !ok || m.Address != "mb" {
		t.Fatalf("alias lookup = %+v %v", m, ok)
	}
	if _, ok := team.Member("gone"); ok {
		t.Fatal("alias to a missing mailbox resolved")
	}
	if isoMillis(0) != nil {
		t.Fatal("zero time rendered")
	}
}

func TestTeamOwnerAmongOperatorsSharingAHandle(t *testing.T) {
	f := newTeamFixture(t)
	short := &OperatorInfo{Handle: "casey", Name: "casey"}
	app := f.ensure(t, "app", ActorKindOperator, short)
	shell := f.ensure(t, "shell", ActorKindOperator, casey)
	extra := f.ensure(t, "extra", ActorKindOperator, casey)
	fromApp := f.ensure(t, "from-app", ActorKindAgent, short)
	fromShell := f.ensure(t, "from-shell", ActorKindAgent, casey)
	unnamed := f.ensure(t, "unnamed", ActorKindAgent, &OperatorInfo{Handle: "casey", Name: "Someone Else"})

	team, err := app.Team(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		joined []string
		agent  *Session
		want   string
	}{
		{"name match without a room", nil, fromApp, app.Mailbox},
		{"two same-named operators without a room", nil, fromShell, ""},
		{"both joined, app name", []string{app.Mailbox, shell.Mailbox}, fromApp, app.Mailbox},
		{"both joined, shell name", []string{app.Mailbox, shell.Mailbox}, fromShell, shell.Mailbox},
		{"both joined, no name match", []string{app.Mailbox, shell.Mailbox}, unnamed, ""},
		{"only one joined", []string{shell.Mailbox}, unnamed, shell.Mailbox},
		{"same-named operators both joined", []string{shell.Mailbox, extra.Mailbox}, fromShell, ""},
		{"joined by session address", []string{shell.Address}, unnamed, shell.Mailbox},
		{"unrelated member joined", []string{unnamed.Mailbox, "missing"}, fromApp, app.Mailbox},
	} {
		m, ok := team.InRoom(tc.joined).Member(tc.agent.Mailbox)
		got := ""
		if m.Owner != nil {
			got = *m.Owner
		}
		if !ok || got != tc.want {
			t.Errorf("%s: owner = %q, want %q", tc.name, got, tc.want)
		}
	}
	if m, _ := team.Member(unnamed.Mailbox); m.Owner != nil {
		t.Fatalf("InRoom changed the original team: %q", *m.Owner)
	}
}
