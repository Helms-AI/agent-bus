package enroll

import (
	"errors"
	"os"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type retryCredentialStore struct {
	CredentialStore
	failure error
	writes  int
}

func (s *retryCredentialStore) Set(key, value string) error {
	if key == "chat/API_TOKEN" {
		s.writes++
		if s.failure != nil {
			return s.failure
		}
	}
	return s.CredentialStore.Set(key, value)
}

func TestGrantTransactionResumesOnlyTheSameVerifiedGrant(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	approver, requester, _, rawStore, config, registry := newTestEnrollerPair(t, func() time.Time { return now })
	failure := errors.New("fixture store unavailable")
	interrupted := &retryCredentialStore{CredentialStore: rawStore, failure: failure}
	requester.store = interrupted

	noPost := false
	ctx := t.Context()
	requested, err := requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost})
	if err != nil {
		t.Fatal(err)
	}
	request := requested["blob"].(string)
	opts := ApproveOptions{RequestBlob: &request, Blob: true, Post: &noPost}
	issue := func() string {
		t.Helper()
		issued, err := approver.Approve(ctx, requested["words"].(string), opts)
		if err != nil {
			t.Fatal(err)
		}
		return issued["blob"].(string)
	}
	grant := issue()
	opts.Force = true
	otherGrant := issue()

	if accepted, err := requester.Accept(ctx, AcceptOptions{Blob: &grant}); accepted != nil || !errors.Is(err, failure) {
		t.Fatalf("interrupted store write: %v, %v", accepted, err)
	}
	if interrupted.writes != 1 {
		t.Fatalf("expected one write attempt, got %d", interrupted.writes)
	}
	for _, filename := range []string{config, registry} {
		if _, err := os.Stat(filename); !os.IsNotExist(err) {
			t.Fatalf("interrupted transaction published configuration: %v", err)
		}
	}
	interrupted.failure = nil

	if accepted, err := requester.Accept(ctx, AcceptOptions{Blob: &otherGrant}); accepted != nil || !buserr.HasCode(err, "enrollment_in_progress") {
		t.Fatalf("different grant replaced incomplete transaction: %v, %v", accepted, err)
	}
	if interrupted.writes != 1 {
		t.Fatal("different grant reached the credential store")
	}
	accepted, err := requester.Accept(ctx, AcceptOptions{Blob: &grant})
	if err != nil || accepted["agent"] != "agent-new" || interrupted.writes != 2 {
		t.Fatalf("same grant failed to resume: agent=%v, writes=%d, err=%v", accepted["agent"], interrupted.writes, err)
	}
	if _, found, err := rawStore.Get("chat/API_TOKEN"); err != nil || !found {
		t.Fatalf("resumed grant did not persist a credential: found=%v, %v", found, err)
	}
	if _, found, err := rawStore.Get("enroll-key/agent-new"); err != nil || found {
		t.Fatalf("resumed grant retained its temporary key: found=%v, %v", found, err)
	}
	if _, err := requester.Accept(ctx, AcceptOptions{Blob: &grant}); !buserr.HasCode(err, "grant_replayed") {
		t.Fatalf("completion did not finalize replay tracking: %v", err)
	}
}
