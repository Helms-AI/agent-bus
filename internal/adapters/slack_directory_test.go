package adapters

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

type directoryStep struct {
	cursor string
	body   string
	status int
}

const (
	directoryTeam   = `{"ok":true,"team":{"id":"T1000001","name":"Sample Team"}}`
	directoryMember = `{"team_id":"T1000001","id":"U1000001","deleted":false,"is_bot":false,"profile":{"real_name":"René Example","display_name":"Lead Reviewer"}}`
)

func mockDirectory(t *testing.T, steps ...directoryStep) *SlackInvitations {
	t.Helper()
	var requests atomic.Int32
	const credential = "directory-test-only"
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		if i >= len(steps) {
			t.Error("unexpected request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+credential || r.ContentLength != 0 {
			t.Error("expected an authenticated GET with no body")
		}
		step := steps[i]
		if i == 0 {
			if r.URL.Path != "/team.info" || r.URL.RawQuery != "" {
				t.Error("workspace must be checked before looking up members")
			}
		} else {
			q := r.URL.Query()
			if r.URL.Path != "/users.list" || q.Get("limit") != "200" || q.Get("team_id") != "T1000001" || q.Get("cursor") != step.cursor {
				t.Error("member lookup used an unexpected method, workspace or page")
			}
			for k := range q {
				if k != "cursor" && k != "limit" && k != "team_id" {
					t.Error("unexpected directory query argument")
				}
			}
		}
		if step.status != 0 {
			w.WriteHeader(step.status)
		}
		_, _ = fmt.Fprint(w, step.body)
	}))
	t.Cleanup(func() {
		mock.Close()
		if n := int(requests.Load()); n != len(steps) {
			t.Errorf("got %d requests, expected %d", n, len(steps))
		}
	})
	directory := NewSlackInvitations(map[string]string{SlackEnvBot: credential})
	directory.adapter.apiBase = mock.URL
	return directory
}

func TestSlackDirectoryMatchesNormalizedMember(t *testing.T) {
	for _, target := range []string{"  Rene\u0301  EXAMPLE ", "lead    reviewer"} {
		directory := mockDirectory(t, directoryStep{body: directoryTeam},
			directoryStep{body: `{"ok":true,"members":[],"response_metadata":{"next_cursor":"a&b=+"}}`},
			directoryStep{cursor: "a&b=+", body: `{"ok":true,"members":[` + directoryMember + `],"response_metadata":{"next_cursor":"more"}}`},
			directoryStep{cursor: "more", body: `{"ok":true,"members":[` + directoryMember + `],"response_metadata":{"next_cursor":""}}`})
		got, err := directory.Resolve(t.Context(), "Sample Team", target)
		want := invitation.Contact{Workspace: "Sample Team", WorkspaceID: "T1000001", Recipient: "U1000001", Name: "René Example"}
		if err != nil || got != want {
			t.Fatalf("wrong member: %+v, %v", got, err)
		}
	}
}

func TestSlackDirectoryRejectsUnverifiedMembers(t *testing.T) {
	firstPage := directoryStep{body: `{"ok":true,"members":[` + directoryMember + `],"response_metadata":{"next_cursor":"second"}}`}
	for _, tc := range []struct {
		label string
		code  string
		pages []directoryStep
	}{
		{"missing", "unknown_recipient", []directoryStep{{body: `{"ok":true,"members":[]}`}}},
		{"inactive", "unknown_recipient", []directoryStep{{body: `{"ok":true,"members":[
			{"team_id":"T1000001","id":"U2000001","real_name":"René Example","deleted":true,"is_bot":false},
			{"team_id":"T1000001","id":"U2000002","real_name":"René Example","deleted":false,"is_bot":true},
			{"team_id":"T1000001","id":"U2000003","real_name":"René Example","is_stranger":true},
			{"team_id":"T1000001","id":"U2000004","real_name":"René Example","is_app_user":true},
			{"team_id":"T1000001","id":"U2000005","real_name":"René Example","is_invited_user":true},
			{"team_id":"T2000001","id":"U2000006","real_name":"René Example","deleted":false,"is_bot":false},
			{"team_id":"T1000001","id":"U2000007","real_name":"René Example More","deleted":false,"is_bot":false}
		]}`}}},
		{"incomplete member", "bad_response", []directoryStep{{body: `{"ok":true,"members":[{"team_id":"T1000001","id":"U2000001","real_name":"René Example"}]}`}}},
		{"ambiguous", "ambiguous_address", []directoryStep{firstPage, {cursor: "second", body: `{"ok":true,"members":[` + strings.Replace(directoryMember, "U1000001", "W2000001", 1) + `]}`}}},
		{"cursor repeated", "bad_response", []directoryStep{firstPage, {cursor: "second", body: firstPage.body}}},
		{"partial", "bad_response", []directoryStep{firstPage, {cursor: "second", body: `{"ok":true}`}}},
		{"rate limit", "rate_limited", []directoryStep{firstPage, {cursor: "second", status: http.StatusTooManyRequests}}},
		{"missing permission", "forbidden", []directoryStep{{body: `{"ok":false,"error":"missing_scope"}`}}},
		{"remote error", "bad_response", []directoryStep{{body: `{"ok":false,"error":"private upstream details"}`}}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			directory := mockDirectory(t, append([]directoryStep{{body: directoryTeam}}, tc.pages...)...)
			got, err := directory.Resolve(t.Context(), "Sample Team", "René Example")
			if !buserr.HasCode(err, tc.code) || got != (invitation.Contact{}) || strings.Contains(err.Error(), "private upstream details") {
				t.Fatalf("unexpected result: %+v, %v", got, err)
			}
		})
	}
}

func TestSlackDirectoryVerifiesWorkspaceFirst(t *testing.T) {
	for _, name := range []string{"Sample", "sample team", "Sample Team "} {
		directory := mockDirectory(t, directoryStep{body: directoryTeam})
		if _, err := directory.Resolve(t.Context(), name, "Member"); !buserr.HasCode(err, "forbidden") {
			t.Fatalf("wrong workspace accepted: %v", err)
		}
	}
	directory := mockDirectory(t)
	if _, err := directory.Resolve(t.Context(), "Sample Team", " "); !buserr.HasCode(err, "usage") {
		t.Fatalf("missing target accepted: %v", err)
	}
	directory.adapter.botToken = ""
	if _, err := directory.Resolve(t.Context(), "Sample Team", "Member"); !buserr.HasCode(err, "credential_missing") {
		t.Fatalf("missing credentials accepted: %v", err)
	}
}
