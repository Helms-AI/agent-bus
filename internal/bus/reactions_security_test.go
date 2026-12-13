package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/reactions"
)

func TestReactionsPrivateRoomACLArchivedAndSecretsOverNATS(t *testing.T) {
	_, natsURL := startBusPoolTestNats(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	ns := "reactacl"
	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{natsURL},
		Namespace: ns,
	}, nil)
	if err != nil {
		t.Fatalf("open authority JS: %v", err)
	}
	defer authJS.Close()

	authDir, err := identity.OpenNatsDirectory(ctx, natsutil.ClientConfig{
		Servers:   []string{natsURL},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatalf("open NATS directory: %v", err)
	}
	defer func() { _ = authDir.Close() }()

	ready := make(chan struct{})
	authCtx, cancelAuth := context.WithCancel(ctx)
	auth, err := authority.New(authJS, authority.Options{
		Client:    natsutil.ClientConfig{Servers: []string{natsURL}, Namespace: ns},
		Provision: true,
		Directory: authDir,
		OnReady:   func() { close(ready) },
	})
	if err != nil {
		t.Fatalf("authority.New: %v", err)
	}
	authDone := make(chan error, 1)
	go func() { authDone <- auth.Serve(authCtx) }()
	defer func() {
		cancelAuth()
		<-authDone
	}()
	<-ready

	tmp := t.TempDir()
	openPeer := func(name, session string, noReg bool) *Context {
		t.Helper()
		home := filepath.Join(tmp, "home-"+name)
		root := filepath.Join(home, ".local", "state", "agent-bus")
		cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
		repo := filepath.Join(tmp, "repo-"+name)
		_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
		_ = os.MkdirAll(root, 0o700)
		_ = os.MkdirAll(repo, 0o755)
		rawCfg := map[string]any{
			"agent":  name,
			"root":   root,
			"routes": []string{"nats"},
			"directory": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": ns,
				"provision": true,
			},
			"mailbox": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": ns,
				"provision": true,
			},
			"adapters": map[string]any{
				"nats": map[string]any{
					"type":      "nats",
					"servers":   []string{natsURL},
					"namespace": ns,
					"provision": true,
				},
			},
		}
		b, _ := json.Marshal(rawCfg)
		if wErr := os.WriteFile(cfgPath, b, 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		env := map[string]string{
			"HOME":                 home,
			"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
			"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
			"AGENT_BUS_CONFIG":     cfgPath,
			"AGENT_BUS_ROOT":       root,
			"AGENT_BUS_AGENT":      name,
			"AGENT_BUS_HOST":       "cli",
			"AGENT_BUS_SESSION_ID": session,
		}
		bc, oErr := Open(ctx, OpenOptions{
			CWD:          repo,
			Env:          env,
			ReadOnly:     noReg,
			NoRegister:   noReg,
			SkipIdentity: noReg,
		})
		if oErr != nil {
			t.Fatalf("Open(%s, noReg=%v): %v", name, noReg, oErr)
		}
		t.Cleanup(func() { _ = bc.Close() })
		return bc
	}

	alpha := openPeer("alpha", "sess-alpha", false)
	beta := openPeer("beta", "sess-beta", false)
	invited := openPeer("invited", "sess-invited", false)
	outsider := openPeer("outsider", "sess-outsider", false)
	outsiderNoReg := openPeer("outsider-ro", "sess-outsider-ro", true)

	// Create private room and public room.
	priv := true
	if _, err := alpha.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "secret-war-room",
		Purpose: "private debate",
	}, &priv); err != nil {
		t.Fatalf("create private room: %v", err)
	}
	if _, err := alpha.Router.Rooms.Invite(ctx, "secret-war-room", []string{beta.Endpoint, invited.Endpoint}); err != nil {
		t.Fatalf("invite beta+invited: %v", err)
	}
	if _, err := beta.Router.Rooms.Join(ctx, "secret-war-room"); err != nil {
		t.Fatalf("beta join private room: %v", err)
	}

	pub := false
	if _, err := alpha.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "town-square",
		Purpose: "public room",
	}, &pub); err != nil {
		t.Fatalf("create public room: %v", err)
	}

	// Send one message in private room, one in public room, and one DM.
	privSend, err := alpha.Send(ctx, SendOptions{
		To:      "secret-war-room",
		Room:    "secret-war-room",
		Marker:  "PROGRESS",
		Subject: "Private roadmap note",
		Body:    "Confidential discussion",
		Thread:  "secret-thread",
	})
	if err != nil {
		t.Fatalf("send private msg: %v", err)
	}
	privMsgID := privSend["envelope"].(*envelope.Envelope).ID

	pubSend, err := alpha.Send(ctx, SendOptions{
		To:      "town-square",
		Room:    "town-square",
		Marker:  "PROGRESS",
		Subject: "Public update",
		Body:    "Visible to everyone",
		Thread:  "public-thread",
	})
	if err != nil {
		t.Fatalf("send public msg: %v", err)
	}
	openMsgID := pubSend["envelope"].(*envelope.Envelope).ID

	dmSend, err := alpha.Send(ctx, SendOptions{
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "Direct ping",
		Body:    "Hello beta",
	})
	if err != nil {
		t.Fatalf("send dm msg: %v", err)
	}
	dmMsgID := dmSend["envelope"].(*envelope.Envelope).ID

	// Alpha reacts to all three.
	if _, err := alpha.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "rocket"}); err != nil {
		t.Fatalf("alpha react private msg: %v", err)
	}
	if _, err := alpha.React(ctx, ReactOptions{TargetID: openMsgID, Emoji: "thumbsup"}); err != nil {
		t.Fatalf("alpha react public msg: %v", err)
	}
	if _, err := alpha.React(ctx, ReactOptions{TargetID: dmMsgID, Emoji: "eyes"}); err != nil {
		t.Fatalf("alpha react dm msg: %v", err)
	}

	// 1. Outsider cannot inspect private room membership over NATS authority.
	if _, err := outsider.Router.Rooms.Members(ctx, "secret-war-room"); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider Members(secret-war-room) to fail with not_member, got %v", err)
	}

	// 2. Outsider unfiltered reactions list MUST NOT leak private room reactions (but still sees public room).
	outListRes, err := outsider.Reactions(ctx, ReactionsListOptions{})
	if err != nil {
		t.Fatalf("outsider unfiltered reactions failed: %v", err)
	}
	outList, _ := outListRes["reactions"].([]reactions.ReactionSummary)
	sawPublic := false
	for _, item := range outList {
		if item.Room == "secret-war-room" || item.TargetID == privMsgID {
			t.Fatalf("SECURITY LEAK: outsider unfiltered reactions exposed private room reaction: %+v", item)
		}
		if item.Room == "town-square" && item.TargetID == openMsgID {
			sawPublic = true
		}
	}
	if !sawPublic {
		t.Fatalf("expected outsider to still see public room reaction %s, got %+v", openMsgID, outList)
	}

	// 2b. Unfiltered list with Limit=1 must apply Limit AFTER visibility filtering.
	outLimitRes, err := outsider.Reactions(ctx, ReactionsListOptions{Limit: 1})
	if err != nil {
		t.Fatalf("outsider limit=1 reactions failed: %v", err)
	}
	outLimitList, _ := outLimitRes["reactions"].([]reactions.ReactionSummary)
	if len(outLimitList) != 1 || outLimitList[0].Room == "secret-war-room" {
		t.Fatalf("expected limit=1 after visibility filtering to return 1 visible item, got %+v", outLimitList)
	}

	// 3. Outsider targeted room & target_id queries on private room MUST fail with not_member.
	if _, err := outsider.Reactions(ctx, ReactionsListOptions{Room: "secret-war-room"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider Reactions(Room=secret-war-room) to fail with not_member, got %v", err)
	}
	if _, err := outsider.Reactions(ctx, ReactionsListOptions{TargetID: privMsgID}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider Reactions(TargetID=privMsgID) without --room to fail with not_member, got %v", err)
	}

	// 4. --no-register MUST NOT bypass private room ACLs on NATS!
	noRegListRes, err := outsiderNoReg.Reactions(ctx, ReactionsListOptions{})
	if err != nil {
		t.Fatalf("no-register unfiltered reactions failed: %v", err)
	}
	noRegList, _ := noRegListRes["reactions"].([]reactions.ReactionSummary)
	for _, item := range noRegList {
		if item.Room == "secret-war-room" || item.TargetID == privMsgID {
			t.Fatalf("SECURITY LEAK: --no-register bypassed private room ACL: %+v", item)
		}
	}
	if _, err := outsiderNoReg.Reactions(ctx, ReactionsListOptions{Room: "secret-war-room"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected --no-register Reactions(Room=secret-war-room) to fail closed with not_member, got %v", err)
	}
	if _, err := outsiderNoReg.Reactions(ctx, ReactionsListOptions{TargetID: privMsgID}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected --no-register Reactions(TargetID=privMsgID) to fail closed with not_member, got %v", err)
	}
	// Passive --no-register read of a DM target still works cleanly.
	if dmRes, err := outsiderNoReg.Reactions(ctx, ReactionsListOptions{TargetID: dmMsgID}); err != nil {
		t.Fatalf("expected --no-register DM Reactions to succeed, got %v", err)
	} else if sum, _ := dmRes["summary"].(*reactions.ReactionSummary); sum == nil || sum.Total != 1 {
		t.Fatalf("expected DM summary total=1, got %+v", dmRes)
	}

	// 5. Outsider and invited-but-not-joined peers MUST NOT mutate reactions on private room messages!
	if _, err := outsider.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "eyes"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider React without --room to fail with not_member, got %v", err)
	}
	if _, err := outsider.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "eyes", Room: "secret-war-room"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider React with --room to fail with not_member, got %v", err)
	}
	if _, err := outsider.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "eyes", Room: "town-square"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider React spoofing --room town-square to fail with not_member, got %v", err)
	}
	if _, err := invited.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "eyes", Room: "secret-war-room"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected invited-not-joined peer React on private room to fail with not_member, got %v", err)
	}

	// 6. Joined member beta CAN react and read private room reactions; outsider CAN react on open public room.
	if res, err := beta.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "white_check_mark"}); err != nil || res["added"] != true {
		t.Fatalf("expected joined member beta React to succeed, got res=%+v err=%v", res, err)
	}
	if res, err := outsider.React(ctx, ReactOptions{TargetID: openMsgID, Emoji: "eyes", Room: "town-square"}); err != nil || res["added"] != true {
		t.Fatalf("expected outsider React on open public room to succeed, got res=%+v err=%v", res, err)
	}

	// 7. Archived rooms reject react/unreact with room_archived, while historical reads remain accessible to members.
	if _, err := alpha.Router.Rooms.Archive(ctx, "secret-war-room"); err != nil {
		t.Fatalf("archive secret-war-room: %v", err)
	}
	if _, err := beta.React(ctx, ReactOptions{TargetID: privMsgID, Emoji: "tada"}); !buserr.HasCode(err, "room_archived") {
		t.Fatalf("expected React on archived room to fail with room_archived, got %v", err)
	}
	if _, err := beta.Unreact(ctx, ReactOptions{TargetID: privMsgID, Emoji: "white_check_mark"}); !buserr.HasCode(err, "room_archived") {
		t.Fatalf("expected Unreact on archived room to fail with room_archived, got %v", err)
	}
	if archRes, err := beta.Reactions(ctx, ReactionsListOptions{TargetID: privMsgID}); err != nil {
		t.Fatalf("expected member historical Reactions on archived room to succeed, got %v", err)
	} else if sum, _ := archRes["summary"].(*reactions.ReactionSummary); sum == nil || sum.Total != 2 {
		t.Fatalf("expected historical summary total=2, got %+v", archRes)
	}
	if _, err := outsider.Reactions(ctx, ReactionsListOptions{TargetID: privMsgID}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("expected outsider Reactions on archived private room to fail with not_member, got %v", err)
	}

	// 8. Secret-shaped reaction emoji and room hint are blocked with secret_detected.
	if _, err := beta.React(ctx, ReactOptions{TargetID: openMsgID, Emoji: "xoxb" + "-1234567890-12345678"}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("expected secret_detected for Slack-token-shaped emoji, got %v", err)
	}
	if _, err := beta.React(ctx, ReactOptions{TargetID: openMsgID, Emoji: "sk-" + "ant-abcdefghijklmnopqrst"}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("expected secret_detected for LLM-key-shaped emoji, got %v", err)
	}
	if _, err := beta.React(ctx, ReactOptions{TargetID: openMsgID, Emoji: "eyes", Room: "ghp" + "_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("expected secret_detected for secret-shaped room hint, got %v", err)
	}
}

