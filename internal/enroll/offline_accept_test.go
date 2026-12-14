package enroll

import (
	"os"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestOfflineGrantRejectionsPreservePendingRequestAndPrivateStore(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	approver, requester, _, store, configPath, _ := newTestEnrollerPair(t, func() time.Time { return now })
	ctx := t.Context()
	if _, err := requester.Accept(ctx, AcceptOptions{}); !buserr.HasCode(err, "no_pending_request") {
		t.Fatalf("accept before request: %v", err)
	}
	noPost := false
	first, err := requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost})
	if err != nil {
		t.Fatal(err)
	}
	if joined, err := requester.Accept(ctx, AcceptOptions{}); joined != nil || err != nil {
		t.Fatalf("pending request without grant: %v, %v", joined, err)
	}
	request := first["blob"].(string)
	opts := ApproveOptions{RequestBlob: &request, Blob: true, Post: &noPost}
	if _, err := approver.Approve(ctx, "unrelated fingerprint", opts); !buserr.HasCode(err, "fingerprint_mismatch") {
		t.Fatalf("approve mismatched request fingerprint: %v", err)
	}
	issued, err := approver.Approve(ctx, first["words"].(string), opts)
	if err != nil {
		t.Fatal(err)
	}
	grant := issued["blob"].(string)

	bad := "not a grant"
	for _, tc := range []struct {
		name string
		opts AcceptOptions
		code string
	}{
		{"malformed blob", AcceptOptions{Blob: &bad}, "blob_none"},
		{"invalid explicit signing key", AcceptOptions{Blob: &grant, ApproverKey: "invalid"}, "bad_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if result, err := requester.Accept(ctx, tc.opts); result != nil || !buserr.HasCode(err, tc.code) {
				t.Fatalf("expected %s, got %v, %v", tc.code, result, err)
			}
		})
	}
	now = now.Add(crypto.GrantLifetimeS*time.Second + time.Second)
	if result, err := requester.Accept(ctx, AcceptOptions{Blob: &grant}); result != nil || !buserr.HasCode(err, "grant_expired") {
		t.Fatalf("expired grant: %v, %v", result, err)
	}

	// A new request can follow an expired grant. The old grant must not resolve
	// the newly generated pending request or consume its private key.
	_, err = requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost, Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := requester.Accept(ctx, AcceptOptions{Blob: &grant}); result != nil || !buserr.HasCode(err, "grant_wrong_recipient") {
		t.Fatalf("previous session grant applied to replacement request: %v, %v", result, err)
	}
	if _, found, err := store.Get("enroll-key/agent-new"); err != nil || !found {
		t.Fatalf("failed grant removed current private key: found=%v, %v", found, err)
	}
	if _, found, err := store.Get("chat/API_TOKEN"); err != nil || found {
		t.Fatalf("failed grant installed a credential: found=%v, %v", found, err)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("failed grant wrote requester configuration: %v", err)
	}
}
