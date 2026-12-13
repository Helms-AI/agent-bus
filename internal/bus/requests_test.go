package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/router"
)

func writeLocalBusConfig(t *testing.T, cfgPath, root, agent string) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
	_ = os.MkdirAll(root, 0o700)
	b, _ := json.Marshal(map[string]any{
		"agent":  agent,
		"root":   root,
		"routes": []string{"local"},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
	})
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOutstandingRequestsAndInboxAutoCloseReplies(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(repo, 0o755)
	writeLocalBusConfig(t, cfgPath, root, "agent-alpha")

	envFor := func(agent, session string) map[string]string {
		return map[string]string{
			"HOME":                 home,
			"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
			"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
			"AGENT_BUS_CONFIG":     cfgPath,
			"AGENT_BUS_ROOT":       root,
			"AGENT_BUS_AGENT":      agent,
			"AGENT_BUS_HOST":       "cli",
			"AGENT_BUS_SESSION_ID": session,
		}
	}
	envA := envFor("agent-alpha", "sess-a")
	envB := envFor("agent-beta", "sess-b")

	openFor := func(env map[string]string, readOnly bool) *Context {
		t.Helper()
		bc, err := Open(ctx, OpenOptions{CWD: repo, Env: env, NeedProtocol: true, ReadOnly: readOnly})
		if err != nil {
			t.Fatalf("Open(%s): %v", env["AGENT_BUS_AGENT"], err)
		}
		return bc
	}

	// Ensure both sessions exist and create a private room with both members.
	bcA := openFor(envA, false)
	bcB := openFor(envB, false)
	betaAddr := bcB.Endpoint
	priv := true
	if _, err := bcA.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "room-req",
		Purpose: "requests regression test",
		Refs:    []string{"doc:agent-bus/req-test"},
	}, &priv); err != nil {
		t.Fatalf("Create room: %v", err)
	}
	if _, err := bcA.Router.Rooms.Invite(ctx, "room-req", []string{betaAddr}); err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if _, err := bcB.Router.Rooms.Join(ctx, "room-req"); err != nil {
		t.Fatalf("Join: %v", err)
	}

	// Send 2 unanswered QUESTION (--needs answer): one direct, one room, plus 1 direct HANDOFF (--needs ack).
	qDirectRes, err := bcA.Send(ctx, SendOptions{
		To:      betaAddr,
		Marker:  "QUESTION",
		Subject: "Direct question 1",
		Body:    "First unanswered question",
		Thread:  "thr-direct",
		Needs:   "answer",
	})
	if err != nil {
		t.Fatalf("send direct question: %v", err)
	}
	qDirectID := qDirectRes["envelope"].(*envelope.Envelope).ID

	qRoomRes, err := bcA.Send(ctx, SendOptions{
		To:      "room-req",
		Room:    "room-req",
		Marker:  "QUESTION",
		Subject: "Room question 2",
		Body:    "Second unanswered room question",
		Thread:  "thr-room",
		Needs:   "answer",
	})
	if err != nil {
		t.Fatalf("send room question: %v", err)
	}
	qRoomID := qRoomRes["envelope"].(*envelope.Envelope).ID

	hAckRes, err := bcA.Send(ctx, SendOptions{
		To:      betaAddr,
		Marker:  "HANDOFF",
		Subject: "Handoff needing ack",
		Body:    "Please ack receipt",
		Thread:  "thr-ack",
		Needs:   "ack",
	})
	if err != nil {
		t.Fatalf("send handoff: %v", err)
	}
	hAckID := hAckRes["envelope"].(*envelope.Envelope).ID

	_ = bcA.Close()
	_ = bcB.Close()

	// Re-open fresh Context for alpha (loading JSON-persisted outbox from disk, NOT in-memory pointers!).
	bcA2 := openFor(envA, true)
	outRes, err := Outstanding(ctx, bcA2.Router)
	_ = bcA2.Close()
	if err != nil {
		t.Fatalf("Outstanding: %v", err)
	}
	pending, _ := outRes["pending"].([]map[string]any)
	if len(pending) != 3 {
		t.Fatalf("expected 3 pending requests from persisted outbox, got %d: %+v", len(pending), outRes)
	}
	pendingIDs := make([]string, 0, len(pending))
	for _, p := range pending {
		pendingIDs = append(pendingIDs, p["id"].(string))
		awaiting, _ := p["awaiting"].([]string)
		if !slices.Contains(awaiting, betaAddr) {
			t.Fatalf("expected awaiting to contain %s, got %+v", betaAddr, p)
		}
	}
	for _, wantID := range []string{qDirectID, qRoomID, hAckID} {
		if !slices.Contains(pendingIDs, wantID) {
			t.Fatalf("missing expected pending ID %s in %v", wantID, pendingIDs)
		}
	}

	// Beta answers qDirect and acks hAck, leaving qRoom unanswered.
	bcB2 := openFor(envB, false)
	if _, err := bcB2.Reply(ctx, ReplyOptions{ID: qDirectID, Body: "Direct answer body"}); err != nil {
		t.Fatalf("Reply to qDirect: %v", err)
	}
	if _, err := bcB2.Ack(ctx, AckOptions{IDs: []string{hAckID}}); err != nil {
		t.Fatalf("Ack hAck: %v", err)
	}
	// Beta also sends an ANSWER that asks for an ack (needs=ack) — must NOT be auto-closed by alpha's inbox read.
	if _, err := bcB2.Reply(ctx, ReplyOptions{ID: qDirectID, Body: "Follow-up answer needing ack", Needs: "ack", Keep: true}); err != nil {
		t.Fatalf("Reply with needs=ack: %v", err)
	}
	_ = bcB2.Close()

	// Outstanding on alpha should now contain ONLY qRoomID.
	bcA3 := openFor(envA, true)
	outAfter, err := Outstanding(ctx, bcA3.Router)
	if err != nil {
		t.Fatalf("Outstanding after replies: %v", err)
	}
	pendingAfter, _ := outAfter["pending"].([]map[string]any)
	if len(pendingAfter) != 1 || pendingAfter[0]["id"] != qRoomID {
		t.Fatalf("expected only %s remaining in pending, got %+v", qRoomID, pendingAfter)
	}
	_ = bcA3.Close()

	// Bug 3B: Peek must leave ANSWER/ACK replies to own sends unhandled.
	bcAPeek := openFor(envA, true)
	_, peekRows, err := bcAPeek.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil {
		t.Fatalf("Inbox peek: %v", err)
	}
	if len(peekRows) != 3 {
		t.Fatalf("expected 3 unread rows on peek (ANSWER, ACK, ANSWER needs=ack), got %d: %+v", len(peekRows), peekRows)
	}
	for _, row := range peekRows {
		if row["handled"] == true {
			t.Fatalf("peek must not mark rows handled: %+v", row)
		}
	}
	_ = bcAPeek.Close()

	// Non-peek Inbox read must auto-close the plain ANSWER & ACK replies to alpha's own sends,
	// while keeping the needs=ack reply unhandled.
	bcARead := openFor(envA, false)
	_, readRows, err := bcARead.Inbox(ctx, InboxOptions{})
	if err != nil {
		t.Fatalf("Inbox read: %v", err)
	}
	if len(readRows) != 3 {
		t.Fatalf("expected 3 rows on initial read, got %d: %+v", len(readRows), readRows)
	}
	closedCount := 0
	openNeedsAck := 0
	for _, row := range readRows {
		if row["needs"] == "ack" {
			if row["handled"] == true {
				t.Fatalf("reply with needs=ack must NOT be auto-closed: %+v", row)
			}
			openNeedsAck++
		} else {
			if row["handled"] != true || row["closed"] != true {
				t.Fatalf("plain ANSWER/ACK reply to own send must be auto-closed on inbox read: %+v", row)
			}
			closedCount++
		}
	}
	if closedCount != 2 || openNeedsAck != 1 {
		t.Fatalf("expected closedCount=2 openNeedsAck=1, got %d / %d", closedCount, openNeedsAck)
	}

	// Next unread inbox read shows only the needs=ack reply (the plain ANSWER & ACK are now handled).
	_, secondRows, err := bcARead.Inbox(ctx, InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox read: %v", err)
	}
	if len(secondRows) != 1 || secondRows[0]["needs"] != "ack" {
		t.Fatalf("expected only needs=ack row remaining unread, got %+v", secondRows)
	}

	// Threads should report unhandled=0 on thr-ack (ACK auto-closed) and unhandled=1 on thr-direct (only needs=ack open).
	threads, err := bcARead.Threads(ctx)
	if err != nil {
		t.Fatalf("Threads: %v", err)
	}
	byThread := map[string]map[string]any{}
	for _, tr := range threads {
		byThread[tr["thread"].(string)] = tr
	}
	if got := byThread["thr-ack"]["unhandled"]; got != 0 {
		t.Fatalf("expected thr-ack unhandled=0 after auto-close, got %v (%+v)", got, byThread["thr-ack"])
	}
	if got := byThread["thr-direct"]["unhandled"]; got != 1 {
		t.Fatalf("expected thr-direct unhandled=1 (only needs=ack remaining), got %v (%+v)", got, byThread["thr-direct"])
	}
	_ = bcARead.Close()
}

