package reactions

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

func TestNormalizeEmojiUnifiesShortcodesAndUnicode(t *testing.T) {
	cases := []struct {
		in    string
		canon string
		glyph string
	}{
		{"thumbsup", "thumbsup", "👍"},
		{":thumbsup:", "thumbsup", "👍"},
		{"+1", "thumbsup", "👍"},
		{":+1:", "thumbsup", "👍"},
		{"👍", "thumbsup", "👍"},
		{"eyes", "eyes", "👀"},
		{":eyes:", "eyes", "👀"},
		{"👀", "eyes", "👀"},
		{"check", "white_check_mark", "✅"},
		{"✅", "white_check_mark", "✅"},
		{"🚀", "rocket", "🚀"},
		{"❤️", "heart", "❤️"},
		{"❤", "heart", "❤️"},
		{"custom_tag", "custom_tag", ""},
		{"🎯", "🎯", "🎯"},
	}
	for _, tc := range cases {
		canon, glyph, err := NormalizeEmoji(tc.in)
		if err != nil {
			t.Fatalf("NormalizeEmoji(%q) unexpected error: %v", tc.in, err)
		}
		if canon != tc.canon || glyph != tc.glyph {
			t.Fatalf("NormalizeEmoji(%q) = (%q, %q), want (%q, %q)", tc.in, canon, glyph, tc.canon, tc.glyph)
		}
	}

	for _, bad := range []string{"", "   ", "hello world", "line1\nline2", "not valid!", "toolongshortcodethatexceedsthirtytwochars"} {
		if _, _, err := NormalizeEmoji(bad); err == nil {
			t.Fatalf("NormalizeEmoji(%q) expected error, got nil", bad)
		}
	}
}

func TestNormalizeEmojiBlocksSecretsWithoutEcho(t *testing.T) {
	regSecret := "runtime_tok_" + "9988776655"
	secrets.RegisterSecret(regSecret)
	defer secrets.UnregisterSecret(regSecret)

	cases := []string{
		"xoxb" + "-1234567890-12345678",
		":xoxb" + "-1234567890-12345678:",
		"sk-" + "ant-abcdefghijklmnopqrst",
		"ghp" + "_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8",
		regSecret,
		":" + regSecret + ":",
	}
	for _, raw := range cases {
		_, _, err := NormalizeEmoji(raw)
		if !buserr.HasCode(err, "secret_detected") {
			t.Fatalf("NormalizeEmoji secret input expected secret_detected, got %v", err)
		}
		if err != nil && (err.Error() == raw || len(raw) >= 12 && fmt.Sprintf("%v", err) != "" && (containsString(err.Error(), raw) || containsString(err.Error(), regSecret))) {
			t.Fatalf("NormalizeEmoji error echoed secret material: %v", err)
		}
	}
}

