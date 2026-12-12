package adapters

import (
	"context"
	"net/http"
	"regexp"
	"time"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

var slackDirectID = regexp.MustCompile(`^D[A-Z0-9]{6,20}$`)
var slackTimestamp = regexp.MustCompile(`^[0-9]{1,18}\.[0-9]{1,10}$`)

// SlackInvitations sends a private out-of-band onboarding message. It has no
// channel fallback, history access or ability to grant access to the broker.
type SlackInvitations struct {
	adapter *SlackAdapter
}

// NewSlackInvitations fixes the Slack API endpoint and credentials at startup.
// Do not allow redirecting a private DM body to another server.
func NewSlackInvitations(env map[string]string) *SlackInvitations {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &SlackInvitations{adapter: NewSlackAdapter(SlackOptions{Env: env, HTTPClient: client})}
}

func (s *SlackInvitations) ValidateRecipient(recipient string) error {
	if recipient == "USLACKBOT" || !slackUserIDRe.MatchString(recipient) {
		return buserr.New("usage", "select one Slack member ID from the intended workspace, never a display name or channel")
	}
	return nil
}

func (s *SlackInvitations) Deliver(ctx context.Context, msg invitation.Message) (invitation.Receipt, error) {
	if err := s.ValidateRecipient(msg.Recipient); err != nil {
		return invitation.Receipt{}, err
	}
	// The Slack API returns heterogeneous JSON. Validate the DM ID and the
	// post's matching channel and timestamp before reporting delivery.
	opened, err := s.adapter.apiCall(ctx, "conversations.open", map[string]any{"users": msg.Recipient})
	if err != nil {
		return invitation.Receipt{}, err
	}
	channel, _ := opened["channel"].(map[string]any)
	id, _ := channel["id"].(string)
	if !slackDirectID.MatchString(id) {
		return invitation.Receipt{}, buserr.New("bad_response", "Slack did not return a direct message conversation")
	}
	posted, err := s.adapter.apiCall(ctx, "chat.postMessage", map[string]any{
		"channel": id, "text": msg.Text, "mrkdwn": false, "unfurl_links": false, "unfurl_media": false, "parse": "none",
	})
	if err != nil {
		return invitation.Receipt{}, err
	}
	destination, _ := posted["channel"].(string)
	ts, _ := posted["ts"].(string)
	if destination != id || !slackTimestamp.MatchString(ts) {
		return invitation.Receipt{}, buserr.New("bad_response", "Slack did not confirm the direct message; check before retrying")
	}
	return invitation.Receipt{ID: ts}, nil
}