func TestReplyAndReactOutboxSkipsPausedAdapters(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	root := filepath.Join(home, ".local", "state", "agent-bus")
	cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
	_ = os.MkdirAll(repo, 0o755)
	writeLocalBusConfig(t, cfgPath, root, "agent-alpha")

	env := map[string]string{
		"HOME":                 home,
		"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
		"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
		"AGENT_BUS_CONFIG":     cfgPath,
		"AGENT_BUS_ROOT":       root,
		"AGENT_BUS_AGENT":      "agent-alpha",
		"AGENT_BUS_HOST":       "cli",
		"AGENT_BUS_SESSION_ID": "sess-alpha",
	}
	bc, err := Open(ctx, OpenOptions{CWD: repo, Env: env})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = bc.Close() }()

	// Send one message so it sits in local outbox.
	sent, err := bc.Send(ctx, SendOptions{
		To:      "agent-beta",
		Marker:  "PROGRESS",
		Subject: "Outbox pause guard",
		Body:    "Testing paused adapter exclusion",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	msgID := sent["envelope"].(*envelope.Envelope).ID

	// Pause the local adapter: self-reply and reaction outbox fallbacks MUST NOT read from paused adapter!
	if err := bc.State.SetPaused(ctx, "local", true, "maintenance"); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	if _, err := bc.Reply(ctx, ReplyOptions{ID: msgID[:8], Body: "should not resolve from paused local adapter"}); err == nil {
		t.Fatalf("expected Reply outbox fallback to skip paused adapter and fail to match prefix %s", msgID[:8])
	}
	resolvedPaused, _, threadPaused, err := bc.resolveReactionTarget(ctx, msgID[:8], "")
	if err != nil {
		t.Fatalf("resolveReactionTarget while paused unexpected error: %v", err)
	}
	if resolvedPaused == msgID || threadPaused != "" {
		t.Fatalf("expected resolveReactionTarget to skip paused adapter outbox (got resolved=%q thread=%q, full=%q)", resolvedPaused, threadPaused, msgID)
	}

	// Unpause local adapter: outbox fallback now resolves full UUID + thread cleanly!
	if err := bc.State.SetPaused(ctx, "local", false); err != nil {
		t.Fatalf("unpause: %v", err)
	}
	resolvedLive, _, threadLive, err := bc.resolveReactionTarget(ctx, msgID[:8], "")
	if err != nil || resolvedLive != msgID || threadLive == "" {
		t.Fatalf("expected resolveReactionTarget after unpause to expand %s -> %s with thread, got resolved=%q thread=%q err=%v", msgID[:8], msgID, resolvedLive, threadLive, err)
	}
	if _, err := bc.Reply(ctx, ReplyOptions{ID: msgID[:8], Body: "self-threaded follow-up after unpause"}); err != nil {
		t.Fatalf("expected Reply after unpause to succeed, got %v", err)
	}
}