func containsString(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestFileReactionStoreAddRemoveAndSummarize(t *testing.T) {
	ctx := context.Background()
	store := NewFileReactionStore(t.TempDir())
	defer func() { _ = store.Close() }()

	// Idempotent add with Unicode and shortcode aliases deduplicates cleanly.
	r1, err := store.Add(ctx, MutateInput{
		TargetID: "msg-001",
		Room:     "ops-triage",
		Thread:   "deploy-check",
		Emoji:    "👍",
		Actor:    "alpha-1111",
	})
	if err != nil || !r1.Changed || r1.Emoji != "thumbsup" || r1.Summary.Total != 1 {
		t.Fatalf("first add failed: %+v err=%v", r1, err)
	}
	rDup, err := store.Add(ctx, MutateInput{
		TargetID: "msg-001",
		Room:     "ops-triage",
		Emoji:    ":+1:",
		Actor:    "alpha-1111",
	})
	if err != nil || rDup.Changed || rDup.Summary.Total != 1 {
		t.Fatalf("duplicate add should be idempotent no-op: %+v err=%v", rDup, err)
	}

	// Second actor adds same emoji + operator adds eyes.
	r2, err := store.Add(ctx, MutateInput{
		TargetID:  "msg-001",
		Room:      "ops-triage",
		Emoji:     "thumbsup",
		Actor:     "op-ryan",
		ActorKind: "operator",
		Operator:  &identity.OperatorInfo{Handle: "ryan", Name: "Ryan"},
	})
	if err != nil || !r2.Changed || r2.Summary.Total != 2 {
		t.Fatalf("second add failed: %+v err=%v", r2, err)
	}
	r3, err := store.Add(ctx, MutateInput{
		TargetID: "msg-001",
		Room:     "ops-triage",
		Emoji:    "eyes",
		Actor:    "beta-2222",
	})
	if err != nil || !r3.Changed || len(r3.Summary.Groups) != 2 {
		t.Fatalf("third add failed: %+v err=%v", r3, err)
	}
	// Deterministic count-desc sort: thumbsup (2) before eyes (1).
	if r3.Summary.Groups[0].Emoji != "thumbsup" || r3.Summary.Groups[0].Count != 2 {
		t.Fatalf("expected thumbsup first with count 2, got %+v", r3.Summary.Groups)
	}

	// List filtered by room returns msg-001.
	list, err := store.List(ctx, ListFilter{Room: "ops-triage"})
	if err != nil || len(list) != 1 || list[0].TargetID != "msg-001" {
		t.Fatalf("list by room failed: %+v err=%v", list, err)
	}

	// Remove is idempotent.
	rem, err := store.Remove(ctx, MutateInput{TargetID: "msg-001", Emoji: "👍", Actor: "alpha-1111"})
	if err != nil || !rem.Changed || rem.Summary.Total != 2 {
		t.Fatalf("remove failed: %+v err=%v", rem, err)
	}
	rem2, err := store.Remove(ctx, MutateInput{TargetID: "msg-001", Emoji: "thumbsup", Actor: "alpha-1111"})
	if err != nil || rem2.Changed {
		t.Fatalf("duplicate remove should be no-op: %+v err=%v", rem2, err)
	}
}

func TestNatsReactionStoreConcurrentCAS(t *testing.T) {
	ctx := context.Background()
	nsrv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new embedded NATS: %v", err)
	}
	go nsrv.Start()
	if !nsrv.ReadyForConnections(10 * time.Second) {
		t.Fatal("embedded NATS not ready")
	}
	t.Cleanup(func() { nsrv.Shutdown() })

	js, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{nsrv.ClientURL()},
		Namespace: "reacttest",
	}, nil)
	if err != nil {
		t.Fatalf("open JetStream: %v", err)
	}
	defer js.Close()

	bucket, err := js.ProvisionReactionBucket("reacttest")
	if err != nil || bucket != "ABREACT_reacttest" {
		t.Fatalf("provision reaction bucket failed: bucket=%q err=%v", bucket, err)
	}

	store, err := NewNatsReactionStoreWithClient(js, "reacttest")
	if err != nil {
		t.Fatalf("new NatsReactionStore: %v", err)
	}

	// 6 concurrent agents reacting to the exact same message must all survive via JetStream KV CAS!
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, mErr := store.Add(ctx, MutateInput{
				TargetID: "env-cas-target",
				Room:     "arch-room",
				Emoji:    "rocket",
				Actor:    fmt.Sprintf("peer-%d", idx),
			})
			if mErr != nil {
				errs <- mErr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent CAS reaction error: %v", e)
	}

	sum, err := store.Get(ctx, "env-cas-target")
	if err != nil {
		t.Fatalf("get summary: %v", err)
	}
	if sum.Total != 6 || len(sum.Groups) != 1 || sum.Groups[0].Emoji != "rocket" || sum.Groups[0].Count != 6 {
		t.Fatalf("expected all 6 concurrent CAS reactions preserved, got %+v", sum)
	}
}