func TestWatchInboxAutoReceiptSendsAckAndLeavesOriginalUnhandled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sharedRoot := filepath.Join(tmp, "bus-root")
	cfgA := filepath.Join(tmp, "alpha", "config.json")
	cfgB := filepath.Join(tmp, "beta", "config.json")
	writeLocalBusConfig(t, cfgA, sharedRoot, "alpha")
	writeLocalBusConfig(t, cfgB, sharedRoot, "beta")

	openFor := func(cfg string, readOnly bool) *Context {
		t.Helper()
		bc, err := Open(ctx, OpenOptions{
			CWD:          tmp,
			Env:          map[string]string{"AGENT_BUS_CONFIG": cfg},
			ReadOnly:     readOnly,
			NeedProtocol: true,
		})
		if err != nil {
			t.Fatalf("Open(%s): %v", cfg, err)
		}
		return bc
	}

	bcA := openFor(cfgA, false)
	defer func() { _ = bcA.Close() }()
	bcB := openFor(cfgB, false)
	defer func() { _ = bcB.Close() }()

	sent, err := bcA.Send(ctx, SendOptions{
		To:      "beta",
		Marker:  "QUESTION",
		Subject: "Auto-receipt test",
		Body:    "Please send automatic receipt on watch --auto-receipt",
		Needs:   "answer",
	})
	if err != nil {
		t.Fatalf("Send QUESTION: %v", err)
	}
	qID := sent["envelope"].(*envelope.Envelope).ID

	// Watch with Claim=false must NOT send an ACK receipt.
	var seenNoClaim []router.InboxItem
	cnt, err := WatchInbox(ctx, bcB.Router, WatchOptions{
		Once:     true,
		Claim:    false,
		Deadline: time.Now().Add(2 * time.Second),
		OnBatch:  func(items []router.InboxItem) { seenNoClaim = append(seenNoClaim, items...) },
	})
	if err != nil || cnt != 1 || len(seenNoClaim) != 1 {
		t.Fatalf("WatchInbox(Claim=false): cnt=%d len=%d err=%v", cnt, len(seenNoClaim), err)
	}
	_, aInboxBefore, err := bcA.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil {
		t.Fatalf("alpha Inbox before Claim=true: %v", err)
	}
	if len(aInboxBefore) != 0 {
		t.Fatalf("expected 0 receipts when Claim=false, got %+v", aInboxBefore)
	}

	// Watch with Claim=true MUST send an ACK receipt to alpha while leaving qID unhandled in beta's inbox.
	var seenClaim []router.InboxItem
	cnt, err = WatchInbox(ctx, bcB.Router, WatchOptions{
		Once:     true,
		Claim:    true,
		Deadline: time.Now().Add(2 * time.Second),
		OnBatch:  func(items []router.InboxItem) { seenClaim = append(seenClaim, items...) },
	})
	if err != nil || cnt != 1 || len(seenClaim) != 1 {
		t.Fatalf("WatchInbox(Claim=true): cnt=%d len=%d err=%v", cnt, len(seenClaim), err)
	}

	_, aInboxAfter, err := bcA.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil {
		t.Fatalf("alpha Inbox after Claim=true: %v", err)
	}
	foundAck := false
	for _, row := range aInboxAfter {
		if row["marker"] == "ACK" && row["reply_to"] == qID && row["from"] == "beta" {
			foundAck = true
		}
	}
	if !foundAck {
		t.Fatalf("expected automatic ACK receipt for %s in alpha inbox, got %+v", qID, aInboxAfter)
	}

	_, bInboxAfter, err := bcB.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil {
		t.Fatalf("beta Inbox after Claim=true: %v", err)
	}
	if len(bInboxAfter) != 1 || bInboxAfter[0]["id"] != qID || bInboxAfter[0]["handled"] == true {
		t.Fatalf("expected original QUESTION %s to remain unhandled in beta inbox, got %+v", qID, bInboxAfter)
	}
}

