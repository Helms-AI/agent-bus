package adapters

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
	"golang.org/x/text/unicode/norm"
)

var slackWorkspaceID = regexp.MustCompile(`^T[A-Z0-9]{6,20}$`)

type slackWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type slackMemberProfile struct {
	RealName    string `json:"real_name"`
	DisplayName string `json:"display_name"`
}

type slackMember struct {
	ID       string             `json:"id"`
	TeamID   string             `json:"team_id"`
	Deleted  *bool              `json:"deleted"`
	Bot      *bool              `json:"is_bot"`
	App      bool               `json:"is_app_user"`
	Stranger bool               `json:"is_stranger"`
	Invited  bool               `json:"is_invited_user"`
	RealName string             `json:"real_name"`
	Profile  slackMemberProfile `json:"profile"`
}

type slackPaging struct {
	NextCursor string `json:"next_cursor"`
}

type slackDirectoryResponse struct {
	OK       bool           `json:"ok"`
	Error    string         `json:"error"`
	Team     slackWorkspace `json:"team"`
	Members  []slackMember  `json:"members"`
	Metadata slackPaging    `json:"response_metadata"`
}

// Both Slack directory methods require GET. Use the private carrier's fixed
// endpoint, credentials and redirect policy. Never return raw directory data.
func (s *SlackInvitations) directoryGET(ctx context.Context, method string, query url.Values) (slackDirectoryResponse, error) {
	var empty slackDirectoryResponse
	if s.adapter.botToken == "" {
		return empty, buserr.New("credential_missing", "Slack lookup requires "+SlackEnvBot)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.adapter.apiBase+"/"+method, nil)
	if err != nil {
		return empty, buserr.New("bad_config", "invalid Slack directory endpoint")
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Authorization", "Bearer "+s.adapter.botToken)
	resp, err := s.adapter.httpClient.Do(req)
	if err != nil {
		return empty, buserr.New("network", "Slack directory request failed")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return empty, buserr.New("rate_limited", "Slack directory rate limit reached")
	case http.StatusUnauthorized, http.StatusForbidden:
		return empty, buserr.New("forbidden", "check Slack bot permissions for team:read and users:read")
	case http.StatusOK:
	default:
		return empty, buserr.New("bad_response", "Slack directory request did not succeed")
	}
	const maxBytes = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	var page slackDirectoryResponse
	if err != nil || len(raw) > maxBytes || json.Unmarshal(raw, &page) != nil {
		return empty, buserr.New("bad_response", "invalid Slack directory response")
	}
	if !page.OK {
		switch page.Error {
		case "missing_scope", "not_authed", "invalid_auth", "account_inactive", "token_revoked":
			return empty, buserr.New("forbidden", "check the Slack bot login and team:read and users:read permissions")
		case "ratelimited":
			return empty, buserr.New("rate_limited", "Slack directory rate limit reached")
		default:
			return empty, buserr.New("bad_response", "Slack directory lookup failed")
		}
	}
	return page, nil
}

func directoryName(name string) string {
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return ""
	}
	return norm.NFC.String(strings.Join(strings.Fields(name), " "))
}

func (m slackMember) match(teamID, target string) (string, error) {
	if m.TeamID != teamID || m.App || m.Stranger || m.Invited || m.ID == "USLACKBOT" {
		return "", nil
	}
	var display string
	for _, label := range []string{m.Profile.RealName, m.RealName, m.Profile.DisplayName} {
		canonical := directoryName(label)
		if display == "" {
			display = canonical
		}
		if !strings.EqualFold(canonical, target) {
			continue
		}
		if m.Bot == nil || m.Deleted == nil || !slackUserIDRe.MatchString(m.ID) {
			return "", buserr.New("bad_response", "incomplete Slack member record")
		}
		if *m.Bot || *m.Deleted {
			return "", nil
		}
		return display, nil
	}
	return "", nil
}

// Resolve verifies the exact workspace before listing members. A match on one
// page is provisional until every later page has ruled out a second account.
func (s *SlackInvitations) Resolve(ctx context.Context, workspace, name string) (invitation.Contact, error) {
	var empty, match invitation.Contact
	target := directoryName(name)
	if target == "" || directoryName(workspace) == "" {
		return empty, buserr.New("usage", "specify the Slack workspace and the member's full or display name")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	info, err := s.directoryGET(ctx, "team.info", nil)
	if err != nil {
		return empty, err
	}
	if !slackWorkspaceID.MatchString(info.Team.ID) || info.Team.Name != workspace {
		return empty, buserr.New("forbidden", "Slack workspace does not match the requested workspace")
	}
	query := url.Values{"team_id": {info.Team.ID}, "limit": {"200"}}
	seen := make(map[string]bool)
	for {
		page, err := s.directoryGET(ctx, "users.list", query)
		if err != nil {
			return empty, err
		}
		if page.Members == nil {
			return empty, buserr.New("bad_response", "missing Slack directory page")
		}
		for _, member := range page.Members {
			display, err := member.match(info.Team.ID, target)
			if err != nil {
				return empty, err
			}
			if display == "" {
				continue
			}
			if match.Recipient != "" && member.ID != match.Recipient {
				return empty, buserr.New("ambiguous_address", "multiple active Slack members match this name, verify the intended member ID independently")
			}
			match = invitation.Contact{Workspace: info.Team.Name, WorkspaceID: info.Team.ID, Name: display, Recipient: member.ID}
		}
		next := page.Metadata.NextCursor
		if next == "" {
			break
		}
		if seen[next] || len(seen) >= 99 || len(next) > 2048 {
			return empty, buserr.New("bad_response", "could not verify the entire Slack directory")
		}
		seen[next] = true
		query.Set("cursor", next)
	}
	if match.Recipient == "" {
		return empty, buserr.New("unknown_recipient", "no active Slack member matched that full or display name in the selected workspace")
	}
	return match, nil
}
