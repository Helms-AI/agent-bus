package router

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/protocol"
	"github.com/ryanhelms/agent-bus/internal/state"
)

func TestGoldenInboxPolicyAndWaitMetadata(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "inbox-rooms-meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Inbox struct {
			Items                   []InboxItem `json:"items"`
			PriorityClassifications []struct {
				ID   string `json:"id"`
				Tier string `json:"tier"`
				Rank int    `json:"rank"`
			} `json:"priority_classifications"`
			PriorityOrder     []string         `json:"priority_order"`
			ChronologicalOrder []string        `json:"chronological_order"`
			InfoOnlyIDs       []string         `json:"info_only_ids"`
			NeedsAnswerIDs    []string         `json:"needs_answer_ids"`
			MarkerFilteredIDs []string         `json:"marker_filtered_ids"`
			WaitMetadata      []map[string]any `json:"wait_metadata"`
		} `json:"inbox"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	strat := PriorityInboxStrategy{}
	for i, it := range doc.Inbox.Items {
		c := strat.Classify(it)
		want := doc.Inbox.PriorityClassifications[i]
		if c.Tier != want.Tier || c.Rank != want.Rank {
			t.Fatalf("Classify(%s) = %+v, want %+v", it.Envelope.ID, c, want)
		}
	}

	ordered := strat.Order(doc.Inbox.Items)
	gotOrder := make([]string, len(ordered))
	for i, it := range ordered {
		gotOrder[i] = it.Envelope.ID
	}
	if !slices.Equal(gotOrder, doc.Inbox.PriorityOrder) {
		t.Fatalf("PriorityOrder mismatch:\ngot:  %v\nwant: %v", gotOrder, doc.Inbox.PriorityOrder)
	}

	chrono := ChronologicalInboxStrategy{}.Order(doc.Inbox.Items)
	gotChrono := make([]string, len(chrono))
	for i, it := range chrono {
		gotChrono[i] = it.Envelope.ID
	}
	if !slices.Equal(gotChrono, doc.Inbox.ChronologicalOrder) {
		t.Fatalf("ChronologicalOrder mismatch: %v vs %v", gotChrono, doc.Inbox.ChronologicalOrder)
	}

	var gotInfoOnly, gotNeedsAns, gotMarkerFilt []string
	for _, it := range doc.Inbox.Items {
		if strat.Matches(it, InboxFilter{InfoOnly: true}) {
			gotInfoOnly = append(gotInfoOnly, it.Envelope.ID)
		}
		if strat.Matches(it, InboxFilter{Needs: []string{"answer"}}) {
			gotNeedsAns = append(gotNeedsAns, it.Envelope.ID)
		}
		if strat.Matches(it, InboxFilter{Markers: []string{"PROGRESS", "INVITE"}}) {
			gotMarkerFilt = append(gotMarkerFilt, it.Envelope.ID)
		}
	}
	if !slices.Equal(gotInfoOnly, doc.Inbox.InfoOnlyIDs) {
		t.Fatalf("InfoOnly mismatch: got %v, want %v", gotInfoOnly, doc.Inbox.InfoOnlyIDs)
	}
	if !slices.Equal(gotNeedsAns, doc.Inbox.NeedsAnswerIDs) {
		t.Fatalf("NeedsAnswer mismatch: got %v, want %v", gotNeedsAns, doc.Inbox.NeedsAnswerIDs)
	}
	if !slices.Equal(gotMarkerFilt, doc.Inbox.MarkerFilteredIDs) {
		t.Fatalf("MarkerFiltered mismatch: got %v, want %v", gotMarkerFilt, doc.Inbox.MarkerFilteredIDs)
	}

	wm := WaitMetadata(ordered)
	if len(wm) != len(doc.Inbox.WaitMetadata) {
		t.Fatalf("WaitMetadata len mismatch: %d vs %d", len(wm), len(doc.Inbox.WaitMetadata))
	}
	for i := range wm {
		gb, _ := canonical.Bytes(wm[i], true)
		wb, _ := canonical.Bytes(doc.Inbox.WaitMetadata[i], true)
		if string(gb) != string(wb) {
			t.Fatalf("WaitMetadata[%d] mismatch:\ngot:  %s\nwant: %s", i, gb, wb)
		}
	}
}

func TestQuietHoursDSTAndMidnight(t *testing.T) {
	h := &HoursSpec{TZ: "America/New_York", Days: []int{1, 2, 3, 4, 5}, Start: "09:00", End: "17:00"}
	if !WithinHours(h, time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)) {
		t.Fatal("Monday noon EST must be within hours")
	}
	if WithinHours(h, time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)) {
		t.Fatal("Monday 22:00 EST must be outside hours")
	}
	if WithinHours(h, time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC)) {
		t.Fatal("Saturday must be outside hours")
	}
	friEve := time.Date(2026, 12, 11, 23, 0, 0, 0, time.UTC)
	if got := NextOpen(h, friEve).Format("2006-01-02T15:04:05.000Z"); got != "2026-12-14T14:00:00.000Z" {
		t.Fatalf("NextOpen Friday evening = %s, want 2026-12-14T14:00:00.000Z", got)
	}

	night := &HoursSpec{TZ: "UTC", Start: "22:00", End: "06:00"}
	if !WithinHours(night, time.Date(2026, 12, 7, 23, 30, 0, 0, time.UTC)) || WithinHours(night, time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)) {
		t.Fatal("midnight wrap check failed")
	}
	if got := LocalDay(h, time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)); got != "2026-12-07" {
		t.Fatalf("LocalDay NY 22:00 EST = %s, want 2026-12-07", got)
	}
}

func TestRouterSendReceiveRoomsAndTimeouts(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	makeR := func(agent string) *Router {
		dir := t.TempDir()
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: agent, Hub: hub})
		return New(Options{
			RawConfig: map[string]any{
				"rooms": map[string]any{"create_by": "*", "name_prefix": "work", "max_open": 5, "private_by_default": true},
			},
			Adapters: map[string]adapters.Adapter{"fake": ad},
			Routes:   []string{"fake"},
			Self:     agent,
			State:    state.NewFileState(filepath.Join(dir, "state"), clock),
			Sink:     state.NewRecordSink(filepath.Join(dir, "records"), "", clock),
			Now:      clock,
		})
	}

	a := makeR("agent-a")
	b := makeR("agent-b")

	if _, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "other-x"}, nil); !buserr.HasCode(err, "bad_room_name") {
		t.Fatalf("expected bad_room_name without prefix, got %v", err)
	}
	cr, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name: "work-proj-1", Purpose: "Feature", Refs: []string{"https://example.test/r/1"},
	}, nil)
	if err != nil || !cr.Created || !cr.Room.Private {
		t.Fatalf("Create room failed: %+v err=%v", cr, err)
	}
	if _, err := a.Rooms.Invite(ctx, "work-proj-1", []string{"agent-b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Rooms.Join(ctx, "work-proj-1"); err != nil {
		t.Fatal(err)
	}

	ttl := float64(600)
	room := "work-proj-1"
	_, err = a.Send(ctx, SendRequest{
		To:      "agent-b",
		Room:    &room,
		Thread:  "PROJ-1",
		Marker:  "QUESTION",
		Subject: "PROJ-1 Need answer",
		Body:    "Should we enable cache?",
		Needs:   "answer",
		TTL:     &ttl,
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	recB, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recB.Messages) != 2 { // INVITE + QUESTION
		t.Fatalf("expected INVITE + QUESTION for B, got %+v err=%v", recB, err)
	}
	if recB.Messages[0].Envelope.Marker != "INVITE" || recB.Messages[1].Envelope.Marker != "QUESTION" {
		t.Fatalf("unexpected priority ordering: %v / %v", recB.Messages[0].Envelope.Marker, recB.Messages[1].Envelope.Marker)
	}

	// Timeouts before expiry -> 0; after 601s -> 1 posted TIMEOUT
	tBefore, _ := a.Timeouts(ctx, false)
	if len(tBefore.Timeouts) != 0 {
		t.Fatalf("expected 0 timeouts before TTL, got %d", len(tBefore.Timeouts))
	}
	now = now.Add(601 * time.Second)
	tAfter, _ := a.Timeouts(ctx, true)
	if len(tAfter.Timeouts) != 1 || !tAfter.Timeouts[0].SentNow {
		t.Fatalf("expected 1 sent TIMEOUT, got %+v", tAfter)
	}
	// Mark handled filters prior messages on next unread receive
	if err := b.MarkHandled(ctx, recB.Messages); err != nil {
		t.Fatal(err)
	}
	recB2, _ := b.Receive(ctx, ReceiveFilter{})
	if len(recB2.Messages) != 1 || recB2.Messages[0].Envelope.Marker != "TIMEOUT" {
		t.Fatalf("expected only TIMEOUT remaining unread, got %+v", recB2.Messages)
	}
}

func TestRouterSendWithProtocolFieldsAndReloadBarrier(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	protoRoot := t.TempDir()
	if _, err := protocol.InitKeys(protoRoot, nil); err != nil {
		t.Fatal(err)
	}
	regAdmin, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root:       protoRoot,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gen, err := regAdmin.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}

	b1 := protocol.BuiltinProtocol()
	b1.Fields = map[string]protocol.FieldSpec{
		"scope": {Type: "string"},
	}
	b1.Rules = map[string]protocol.RuleSpec{
		"HANDOFF": {Required: []string{"body", "fields.scope"}},
	}
	v1, err := regAdmin.Publish(ctx, b1, protocol.PublishOptions{
		Actor:            "admin",
		ExpectedRevision: gen.Revision,
	})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}

	makeWithProto := func(agent string) (*Router, *protocol.Runtime) {
		dir := t.TempDir()
		rt := protocol.OpenRuntime(regAdmin, agent+"-sess")
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: agent, Hub: hub})
		return New(Options{
			Adapters: map[string]adapters.Adapter{"fake": ad},
			Routes:   []string{"fake"},
			Self:     agent,
			State:    state.NewFileState(filepath.Join(dir, "state"), clock),
			Sink:     state.NewRecordSink(filepath.Join(dir, "records"), "", clock),
			Protocol: rt,
			Now:      clock,
		}), rt
	}

	alpha, rtAlpha := makeWithProto("agent-alpha")
	beta, rtBeta := makeWithProto("agent-beta")
	if _, err := rtAlpha.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rtBeta.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	res, err := alpha.Send(ctx, SendRequest{
		To:             "agent-beta",
		Thread:         "PROJ-1",
		Marker:         "HANDOFF",
		Subject:        "PROJ-1 Spec ready",
		Body:           "Implement feature",
		ProtocolFields: map[string]any{"scope": "catalyst-app"},
	})
	if err != nil {
		t.Fatalf("Send with ProtocolFields failed: %v", err)
	}
	if res.Envelope.Protocol == nil || res.Envelope.Protocol.Revision != v1.Revision {
		t.Fatalf("unexpected stamped protocol: %+v, want rev %s", res.Envelope.Protocol, v1.Revision)
	}
	if got := res.Envelope.ProtocolFields["scope"]; got != "catalyst-app" {
		t.Fatalf("protocol_fields.scope = %v, want catalyst-app", got)
	}

	rec, err := beta.Receive(ctx, ReceiveFilter{})
	if err != nil || len(rec.Messages) != 1 {
		t.Fatalf("beta Receive failed: %+v err=%v", rec, err)
	}
	if rec.Messages[0].Envelope.ProtocolFields["scope"] != "catalyst-app" {
		t.Fatalf("received protocol_fields mismatch: %+v", rec.Messages[0].Envelope.ProtocolFields)
	}

	// Publish v2 -> stale sender must hit protocol_context_required before sending ProtocolFields.
	b2 := protocol.BuiltinProtocol()
	b2.Title = "Protocol v2"
	b2.Fields = map[string]protocol.FieldSpec{
		"scope": {Type: "string"},
	}
	v2, err := regAdmin.Publish(ctx, b2, protocol.PublishOptions{
		Actor:            "admin",
		ExpectedRevision: v1.Revision,
	})
	if err != nil {
		t.Fatalf("Publish v2: %v", err)
	}
	if _, err := alpha.Send(ctx, SendRequest{
		To:             "agent-beta",
		Thread:         "PROJ-1",
		Marker:         "HANDOFF",
		Subject:        "PROJ-1 Stale send",
		ProtocolFields: map[string]any{"scope": "catalyst-app"},
	}); !buserr.HasCode(err, "protocol_context_required") {
		t.Fatalf("expected protocol_context_required on stale session, got %v", err)
	}

	if _, err := rtAlpha.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	res2, err := alpha.Send(ctx, SendRequest{
		To:             "agent-beta",
		Thread:         "PROJ-1",
		Marker:         "HANDOFF",
		Subject:        "PROJ-1 Reloaded send",
		ProtocolFields: map[string]any{"scope": "catalyst-app"},
	})
	if err != nil {
		t.Fatalf("Send after reload failed: %v", err)
	}
	if res2.Envelope.Protocol == nil || res2.Envelope.Protocol.Revision != v2.Revision {
		t.Fatalf("expected v2 revision %s, got %+v", v2.Revision, res2.Envelope.Protocol)
	}
}

func TestRoomInviteForwardsRefsAndArchiveDeliversRoomArchived(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	makeR := func(agent string) *Router {
		dir := t.TempDir()
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: agent, Hub: hub})
		return New(Options{
			RawConfig: map[string]any{
				"rooms": map[string]any{"create_by": "*", "max_open": 10, "private_by_default": true},
			},
			Adapters: map[string]adapters.Adapter{"fake": ad},
			Routes:   []string{"fake"},
			Self:     agent,
			State:    state.NewFileState(filepath.Join(dir, "state"), clock),
			Sink:     state.NewRecordSink(filepath.Join(dir, "records"), "", clock),
			Now:      clock,
		})
	}

	a := makeR("agent-a")
	b := makeR("agent-b")
	c := makeR("agent-c")

	refs := []string{"doc:agent-bus/smoke-test", "https://example.test/spec/1"}
	sub := "PROJ-42"
	cr, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "private-smoke",
		Purpose: "Room refs and archive test",
		Subject: &sub,
		Refs:    refs,
	}, nil)
	if err != nil || !cr.Created {
		t.Fatalf("Create room failed: %+v err=%v", cr, err)
	}

	// Bug 4: INVITE envelope must forward room refs (prefixed by room:<name>, capped at MaxRefsCount).
	invRes, err := a.Rooms.Invite(ctx, "private-smoke", []string{"agent-b"})
	if err != nil || len(invRes) != 1 || invRes[0]["invite_sent"] != true {
		t.Fatalf("Invite failed: %+v err=%v", invRes, err)
	}
	recB, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recB.Messages) != 1 {
		t.Fatalf("expected 1 INVITE for B, got %+v err=%v", recB, err)
	}
	invEnv := recB.Messages[0].Envelope
	if invEnv.Marker != "INVITE" {
		t.Fatalf("expected INVITE marker, got %s", invEnv.Marker)
	}
	wantRefs := []string{"room:private-smoke", "doc:agent-bus/smoke-test", "https://example.test/spec/1"}
	if !slices.Equal(invEnv.Refs, wantRefs) {
		t.Fatalf("INVITE refs = %v, want %v", invEnv.Refs, wantRefs)
	}
	if invEnv.Thread != "PROJ-42" {
		t.Fatalf("INVITE thread = %q, want PROJ-42", invEnv.Thread)
	}
	if err := b.MarkHandled(ctx, recB.Messages); err != nil {
		t.Fatal(err)
	}

	// Update room refs and invite C -> C gets updated refs.
	if _, err := a.Rooms.Update(ctx, adapters.UpdateRoomInput{
		Name: "private-smoke",
		Refs: []string{"doc:agent-bus/updated-ref"},
	}); err != nil {
		t.Fatalf("Update room failed: %v", err)
	}
	if _, err := a.Rooms.Invite(ctx, "private-smoke", []string{"agent-c"}); err != nil {
		t.Fatalf("Invite C failed: %v", err)
	}
	recC, err := c.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recC.Messages) != 1 {
		t.Fatalf("expected 1 INVITE for C, got %+v err=%v", recC, err)
	}
	wantUpdatedRefs := []string{"room:private-smoke", "doc:agent-bus/updated-ref"}
	if !slices.Equal(recC.Messages[0].Envelope.Refs, wantUpdatedRefs) {
		t.Fatalf("updated INVITE refs = %v, want %v", recC.Messages[0].Envelope.Refs, wantUpdatedRefs)
	}

	// B joins, C does NOT join. Then A archives the room.
	if _, err := b.Rooms.Join(ctx, "private-smoke"); err != nil {
		t.Fatalf("B Join failed: %v", err)
	}

	// Bug 2: Archiving must emit and deliver ROOM-ARCHIVED wakeup to room members.
	woke := make(chan *envelope.Envelope, 4)
	unsub, err := b.Adapters["fake"].Subscribe(ctx, adapters.HistoryFilter{Address: "agent-b", Box: "inbox"}, func(m adapters.InboundMessage) {
		if m.Envelope != nil {
			woke <- m.Envelope
		}
	})
	if err != nil {
		t.Fatalf("B Subscribe failed: %v", err)
	}
	defer unsub()

	if _, err := a.Rooms.Archive(ctx, "private-smoke"); err != nil {
		t.Fatalf("Archive failed: %v", err)
	}
	select {
	case env := <-woke:
		if env.Marker != "ROOM-ARCHIVED" || env.Room == nil || *env.Room != "private-smoke" {
			t.Fatalf("unexpected wakeup envelope: %+v", env)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ROOM-ARCHIVED wakeup on member subscription")
	}

	recB2, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recB2.Messages) != 1 || recB2.Messages[0].Envelope.Marker != "ROOM-ARCHIVED" {
		t.Fatalf("expected 1 ROOM-ARCHIVED in B inbox, got %+v err=%v", recB2, err)
	}
	if err := b.MarkHandled(ctx, recB2.Messages); err != nil {
		t.Fatal(err)
	}

	// Archiving an already-archived room must be idempotent and NOT deliver a second ROOM-ARCHIVED.
	if _, err := a.Rooms.Archive(ctx, "private-smoke"); err != nil {
		t.Fatalf("second Archive failed: %v", err)
	}
	recB3, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recB3.Messages) != 0 {
		t.Fatalf("expected 0 duplicate ROOM-ARCHIVED messages on second Archive, got %+v err=%v", recB3, err)
	}

	// Max 32 refs on room still produces a valid capped INVITE envelope.
	maxRefs := make([]string, envelope.MaxRefsCount)
	for i := range maxRefs {
		maxRefs[i] = "doc:agent-bus/ref-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String()
	}
	if _, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "private-max-refs", Refs: maxRefs}, nil); err != nil {
		t.Fatalf("Create max-refs room failed: %v", err)
	}
	invMax, err := a.Rooms.Invite(ctx, "private-max-refs", []string{"agent-b"})
	if err != nil || len(invMax) != 1 || invMax[0]["invite_sent"] != true {
		t.Fatalf("Invite max-refs room failed: %+v err=%v", invMax, err)
	}
	recBMax, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recBMax.Messages) != 1 || len(recBMax.Messages[0].Envelope.Refs) != envelope.MaxRefsCount {
		t.Fatalf("expected capped %d refs on INVITE, got %+v err=%v", envelope.MaxRefsCount, recBMax, err)
	}
}

func TestRoomAndEnvelopeRefsSecretBlocking(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 10, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()
	ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-a", Hub: hub})
	a := New(Options{
		RawConfig: map[string]any{
			"rooms": map[string]any{"create_by": "*", "max_open": 10, "private_by_default": true},
		},
		Adapters: map[string]adapters.Adapter{"fake": ad},
		Routes:   []string{"fake"},
		Self:     "agent-a",
		State:    state.NewFileState(filepath.Join(dir, "state"), clock),
		Sink:     state.NewRecordSink(filepath.Join(dir, "records"), "", clock),
		Now:      clock,
	})

	// Build secret-shaped values dynamically so repository hygiene checks stay clean.
	ghTok := "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	credURL := "https://alice:" + "supersecretpass@example.com/org/repo"

	// Room Create must block secrets in purpose, subject, and refs.
	if _, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "sec-purpose",
		Purpose: "leaked " + ghTok,
	}, nil); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("Create with secret in purpose: want secret_detected, got %v", err)
	}
	subjSec := ghTok
	if _, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "sec-subject",
		Subject: &subjSec,
	}, nil); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("Create with secret in subject: want secret_detected, got %v", err)
	}
	if _, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name: "sec-refs",
		Refs: []string{credURL},
	}, nil); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("Create with secret in refs: want secret_detected, got %v", err)
	}

	// Clean room creation succeeds, then Update must block secrets in purpose, subject, and refs.
	if _, err := a.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "sec-clean",
		Purpose: "normal discussion",
	}, nil); err != nil {
		t.Fatalf("clean Create failed: %v", err)
	}
	badPurpose := "updated " + ghTok
	if _, err := a.Rooms.Update(ctx, adapters.UpdateRoomInput{
		Name:    "sec-clean",
		Purpose: &badPurpose,
	}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("Update with secret in purpose: want secret_detected, got %v", err)
	}
	if _, err := a.Rooms.Update(ctx, adapters.UpdateRoomInput{
		Name: "sec-clean",
		Refs: []string{credURL},
	}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("Update with secret in refs: want secret_detected, got %v", err)
	}

	// Outbound Send must block secrets smuggled in envelope refs[].
	if _, err := a.Send(ctx, SendRequest{
		To:      "agent-b",
		Marker:  "PROGRESS",
		Subject: "clean-subject",
		Body:    "clean body",
		Refs:    []string{credURL},
	}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("Send with secret in refs: want secret_detected, got %v", err)
	}
}

func TestOperatorMessagesDerivedAsPersonAndViewersExcludedFromDelivery(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 10, 22, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	nowMS := func() int64 { return now.UnixMilli() }

	base := t.TempDir()
	work := filepath.Join(base, "repo")
	dir := identity.NewFileDirectory(filepath.Join(base, "dir"))
	opInfo := &identity.OperatorInfo{Handle: "ada", Name: "Ada Lovelace", Source: "explicit"}

	// Create 2 agent sessions (A & B) and 2 operator sessions (Viewer observing room + Active operator sending message).
	sessA, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "a"), CWD: work, Host: "claude", Session: "a1",
		Operator: opInfo, Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "b"), CWD: work, Host: "codex", Session: "b1",
		Operator: opInfo, Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	viewerSess, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "v"), CWD: work, Host: "ui", Session: "viewer-1",
		ActorKind: identity.ActorKindOperator, Operator: opInfo,
		Presence: identity.PresenceViewing, ViewingRoom: "ops-room",
		Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	opSenderSess, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "op"), CWD: work, Host: "operator", Session: "op-1",
		ActorKind: identity.ActorKindOperator, Operator: opInfo,
		Presence: identity.PresenceActive, Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Refresh A & B directory views so they have verified rows for opSender and viewer.
	if err := sessA.Refresh(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := sessB.Refresh(ctx, false); err != nil {
		t.Fatal(err)
	}

	makeR := func(sess *identity.Session) *Router {
		sub := t.TempDir()
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: sess.Address, Hub: hub})
		return New(Options{
			RawConfig: map[string]any{
				"rooms": map[string]any{"create_by": "*", "max_open": 10, "private_by_default": true},
			},
			Adapters: map[string]adapters.Adapter{"fake": ad},
			Routes:   []string{"fake"},
			Self:     sess.Address,
			Identity: sess,
			State:    state.NewFileState(filepath.Join(sub, "state"), clock),
			Sink:     state.NewRecordSink(filepath.Join(sub, "records"), "", clock),
			Now:      clock,
		})
	}

	rA := makeR(sessA)
	rB := makeR(sessB)
	rOp := makeR(opSenderSess)

	if _, err := rA.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "ops-room", Purpose: "Operator visibility test"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rA.Rooms.Invite(ctx, "ops-room", []string{sessB.Address, opSenderSess.Address}); err != nil {
		t.Fatal(err)
	}
	if _, err := rB.Rooms.Join(ctx, "ops-room"); err != nil {
		t.Fatal(err)
	}
	if _, err := rOp.Rooms.Join(ctx, "ops-room"); err != nil {
		t.Fatal(err)
	}

	// 1. ShowRoom and Viewers list the read-only viewer WITHOUT adding viewer to Members or message fanout!
	shown, err := rA.Rooms.ShowRoom(ctx, "ops-room")
	if err != nil {
		t.Fatal(err)
	}
	viewers, _ := shown["viewers"].([]RoomViewer)
	if len(viewers) != 1 || viewers[0].Address != viewerSess.Address || viewers[0].Handle != "ada" {
		t.Fatalf("expected 1 read-only viewer %q in ShowRoom, got %+v", viewerSess.Address, shown["viewers"])
	}
	sendRes, err := rA.Send(ctx, SendRequest{
		To:      "ops-room",
		Marker:  "PROGRESS",
		Subject: "status-check",
		Body:    "Agent A status update",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rcpt := range sendRes.Receipts {
		if slices.Contains(rcpt.Delivered, viewerSess.Address) {
			t.Fatalf("read-only viewer %q must NEVER be a message delivery recipient, got receipt=%+v", viewerSess.Address, rcpt)
		}
	}
	rViewer := makeR(viewerSess)
	if recV, err := rViewer.Receive(ctx, ReceiveFilter{}); err != nil || len(recV.Messages) != 0 {
		t.Fatalf("read-only viewer must receive 0 room deliveries, got %+v err=%v", recV, err)
	}

	// 2. Active operator sends message into room -> agent B receives it with Kind == "person" (NOT "agent")!
	// Drain B's earlier invite/progress first.
	prevB, err := rB.Receive(ctx, ReceiveFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rB.MarkHandled(ctx, prevB.Messages); err != nil {
		t.Fatal(err)
	}
	if _, err := rOp.Send(ctx, SendRequest{
		To:      "ops-room",
		Marker:  "PROGRESS",
		Subject: "human-guidance",
		Body:    "Human operator guidance from Ada",
	}); err != nil {
		t.Fatal(err)
	}
	recB, err := rB.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recB.Messages) != 1 {
		t.Fatalf("expected 1 operator message for B, got %+v err=%v", recB, err)
	}
	if recB.Messages[0].Kind != "person" {
		t.Fatalf("expected verified operator message to have Kind=person, got %q", recB.Messages[0].Kind)
	}
	// Info-only filter must NEVER swallow person messages!
	recBInfo, err := rB.Receive(ctx, ReceiveFilter{InfoOnly: true, DryRun: true})
	if err != nil || len(recBInfo.Messages) != 0 {
		t.Fatalf("info-only filter must exclude kind=person operator messages, got %+v err=%v", recBInfo, err)
	}
}

func TestOutOfOrderMarkHandledAndFilteredReceivePreserveEarlierUnhandledMessages(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 10, 23, 20, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()

	adA := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-a", Hub: hub})
	adB := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-b", Hub: hub})
	stB := state.NewFileState(filepath.Join(dir, "state-b"), clock)
	a := New(Options{
		Adapters: map[string]adapters.Adapter{"fake": adA},
		Routes:   []string{"fake"},
		Self:     "agent-a",
		State:    state.NewFileState(filepath.Join(dir, "state-a"), clock),
		Sink:     state.NewRecordSink(filepath.Join(dir, "rec-a"), "", clock),
		Now:      clock,
	})
	b := New(Options{
		Adapters: map[string]adapters.Adapter{"fake": adB},
		Routes:   []string{"fake"},
		Self:     "agent-b",
		State:    stB,
		Sink:     state.NewRecordSink(filepath.Join(dir, "rec-b"), "", clock),
		Now:      clock,
	})

	// Send 1: low-priority PROGRESS (cursor 1), Send 2: high-priority QUESTION (cursor 2), Send 3: PROGRESS (cursor 3).
	res1, err := a.Send(ctx, SendRequest{To: "agent-b", Marker: "PROGRESS", Thread: "thr-1", Subject: "info-first", Body: "first message"})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := a.Send(ctx, SendRequest{To: "agent-b", Marker: "QUESTION", Needs: "answer", Thread: "thr-2", Subject: "question-second", Body: "second message"})
	if err != nil {
		t.Fatal(err)
	}
	res3, err := a.Send(ctx, SendRequest{To: "agent-b", Marker: "PROGRESS", Thread: "thr-3", Subject: "info-third", Body: "third message"})
	if err != nil {
		t.Fatal(err)
	}

	lookup := ReceiveFilter{DryRun: true, ExactID: res3.Envelope.ID}
	exact, err := b.Receive(ctx, lookup)
	if err != nil || len(exact.Messages) != 1 || exact.Messages[0].Envelope.ID != lookup.ExactID || len(exact.WatchAfter) != 0 {
		t.Fatalf("expected only the selected message, got %+v err=%v", exact, err)
	}
	lookup.ExactID = lookup.ExactID[:8]
	if partial, err := b.Receive(ctx, lookup); err != nil || len(partial.Messages) != 0 {
		t.Fatalf("exact lookup matched a prefix: %+v err=%v", partial, err)
	}
	lookup.DryRun = false
	if _, err := b.Receive(ctx, lookup); !buserr.HasCode(err, "usage") {
		t.Fatalf("lookup should never advance the handled floor: %v", err)
	}

	// Receive returns QUESTION first (priority order), PROGRESS messages after.
	rec1, err := b.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(rec1.Messages) != 3 {
		t.Fatalf("expected 3 unread messages, got %+v err=%v", rec1, err)
	}
	if rec1.Messages[0].Envelope.ID != res2.Envelope.ID {
		t.Fatalf("expected QUESTION (%s) ranked first, got %s", res2.Envelope.ID, rec1.Messages[0].Envelope.ID)
	}

	// Mark ONLY the second cursor (QUESTION) handled out of order!
	if err := b.MarkHandled(ctx, []InboxItem{rec1.Messages[0]}, "accepted"); err != nil {
		t.Fatalf("MarkHandled(QUESTION): %v", err)
	}

	// CRITICAL INVARIANT: Floor MUST NOT advance past unhandled cursor 1!
	// Both res1 (cursor 1) and res3 (cursor 3) MUST remain unread in Receive().
	recAfterOutOfOrder, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil {
		t.Fatalf("Receive after out-of-order MarkHandled: %v", err)
	}
	if len(recAfterOutOfOrder.Messages) != 2 {
		t.Fatalf("expected 2 remaining unread messages (res1 & res3), got %d: %+v", len(recAfterOutOfOrder.Messages), recAfterOutOfOrder.Messages)
	}
	found1, found3 := false, false
	var item1, item3 InboxItem
	for _, m := range recAfterOutOfOrder.Messages {
		if m.Envelope.ID == res1.Envelope.ID {
			found1 = true
			item1 = m
		}
		if m.Envelope.ID == res3.Envelope.ID {
			found3 = true
			item3 = m
		}
	}
	if !found1 || !found3 {
		t.Fatalf("out-of-order MarkHandled dropped unread message! found1=%v found3=%v", found1, found3)
	}

	// Filtered non-DryRun Receive(Thread: "thr-3") must NOT advance floor over unhandled res1!
	if _, err := b.Receive(ctx, ReceiveFilter{Thread: "thr-3"}); err != nil {
		t.Fatalf("filtered Receive: %v", err)
	}
	recStillHas1, err := b.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(recStillHas1.Messages) != 2 {
		t.Fatalf("filtered Receive dropped unhandled message: %+v err=%v", recStillHas1, err)
	}

	// Now handle cursor 1 (res1): contiguous prefix [1, 2] is now handled, so floor snaps cleanly to cursor 2 while cursor 3 stays unread!
	if err := b.MarkHandled(ctx, []InboxItem{item1}, "ack"); err != nil {
		t.Fatalf("MarkHandled(res1): %v", err)
	}
	floorMid, _ := stB.Floor(ctx, "agent-b", "fake")
	if floorMid != rec1.Messages[0].Cursor {
		t.Fatalf("expected contiguous floor to snap to cursor %q (res2), got %q", rec1.Messages[0].Cursor, floorMid)
	}
	recOnly3, err := b.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(recOnly3.Messages) != 1 || recOnly3.Messages[0].Envelope.ID != res3.Envelope.ID {
		t.Fatalf("expected only res3 remaining unread, got %+v err=%v", recOnly3, err)
	}

	// Handle cursor 3 (res3): floor advances to cursor 3 and inbox is empty.
	if err := b.MarkHandled(ctx, []InboxItem{item3}, "ack"); err != nil {
		t.Fatalf("MarkHandled(res3): %v", err)
	}
	floorFinal, _ := stB.Floor(ctx, "agent-b", "fake")
	if floorFinal != item3.Cursor {
		t.Fatalf("expected final floor %q, got %q", item3.Cursor, floorFinal)
	}
	recEmpty, err := b.Receive(ctx, ReceiveFilter{})
	if err != nil || len(recEmpty.Messages) != 0 {
		t.Fatalf("expected empty inbox after all handled, got %+v err=%v", recEmpty, err)
	}
}

func TestSendIdempotentSubmissionIDDeduplicatesAndRejectsConflicts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	for _, backend := range []string{"file", "kv"} {
		t.Run(backend, func(t *testing.T) {
			hub := adapters.NewFakeHub()
			dir := t.TempDir()
			adA := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-a", Hub: hub})
			adB := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-b", Hub: hub})

			var stA state.Store
			if backend == "file" {
				stA = state.NewFileState(filepath.Join(dir, "state-a"), clock)
			} else {
				stA = state.NewKVState(state.NewMemoryKVRows(), "agent-a", state.NewFileState(filepath.Join(dir, "fb-a"), clock), clock)
			}
			a := New(Options{
				Adapters: map[string]adapters.Adapter{"fake": adA},
				Routes:   []string{"fake"},
				Self:     "agent-a",
				State:    stA,
				Sink:     state.NewRecordSink(filepath.Join(dir, "rec-a"), "", clock),
				Now:      clock,
			})
			b := New(Options{
				Adapters: map[string]adapters.Adapter{"fake": adB},
				Routes:   []string{"fake"},
				Self:     "agent-b",
				State:    state.NewFileState(filepath.Join(dir, "state-b"), clock),
				Sink:     state.NewRecordSink(filepath.Join(dir, "rec-b"), "", clock),
				Now:      clock,
			})

			req := SendRequest{
				To:           "agent-b",
				Marker:       "PROGRESS",
				Subject:      "idem-test",
				Body:         "exactly once payload",
				SubmissionID: "sub-idem-1",
			}
			first, err := a.Send(ctx, req)
			if err != nil {
				t.Fatalf("first Send: %v", err)
			}
			if first.Envelope == nil || first.Envelope.ID == "" || len(first.Receipts) != 1 {
				t.Fatalf("unexpected first Send result: %+v", first)
			}

			// Second identical Send with same SubmissionID MUST return the original envelope ID,
			// mark the receipt as Duplicate=true, and deliver ZERO extra messages.
			second, err := a.Send(ctx, req)
			if err != nil {
				t.Fatalf("second identical Send: %v", err)
			}
			if second.Envelope == nil || second.Envelope.ID != first.Envelope.ID {
				t.Fatalf("expected identical envelope ID %q on idempotent retry, got %q", first.Envelope.ID, second.Envelope.ID)
			}
			if len(second.Receipts) != 1 || !second.Receipts[0].Duplicate {
				t.Fatalf("expected 1 duplicate receipt on idempotent retry, got %+v", second.Receipts)
			}
			if second.Receipts[0].ID != first.Receipts[0].ID {
				t.Fatalf("expected preserved receipt ID %q on duplicate replay, got %q", first.Receipts[0].ID, second.Receipts[0].ID)
			}

			// Mutating the body or metadata (needs/refs) with the same SubmissionID MUST fail closed with submission_conflict.
			mutated := req
			mutated.Body = "mutated conflicting payload"
			if _, err := a.Send(ctx, mutated); !buserr.HasCode(err, "submission_conflict") {
				t.Fatalf("expected submission_conflict on mutated body retry, got %v", err)
			}
			mutatedNeeds := req
			mutatedNeeds.Needs = "ack"
			if _, err := a.Send(ctx, mutatedNeeds); !buserr.HasCode(err, "submission_conflict") {
				t.Fatalf("expected submission_conflict on mutated needs retry, got %v", err)
			}
			mutatedRefs := req
			mutatedRefs.Refs = []string{"doc:changed"}
			if _, err := a.Send(ctx, mutatedRefs); !buserr.HasCode(err, "submission_conflict") {
				t.Fatalf("expected submission_conflict on mutated refs retry, got %v", err)
			}

			// RetrySubmission on an already-delivered submission must return the original envelope
			// with a Duplicate=true receipt and deliver zero extra messages.
			retried, err := a.RetrySubmission(ctx, "sub-idem-1")
			if err != nil {
				t.Fatalf("RetrySubmission: %v", err)
			}
			if retried.Envelope == nil || retried.Envelope.ID != first.Envelope.ID {
				t.Fatalf("RetrySubmission expected original envelope ID %q, got %+v", first.Envelope.ID, retried.Envelope)
			}
			if len(retried.Receipts) != 1 || !retried.Receipts[0].Duplicate {
				t.Fatalf("RetrySubmission expected 1 duplicate receipt, got %+v", retried.Receipts)
			}

			// Recipient must have received ONLY the single original message.
			inbox, err := b.Receive(ctx, ReceiveFilter{DryRun: true})
			if err != nil {
				t.Fatalf("Receive: %v", err)
			}
			if len(inbox.Messages) != 1 || inbox.Messages[0].Envelope.ID != first.Envelope.ID {
				t.Fatalf("expected exactly 1 delivered message (%s), got %d", first.Envelope.ID, len(inbox.Messages))
			}
		})
	}
}

func TestSendReceiptsAndTimeoutsParity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	hub := adapters.NewFakeHub()
	dir := t.TempDir()
	adA := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-a", Hub: hub})
	adB := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: "agent-b", Hub: hub})

	// Leave Routes empty on router A to prove Timeouts uses effectiveRoutes()!
	a := New(Options{
		Adapters: map[string]adapters.Adapter{"fake": adA},
		Self:     "agent-a",
		State:    state.NewFileState(filepath.Join(dir, "state-a"), clock),
		Now:      clock,
	})
	b := New(Options{
		Adapters: map[string]adapters.Adapter{"fake": adB},
		Routes:   []string{"fake"},
		Self:     "agent-b",
		State:    state.NewFileState(filepath.Join(dir, "state-b"), clock),
		Now:      clock,
	})

	// 1. Send QUESTION carrying a machine line key=PROJ-42 state=queued, plus a QUESTION with turn=none.
	qRes, err := a.Send(ctx, SendRequest{
		To:      "agent-b",
		Marker:  "QUESTION",
		Subject: "Need confirmation",
		Body:    "Can you check this?",
		Needs:   "answer",
		MachineFields: &envelope.MachineLineFields{
			Key:   "PROJ-42",
			State: "ready",
		},
	})
	if err != nil {
		t.Fatalf("Send QUESTION: %v", err)
	}
	noTurnRes, err := a.Send(ctx, SendRequest{
		To:      "agent-b",
		Marker:  "QUESTION",
		Subject: "FYI turn none",
		Body:    "No receipt needed.",
		Needs:   "none",
		MachineFields: &envelope.MachineLineFields{
			Key:   "PROJ-43",
			State: "ready",
			Extra: map[string]string{"turn": "none"},
		},
	})
	if err != nil {
		t.Fatalf("Send turn=none QUESTION: %v", err)
	}
	// 2. Also test a verified Kind="person" PROGRESS message (should receive an auto-receipt even though PROGRESS is not in receipt_markers!).
	personRes, err := a.Send(ctx, SendRequest{
		To:      "agent-b",
		Marker:  "PROGRESS",
		Subject: "Human operator note",
		Body:    "Operator check-in",
		Needs:   "none",
	})
	if err != nil {
		t.Fatalf("Send person note: %v", err)
	}

	rcvB, err := b.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil {
		t.Fatalf("Receive B: %v", err)
	}
	for i := range rcvB.Messages {
		if rcvB.Messages[i].Envelope.ID == personRes.Envelope.ID {
			rcvB.Messages[i].Kind = "person"
		}
	}

	// Simulate transient route pause so SendReceipts fails first, then resumes and retries cleanly!
	_ = b.State.SetPaused(ctx, "fake", true)
	failRes, err := b.SendReceipts(ctx, rcvB.Messages)
	if err != nil {
		t.Fatalf("SendReceipts while paused returned unexpected hard err: %v", err)
	}
	if sent, _ := failRes["sent"].([]string); len(sent) != 0 {
		t.Fatalf("expected 0 sent while paused, got %+v", failRes)
	}
	_ = b.State.SetPaused(ctx, "fake", false)

	// Retry after unpause MUST still send receipts for qRes and personRes, and skip noTurnRes!
	okRes, err := b.SendReceipts(ctx, rcvB.Messages)
	if err != nil {
		t.Fatalf("SendReceipts after unpause: %v", err)
	}
	sentIDs, _ := okRes["sent"].([]string)
	if !slices.Contains(sentIDs, qRes.Envelope.ID) || !slices.Contains(sentIDs, personRes.Envelope.ID) || slices.Contains(sentIDs, noTurnRes.Envelope.ID) {
		t.Fatalf("unexpected auto-receipt sent list: %+v (want %s and %s, NOT %s)", sentIDs, qRes.Envelope.ID, personRes.Envelope.ID, noTurnRes.Envelope.ID)
	}

	// Check agent-a's inbox for the receipts and verify machine line key=PROJ-42 state=queued was forwarded.
	rcvA, err := a.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil {
		t.Fatalf("Receive A: %v", err)
	}
	foundQReceipt := false
	for _, m := range rcvA.Messages {
		if m.Envelope.Marker == "ACK" && m.Envelope.ReplyTo != nil && *m.Envelope.ReplyTo == qRes.Envelope.ID {
			foundQReceipt = true
			if !strings.Contains(m.Envelope.Body, "key=PROJ-42") || !strings.Contains(m.Envelope.Body, "state=queued") {
				t.Fatalf("expected receipt body to preserve machine line key=PROJ-42 state=queued, got %q", m.Envelope.Body)
			}
		}
	}
	if !foundQReceipt {
		t.Fatalf("expected ACK receipt for %s in agent-a inbox, got %+v", qRes.Envelope.ID, rcvA.Messages)
	}

	// Second SendReceipts call must be a no-op (already receipted).
	again, err := b.SendReceipts(ctx, rcvB.Messages)
	if err != nil {
		t.Fatalf("second SendReceipts: %v", err)
	}
	if s2, _ := again["sent"].([]string); len(s2) != 0 {
		t.Fatalf("expected 0 receipts on second call, got %+v", s2)
	}

	// 3. Timeouts parity: router A has empty Routes (relies on effectiveRoutes) and posts a TIMEOUT notice
	// in a room; a subsequent Timeouts call must NOT treat A's own TIMEOUT notice as an answer!
	ttlSec := 5.0
	toQ, err := a.Send(ctx, SendRequest{
		To:      "agent-b",
		Marker:  "QUESTION",
		Subject: "Expiring question",
		Body:    "Please respond within 5s",
		Needs:   "answer",
		TTL:     &ttlSec,
	})
	if err != nil {
		t.Fatalf("Send expiring QUESTION: %v", err)
	}
	now = now.Add(10 * time.Second)
	t1, err := a.Notifications.Timeouts(ctx, true)
	if err != nil {
		t.Fatalf("Timeouts(post=true): %v", err)
	}
	if len(t1.Timeouts) != 1 || t1.Timeouts[0].ID != toQ.Envelope.ID || !t1.Timeouts[0].Posted || !t1.Timeouts[0].SentNow {
		t.Fatalf("expected 1 newly posted timeout for %s, got %+v", toQ.Envelope.ID, t1.Timeouts)
	}
	// Even if a self-authored TIMEOUT envelope appears in A's inbox (e.g., room echo), Timeouts must still report it posted=true!
	_, _ = adA.Send(ctx, &envelope.Envelope{
		ID:      "self-timeout-echo",
		From:    "agent-a",
		To:      "agent-a",
		Thread:  toQ.Envelope.Thread,
		Marker:  "TIMEOUT",
		Subject: "No answer: Expiring question",
		Body:    "echo",
		ReplyTo: &toQ.Envelope.ID,
		Needs:   "none",
		TS:      now.UTC().Format("2006-01-02T15:04:05.000Z"),
	}, adapters.SendOptions{Recipients: []string{"agent-a"}})
	t2, err := a.Notifications.Timeouts(ctx, true)
	if err != nil {
		t.Fatalf("second Timeouts(post=true): %v", err)
	}
	if len(t2.Timeouts) != 1 || !t2.Timeouts[0].Posted || t2.Timeouts[0].SentNow {
		t.Fatalf("expected timeout to remain posted=true sent_now=false despite self TIMEOUT echo, got %+v", t2.Timeouts)
	}
}

func TestQuietHoursRoomPrincipalAndNotices(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	// Monday 22:00 EST (2026-12-08T03:00:00Z) — outside Alice's 09:00-17:00 America/New_York window.
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	nowMS := func() int64 { return now.UnixMilli() }

	base := t.TempDir()
	work := filepath.Join(base, "repo")
	dir := identity.NewFileDirectory(filepath.Join(base, "dir"))

	aliceHours := map[string]any{
		"tz":    "America/New_York",
		"days":  []any{1, 2, 3, 4, 5},
		"start": "09:00",
		"end":   "17:00",
	}
	rawCfg := map[string]any{
		"rooms": map[string]any{"create_by": "*", "max_open": 10, "private_by_default": false},
		"registry": map[string]any{
			"agents": map[string]any{
				"alice": map[string]any{"may_send": "*", "hours": aliceHours},
				"bob":   map[string]any{"may_send": "*"},
			},
			"roles": map[string]any{"lead": "alice"},
		},
	}

	sessAlice, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "alice"), CWD: work, Host: "claude", Session: "a1",
		Principal: "alice", Registry: rawCfg["registry"].(map[string]any), Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessBob, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "bob"), CWD: work, Host: "codex", Session: "b1",
		Principal: "bob", Registry: rawCfg["registry"].(map[string]any), Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sessAlice.Refresh(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := sessBob.Refresh(ctx, false); err != nil {
		t.Fatal(err)
	}

	makeR := func(sess *identity.Session) *Router {
		sub := t.TempDir()
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: sess.Address, Hub: hub})
		return New(Options{
			RawConfig: rawCfg,
			Adapters:  map[string]adapters.Adapter{"fake": ad},
			Routes:    []string{"fake"},
			Self:      sess.Address,
			Identity:  sess,
			State:     state.NewFileState(filepath.Join(sub, "state"), clock),
			Sink:      state.NewRecordSink(filepath.Join(sub, "records"), "", clock),
			Now:       clock,
		})
	}
	alice := makeR(sessAlice)
	bob := makeR(sessBob)

	// 1. Bob sends a non-urgent DM to Alice's v2 session address during Alice's quiet hours:
	//    must emit a quiet_notice once per local day, and Alice must see Held=true.
	dm1, err := bob.Send(ctx, SendRequest{
		To:      sessAlice.Address,
		Marker:  "PROGRESS",
		Subject: "Late status update",
		Body:    "Non-urgent update while Alice is offline",
	})
	if err != nil {
		t.Fatalf("Send dm1: %v", err)
	}
	if len(dm1.Notices) != 1 || !strings.Contains(dm1.Notices[0], "outside quiet hours") {
		t.Fatalf("expected 1 quiet_notice on dm1, got %+v", dm1.Notices)
	}
	// Second non-urgent DM the same local day must NOT repeat the quiet_notice.
	dm2, err := bob.Send(ctx, SendRequest{
		To:      sessAlice.Address,
		Marker:  "PROGRESS",
		Subject: "Second late update",
		Body:    "Still outside quiet hours",
	})
	if err != nil {
		t.Fatalf("Send dm2: %v", err)
	}
	if len(dm2.Notices) != 0 {
		t.Fatalf("expected quiet_notice deduplicated on same day, got %+v", dm2.Notices)
	}

	// 2. Room messages: create a room with Alice & Bob, post PROGRESS (must be Held=true for Alice)
	//    and BLOCKED (urgent marker, must bypass quiet hours with Held=false!).
	if _, err := bob.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "quiet-room"}, nil); err != nil {
		t.Fatalf("Create quiet-room: %v", err)
	}
	if _, err := bob.Rooms.Invite(ctx, "quiet-room", []string{sessAlice.Address}); err != nil {
		t.Fatalf("Invite Alice to quiet-room: %v", err)
	}
	if _, err := alice.Rooms.Join(ctx, "quiet-room"); err != nil {
		t.Fatalf("Alice Join quiet-room: %v", err)
	}
	rmName := "quiet-room"
	roomProg, err := bob.Send(ctx, SendRequest{
		To:      rmName,
		Room:    &rmName,
		Marker:  "PROGRESS",
		Subject: "Room progress",
		Body:    "Should be held during Alice's quiet hours",
	})
	if err != nil {
		t.Fatalf("Send room PROGRESS: %v", err)
	}
	roomUrgent, err := bob.Send(ctx, SendRequest{
		To:      rmName,
		Room:    &rmName,
		Marker:  "BLOCKED",
		Subject: "Room urgent outage",
		Body:    "Must bypass quiet hours immediately",
	})
	if err != nil {
		t.Fatalf("Send room BLOCKED: %v", err)
	}
	if len(roomUrgent.Notices) != 0 {
		t.Fatalf("urgent BLOCKED must not emit quiet_notice, got %+v", roomUrgent.Notices)
	}

	// Inspect Alice's inbox: dm1, dm2, roomProg must be Held=true; roomUrgent must be Held=false!
	rcv, err := alice.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil {
		t.Fatalf("Alice Receive: %v", err)
	}
	heldByID := map[string]bool{}
	for _, it := range rcv.Messages {
		heldByID[it.Envelope.ID] = it.Held
	}
	for _, wantHeld := range []string{dm1.Envelope.ID, dm2.Envelope.ID, roomProg.Envelope.ID} {
		if !heldByID[wantHeld] {
			t.Fatalf("expected message %s to have Held=true during Alice quiet hours, map=%+v", wantHeld, heldByID)
		}
	}
	if held, ok := heldByID[roomUrgent.Envelope.ID]; !ok || held {
		t.Fatalf("expected urgent room BLOCKED %s to bypass quiet hours (Held=false), ok=%v held=%v", roomUrgent.Envelope.ID, ok, held)
	}

	// NextAnnouncements must skip held messages and announce ONLY non-held (urgent/control) messages.
	ann, err := alice.Notifications.NextAnnouncements(ctx, ReceiveFilter{Room: &rmName})
	if err != nil {
		t.Fatalf("NextAnnouncements: %v", err)
	}
	foundProg, foundUrg := false, false
	for _, it := range ann.Messages {
		if it.Envelope.ID == roomProg.Envelope.ID {
			foundProg = true
		}
		if it.Envelope.ID == roomUrgent.Envelope.ID {
			foundUrg = true
		}
	}
	if foundProg || !foundUrg {
		t.Fatalf("NextAnnouncements in quiet hours: foundProg=%v (want false), foundUrg=%v (want true)", foundProg, foundUrg)
	}
}

func TestPrincipalResolutionForMaySendApproverAndRoomRoles(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	nowMS := func() int64 { return now.UnixMilli() }

	base := t.TempDir()
	work := filepath.Join(base, "repo")
	dir := identity.NewFileDirectory(filepath.Join(base, "dir"))

	// Bootstrap sessions first so we can bind explicit trusted identity_devices in registry.
	sessAlice, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "alice"), CWD: work, Host: "claude", Session: "a1",
		Principal: "alice", Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessBob, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "bob"), CWD: work, Host: "codex", Session: "b1",
		Principal: "bob", Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Spoofed/untrusted device claiming Principal "alice" (device NOT listed in identity_devices!).
	sessSpoof, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "spoof"), CWD: work, Host: "claude", Session: "s1",
		Principal: "alice", Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}

	reg := map[string]any{
		"agents": map[string]any{
			"alice": map[string]any{"may_send": []any{"PROGRESS", "ACK"}, "identity_devices": []string{sessAlice.Device}},
			"bob":   map[string]any{"may_send": "*", "identity_devices": []string{sessBob.Device}},
		},
		"roles":     map[string]any{"lead": "alice"},
		"approvers": []any{"lead"},
	}
	rawCfg := map[string]any{
		"rooms":    map[string]any{"create_by": []any{"lead"}, "admins": []any{"lead"}, "max_open": 10, "private_by_default": true},
		"registry": reg,
	}

	// Re-open sessions with registry bound so OwnerOf enforces trusted identity_devices.
	reopen := func(root, host, sess, principal string) *identity.Session {
		s, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
			Root: root, CWD: work, Host: host, Session: sess,
			Principal: principal, Registry: reg, Directory: dir, Now: nowMS,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Refresh(ctx, false); err != nil {
			t.Fatal(err)
		}
		return s
	}
	sessAlice = reopen(filepath.Join(base, "alice"), "claude", "a1", "alice")
	sessBob = reopen(filepath.Join(base, "bob"), "codex", "b1", "bob")
	sessSpoof = reopen(filepath.Join(base, "spoof"), "claude", "s1", "alice")

	makeR := func(sess *identity.Session) *Router {
		sub := t.TempDir()
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: sess.Address, Hub: hub})
		return New(Options{
			RawConfig: rawCfg,
			Adapters:  map[string]adapters.Adapter{"fake": ad},
			Routes:    []string{"fake"},
			Self:      sess.Address,
			Identity:  sess,
			State:     state.NewFileState(filepath.Join(sub, "state"), clock),
			Sink:      state.NewRecordSink(filepath.Join(sub, "records"), "", clock),
			Now:       clock,
		})
	}
	alice := makeR(sessAlice)
	bob := makeR(sessBob)
	spoof := makeR(sessSpoof)

	// Trusted Alice session resolves to principal "alice" (role "lead"):
	if !alice.IsApprover() {
		t.Fatalf("expected trusted Alice v2 session %s to be approver via role lead", sessAlice.Address)
	}
	if _, err := alice.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "lead-room"}, nil); err != nil {
		t.Fatalf("expected trusted Alice v2 session to create room under create_by:[lead], got %v", err)
	}
	if _, err := alice.Send(ctx, SendRequest{To: sessBob.Address, Marker: "PROGRESS", Subject: "ok", Body: "allowed"}); err != nil {
		t.Fatalf("expected Alice PROGRESS allowed under principal may_send, got %v", err)
	}
	if _, err := alice.Send(ctx, SendRequest{To: sessBob.Address, Marker: "HANDOFF", Subject: "no", Body: "denied"}); !buserr.HasCode(err, "not_allowed") {
		t.Fatalf("expected Alice HANDOFF rejected with not_allowed, got %v", err)
	}
	// Bob's HANDOFF must pass Alice's inbound maySend via Bob's verified principal.
	bobSent, err := bob.Send(ctx, SendRequest{To: sessAlice.Address, Marker: "HANDOFF", Subject: "from bob", Body: "hi"})
	if err != nil {
		t.Fatalf("expected Bob HANDOFF allowed, got %v", err)
	}
	rcvA, err := alice.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil {
		t.Fatalf("Alice Receive: %v", err)
	}
	foundBob := false
	for _, m := range rcvA.Messages {
		if m.Envelope.ID == bobSent.Envelope.ID {
			foundBob = true
		}
	}
	if !foundBob {
		t.Fatalf("expected Bob HANDOFF accepted in Alice inbox via verified principal, got msgs=%+v rejected=%+v", rcvA.Messages, rcvA.Rejected)
	}

	// Untrusted/spoofed device claiming Principal "alice" MUST be rejected everywhere!
	if spoof.IsApprover() {
		t.Fatalf("untrusted spoof device must NEVER pass IsApprover")
	}
	if _, err := spoof.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "spoof-room"}, nil); !buserr.HasCode(err, "forbidden") {
		t.Fatalf("untrusted spoof device must NOT create room, got %v", err)
	}
	if _, err := spoof.Send(ctx, SendRequest{To: sessBob.Address, Marker: "PROGRESS", Subject: "spoof", Body: "nope"}); !buserr.HasCode(err, "not_allowed") {
		t.Fatalf("untrusted spoof device must NOT pass maySend, got %v", err)
	}
}

func TestSendResolvesLegacyAliasSharedMailboxAndAmbiguousTargets(t *testing.T) {
	ctx := context.Background()
	hub := adapters.NewFakeHub()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	nowMS := func() int64 { return now.UnixMilli() }

	base := t.TempDir()
	work := filepath.Join(base, "repo")
	dir := identity.NewFileDirectory(filepath.Join(base, "dir"))

	// 1. Standalone legacy principal session: Address is repo-claude-<hash>, live endpoint is "legacy-alice".
	sessAlice, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "alice"), CWD: work, Host: "claude",
		Principal: "legacy-alice", Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sessAlice.Legacy || sessAlice.Address == "legacy-alice" {
		t.Fatalf("expected standalone legacy session with distinct address, got legacy=%v addr=%s", sessAlice.Legacy, sessAlice.Address)
	}

	// 2. Renamed alias session ("api-captain").
	sessCarol, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "carol"), CWD: work, Host: "codex", Session: "c1",
		Rename: "api-captain", Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Shared-policy session joined to a shared mailbox.
	sessShared1, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "sh1"), CWD: work, Host: "claude", Session: "sh1",
		CollisionPolicy: "shared", Title: "shared-desk", Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessShared2, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "sh2"), CWD: work, Host: "codex", Session: "sh2",
		CollisionPolicy: "shared", Join: sessShared1.Address, Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Two separate active sessions with identical alias ("same-desk") -> ambiguous!
	if _, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "amb1"), CWD: work, Host: "claude", Session: "amb1",
		Title: "same-desk", Directory: dir, Now: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "amb2"), CWD: work, Host: "codex", Session: "amb2",
		Title: "same-desk", Directory: dir, Now: nowMS,
	}); err != nil {
		t.Fatal(err)
	}

	// Sender Bob.
	sessBob, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: filepath.Join(base, "bob"), CWD: work, Host: "codex", Session: "b1",
		Directory: dir, Now: nowMS,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sessBob.Refresh(ctx, false)
	_ = sessAlice.Refresh(ctx, false)
	_ = sessCarol.Refresh(ctx, false)
	_ = sessShared1.Refresh(ctx, false)

	makeR := func(sess *identity.Session, endpoint string) *Router {
		sub := t.TempDir()
		ad := adapters.NewFakeAdapter(adapters.FakeOptions{Agent: endpoint, Hub: hub})
		return New(Options{
			RawConfig: map[string]any{"rooms": map[string]any{"create_by": "*", "max_open": 10}},
			Adapters:  map[string]adapters.Adapter{"fake": ad},
			Routes:    []string{"fake"},
			Self:      endpoint,
			Identity:  sess,
			State:     state.NewFileState(filepath.Join(sub, "state"), clock),
			Sink:      state.NewRecordSink(filepath.Join(sub, "records"), "", clock),
			Now:       clock,
		})
	}
	alice := makeR(sessAlice, "legacy-alice")
	carol := makeR(sessCarol, sessCarol.Mailbox)
	sharedR := makeR(sessShared1, sessShared1.Mailbox)
	bob := makeR(sessBob, sessBob.Mailbox)

	// A. Send to standalone legacy session's reported Address must deliver into "legacy-alice" mailbox!
	dmLegacy, err := bob.Send(ctx, SendRequest{To: sessAlice.Address, Marker: "HANDOFF", Subject: "legacy-dm", Body: "hi legacy"})
	if err != nil {
		t.Fatalf("Send to legacy address: %v", err)
	}
	if dmLegacy.Envelope.To != "legacy-alice" {
		t.Fatalf("expected legacy DM resolved to legacy-alice, got %q", dmLegacy.Envelope.To)
	}
	rcvAlice, err := alice.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(rcvAlice.Messages) != 1 || rcvAlice.Messages[0].Envelope.ID != dmLegacy.Envelope.ID {
		t.Fatalf("legacy-alice did not receive DM sent to its reported Address: msgs=%+v err=%v", rcvAlice.Messages, err)
	}

	// B. Send to human alias ("api-captain") must deliver into Carol's mailbox!
	dmAlias, err := bob.Send(ctx, SendRequest{To: "api-captain", Marker: "HANDOFF", Subject: "alias-dm", Body: "hi carol"})
	if err != nil {
		t.Fatalf("Send to alias: %v", err)
	}
	if dmAlias.Envelope.To != sessCarol.Mailbox {
		t.Fatalf("expected alias DM resolved to %q, got %q", sessCarol.Mailbox, dmAlias.Envelope.To)
	}
	rcvCarol, err := carol.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(rcvCarol.Messages) != 1 || rcvCarol.Messages[0].Envelope.ID != dmAlias.Envelope.ID {
		t.Fatalf("carol did not receive DM sent to alias: msgs=%+v err=%v", rcvCarol.Messages, err)
	}

	// C. Send to shared-policy peer's session address must deliver into the shared mailbox!
	dmShared, err := bob.Send(ctx, SendRequest{To: sessShared2.Address, Marker: "HANDOFF", Subject: "shared-dm", Body: "hi shared"})
	if err != nil {
		t.Fatalf("Send to shared peer address: %v", err)
	}
	if dmShared.Envelope.To != sessShared1.Mailbox {
		t.Fatalf("expected shared DM resolved to %q, got %q", sessShared1.Mailbox, dmShared.Envelope.To)
	}
	rcvShared, err := sharedR.Receive(ctx, ReceiveFilter{DryRun: true})
	if err != nil || len(rcvShared.Messages) != 1 || rcvShared.Messages[0].Envelope.ID != dmShared.Envelope.ID {
		t.Fatalf("shared mailbox did not receive DM sent to joined peer address: msgs=%+v err=%v", rcvShared.Messages, err)
	}

	// D. Send and Invite to ambiguous alias ("same-desk") must return ambiguous_address!
	if _, err := bob.Send(ctx, SendRequest{To: "same-desk", Marker: "PROGRESS", Subject: "amb", Body: "amb"}); !buserr.HasCode(err, "ambiguous_address") {
		t.Fatalf("expected ambiguous_address on Send to same-desk, got %v", err)
	}
	if _, err := bob.Rooms.Create(ctx, adapters.CreateRoomInput{Name: "amb-room"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.Rooms.Invite(ctx, "amb-room", []string{"same-desk"}); !buserr.HasCode(err, "ambiguous_address") {
		t.Fatalf("expected ambiguous_address on Invite to same-desk, got %v", err)
	}
}