func TestWatchInboxSkipsHeldQuietHoursMessagesAndWakesOnUrgent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sharedRoot := filepath.Join(tmp, "bus-root")
	cfgA := filepath.Join(tmp, "alpha", "config.json")
	cfgB := filepath.Join(tmp, "beta", "config.json")
	// Choose a 1-hour UTC window 3 hours in the future so now is always outside beta's active hours.
	now := time.Now().UTC()
	sH := (now.Hour() + 3) % 24
	eH := (now.Hour() + 4) % 24
	writeCfg := func(path, agent string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		raw := map[string]any{
			"agent":  agent,
			"root":   sharedRoot,
			"routes": []string{"local"},
			"adapters": map[string]any{
				"local": map[string]any{"type": "local"},
			},
			"registry": map[string]any{
				"agents": map[string]any{
					"alpha": map[string]any{"may_send": "*"},
					"beta": map[string]any{
						"may_send": "*",
						"hours": map[string]any{
							"tz":    "UTC",
							"start": fmt.Sprintf("%02d:00", sH),
							"end":   fmt.Sprintf("%02d:00", eH),
						},
					},
				},
			},
		}
		b, _ := json.MarshalIndent(raw, "", "  ")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(cfgA, "alpha")
	writeCfg(cfgB, "beta")

	bcA, err := Open(ctx, OpenOptions{CWD: tmp, Env: map[string]string{"AGENT_BUS_CONFIG": cfgA}, NeedProtocol: true})
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer func() { _ = bcA.Close() }()
	bcB, err := Open(ctx, OpenOptions{CWD: tmp, Env: map[string]string{"AGENT_BUS_CONFIG": cfgB}, NeedProtocol: true})
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer func() { _ = bcB.Close() }()

	// 1. Non-urgent PROGRESS sent during beta's quiet hours must NOT wake WatchInbox.
	progRes, err := bcA.Send(ctx, SendOptions{
		To:      "beta",
		Marker:  "PROGRESS",
		Subject: "Held update",
		Body:    "Wait until morning",
	})
	if err != nil {
		t.Fatalf("Send PROGRESS: %v", err)
	}
	progID := progRes["envelope"].(*envelope.Envelope).ID
	var seen1 []router.InboxItem
	cnt1, err := WatchInbox(ctx, bcB.Router, WatchOptions{
		Once:     true,
		Deadline: time.Now().Add(250 * time.Millisecond),
		Interval: 40 * time.Millisecond,
		OnBatch:  func(items []router.InboxItem) { seen1 = append(seen1, items...) },
	})
	if err != nil || cnt1 != 0 || len(seen1) != 0 {
		t.Fatalf("WatchInbox woke on held quiet-hours PROGRESS: cnt=%d seen=%+v err=%v", cnt1, seen1, err)
	}

	// 2. Urgent BLOCKED must bypass quiet hours and wake WatchInbox WITHOUT leaking the held PROGRESS message!
	urgRes, err := bcA.Send(ctx, SendOptions{
		To:      "beta",
		Marker:  "BLOCKED",
		Subject: "Urgent outage",
		Body:    "Wake immediately",
	})
	if err != nil {
		t.Fatalf("Send BLOCKED: %v", err)
	}
	urgID := urgRes["envelope"].(*envelope.Envelope).ID
	var seen2 []router.InboxItem
	cnt2, err := WatchInbox(ctx, bcB.Router, WatchOptions{
		Once:     true,
		Deadline: time.Now().Add(2 * time.Second),
		Interval: 40 * time.Millisecond,
		OnBatch:  func(items []router.InboxItem) { seen2 = append(seen2, items...) },
	})
	if err != nil || cnt2 != 1 || len(seen2) != 1 || seen2[0].Envelope.ID != urgID || seen2[0].Envelope.ID == progID {
		t.Fatalf("expected WatchInbox to return ONLY urgent BLOCKED %s (skipping held %s), got cnt=%d seen=%+v err=%v", urgID, progID, cnt2, seen2, err)
	}
}
