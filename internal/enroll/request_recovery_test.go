package enroll

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestRequestValidatesOptionsBeforeGeneratingOrStoringKeys(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	_, requester, _, store, _, _ := newTestEnrollerPair(t, func() time.Time { return now })
	original := requester.generateKeys
	calls := 0
	requester.generateKeys = func() (*crypto.X25519KeyPair, error) {
		calls++
		return original()
	}
	for _, tc := range []struct {
		args RequestOptions
		code string
	}{
		{RequestOptions{}, "no_approver_address"},
		{RequestOptions{To: "not an agent"}, "bad_approver_address"},
		{RequestOptions{To: "owner", ApproverKey: "bad"}, "bad_key"},
		{RequestOptions{To: "owner", ApproverKey: strings.Repeat("z", 64)}, "bad_key"},
		{RequestOptions{To: "owner", Adapters: []string{"invalid adapter"}}, "bad_adapters"},
	} {
		if _, err := requester.Request(t.Context(), tc.args); !buserr.HasCode(err, tc.code) {
			t.Fatalf("expected %s, got %v", tc.code, err)
		}
	}
	if calls != 0 || requester.Status()["pending"] != nil {
		t.Fatal("invalid requests generated credentials or pending state")
	}
	if _, found, err := store.Get("enroll-key/agent-new"); found || err != nil {
		t.Fatalf("invalid request touched credential storage: exists=%t, %v", found, err)
	}
}

func TestFailedPostDoesNotConsumePreviousPendingRequest(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	approver, requester, _, store, _, _ := newTestEnrollerPair(t, func() time.Time { return now })
	ctx := t.Context()
	routes := slices.Clone(requester.router.Routes)
	requester.router.Routes = []string{"missing-fixture"}
	if _, err := requester.Request(ctx, RequestOptions{To: "owner"}); err == nil {
		t.Fatal("unavailable route accepted enrollment request")
	}
	if _, found, err := store.Get("enroll-key/agent-new"); found || err != nil || requester.Status()["pending"] != nil {
		t.Fatalf("failed first send left enrollment state: exists=%t, %v", found, err)
	}
	pub, err := approver.ApproverPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	requester.router.RawConfig["enroll"] = map[string]any{"to": "owner", "replace_after_s": 5}
	offline := false
	opts := RequestOptions{Adapters: []string{"chat", "chat"}, Post: &offline, ApproverKey: pub["public_key"].(string)}
	first, err := requester.Request(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeRequest(first["blob"].(string))
	if err != nil || decoded.To != "owner" || !slices.Equal(decoded.Adapters, []string{"chat"}) {
		t.Fatalf("configured approver or adapter deduplication missing: %v", err)
	}
	if _, err = requester.Request(ctx, opts); !buserr.HasCode(err, "request_pending") {
		t.Fatalf("pending request was silently replaced: %v", err)
	}
	key, found, err := store.Get("enroll-key/agent-new")
	if err != nil || !found {
		t.Fatalf("pending request had no local key: %v", err)
	}
	if _, err = requester.Request(ctx, RequestOptions{Replace: true}); err == nil {
		t.Fatal("failed transport accepted replacement")
	}
	restored, found, err := store.Get("enroll-key/agent-new")
	if err != nil || !found || restored != key || requester.readPending("agent-new")["request_id"] != first["request_id"] {
		t.Fatalf("failed replacement discarded current enrollment intent: %v", err)
	}
	requester.router.Routes = routes
	now = now.Add(5 * time.Second)
	next, err := requester.Request(ctx, opts)
	if err != nil || next["request_id"] == first["request_id"] {
		t.Fatalf("request was not replaceable when configured hold elapsed: %v", err)
	}
	failure := errors.New("fixture entropy unavailable")
	requester.generateKeys = func() (*crypto.X25519KeyPair, error) { return nil, failure }
	opts.Replace = true
	if _, err := requester.Request(ctx, opts); !errors.Is(err, failure) {
		t.Fatalf("key generation error not preserved: %v", err)
	}
}
