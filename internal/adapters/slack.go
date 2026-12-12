package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/secrets"
)

const (
	SlackEnvBot         = "SLACK_BOT_TOKEN"
	SlackEnvApp         = "SLACK_APP_TOKEN"
	SlackDefaultAPIBase = "https://slack.com/api"
)

var (
	slackChanNameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)
	slackUserIDRe    = regexp.MustCompile(`^[UW][A-Z0-9]{6,20}$`)
	slackTimestampRe = regexp.MustCompile(`^[1-9][0-9]{0,10}\.[0-9]{6}$`)
)

// SlackOptions parameterizes NewSlackAdapter.
type SlackOptions struct {
	Name         string
	Agent        string
	Channel      string
	APIBase      string
	Env          map[string]string
	Users        map[string]string
	DisplayNames map[string]string
	HumanTo      string
	MaxSize      int
	HTTPClient   *http.Client
}

// SlackAdapter bridges envelopes to/from Slack channels via Slack Web API v1.
type SlackAdapter struct {
	name         string
	agent        string
	channel      string
	apiBase      string
	botToken     string
	appToken     string
	users        map[string]string
	displayNames map[string]string
	humanTo      string
	maxSize      int
	httpClient   *http.Client

	mu        sync.Mutex
	channelID string
}

// NewSlackAdapter creates a hardened Slack Web API client adapter.
func NewSlackAdapter(opts SlackOptions) *SlackAdapter {
	name := opts.Name
	if name == "" {
		name = "slack"
	}
	base := opts.APIBase
	if base == "" {
		base = SlackDefaultAPIBase
	}
	maxSz := opts.MaxSize
	if maxSz <= 0 {
		maxSz = 3900
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	bot := lookupEnv(opts.Env, SlackEnvBot)
	app := lookupEnv(opts.Env, SlackEnvApp)
	if bot != "" {
		secrets.RegisterSecret(bot)
	}
	if app != "" {
		secrets.RegisterSecret(app)
	}
	return &SlackAdapter{
		name:         name,
		agent:        opts.Agent,
		channel:      opts.Channel,
		apiBase:      strings.TrimRight(base, "/"),
		botToken:     bot,
		appToken:     app,
		users:        cloneMap(opts.Users),
		displayNames: cloneMap(opts.DisplayNames),
		humanTo:      opts.HumanTo,
		maxSize:      maxSz,
		httpClient:   client,
	}
}

func lookupEnv(env map[string]string, k string) string {
	if env != nil {
		return env[k]
	}
	return os.Getenv(k)
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *SlackAdapter) Name() string      { return s.name }
func (s *SlackAdapter) Type() string      { return "slack" }
func (s *SlackAdapter) Agent() string     { return s.agent }
func (s *SlackAdapter) Principal() string { return s.agent }
func (s *SlackAdapter) Capabilities() Capabilities {
	return Capabilities{
		Send:         true,
		Receive:      true,
		Threads:      true,
		Attachments:  false,
		History:      true,
		Rooms:        true,
		PrivateRooms: true,
		Invite:       true,
		Archive:      true,
		Wake:         false,
		MaxSize:      s.maxSize,
	}
}

func (s *SlackAdapter) CredentialSpec() []CredentialSpec {
	return []CredentialSpec{
		{Name: SlackEnvBot, Kind: "token", Env: SlackEnvBot, Required: true, Scope: "shared", Description: "Slack app bot token for Web API"},
		{Name: SlackEnvApp, Kind: "token", Env: SlackEnvApp, Required: false, Scope: "shared", Description: "Slack app-level token for Socket Mode"},
	}
}

func (s *SlackAdapter) Issue(_ string, _ string, lookup func(string) string) (*IssueResult, error) {
	creds := map[string]string{}
	for _, spec := range s.CredentialSpec() {
		v := ""
		if lookup != nil {
			v = lookup(spec.Name)
		}
		if v == "" && spec.Required {
			return nil, errors.New("credential_missing", fmt.Sprintf("missing shared credential %s", spec.Name))
		}
		if v != "" {
			creds[spec.Name] = v
		}
	}
	return &IssueResult{Credentials: creds, Config: map[string]any{"type": "slack"}}, nil
}

func (s *SlackAdapter) OnEnroll(agent string, cfg map[string]any) (map[string]any, error) {
	out := map[string]any{}
	if ch, exists := cfg["channel"]; exists {
		cs, ok := ch.(string)
		if !ok || !slackChanNameRe.MatchString(cs) {
			return nil, errors.New("grant_malformed", "slack config: bad channel name")
		}
		out["channel"] = cs
	}
	for _, key := range []string{"users", "display_names"} {
		v, exists := cfg[key]
		if !exists {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("grant_malformed", fmt.Sprintf("slack config: %s must be an object", key))
		}
		clean := map[string]string{}
		for id, rawVal := range m {
			vs, okStr := rawVal.(string)
			if !envelope.AgentRe.MatchString(id) || !okStr {
				return nil, errors.New("grant_malformed", fmt.Sprintf("slack config: bad entry in %s", key))
			}
			if key == "users" && !slackUserIDRe.MatchString(vs) {
				return nil, errors.New("grant_malformed", "slack config: bad entry in users")
			}
			if key == "display_names" && len(vs) > 80 {
				return nil, errors.New("grant_malformed", "slack config: bad entry in display_names")
			}
			clean[id] = vs
		}
		out[key] = clean
	}
	return out, nil
}

func (s *SlackAdapter) Revoke(agent string) (*RevokeGuidance, error) {
	return &RevokeGuidance{
		Rotate: []string{SlackEnvBot},
		Notes: []string{
			fmt.Sprintf("Slack: tokens are shared. Rotate %s and remove %s from users/display_names.", SlackEnvBot, agent),
		},
	}, nil
}

// EscapeSlackText escapes Slack mrkdwn special entities (&, <, >).
func EscapeSlackText(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

func (s *SlackAdapter) apiCall(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if s.botToken == "" {
		return nil, errors.New("auth", "missing "+SlackEnvBot)
	}
	endpoint := s.apiBase + "/" + method
	var req *http.Request
	var err error
	if strings.HasPrefix(method, "conversations.") && method != "conversations.open" && method != "conversations.create" && method != "conversations.invite" && method != "conversations.join" && method != "conversations.leave" && method != "conversations.archive" {
		q := url.Values{}
		for k, v := range params {
			q.Set(k, fmt.Sprint(v))
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+q.Encode(), nil)
	} else {
		bodyBytes, _ := json.Marshal(params)
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if req != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
	}
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.botToken)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, errors.New("network", secrets.ScrubText(err.Error()))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := resp.Header.Get("Retry-After")
		sec, _ := strconv.Atoi(retryAfter)
		if sec <= 0 {
			sec = 1
		}
		return nil, errors.New("rate_limit", fmt.Sprintf("Slack rate limit (retry_after=%ds)", sec))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New("bad_response", fmt.Sprintf("Slack HTTP status %d", resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, errors.Wrap("network", "read Slack response", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.Wrap("bad_response", "decode Slack JSON", err)
	}
	if okVal, _ := doc["ok"].(bool); !okVal {
		errCode, _ := doc["error"].(string)
		switch errCode {
		case "not_authed", "invalid_auth", "account_inactive", "token_revoked":
			return nil, errors.New("auth", "Slack error: "+errCode)
		case "channel_not_found":
			return nil, errors.New("no_room", "Slack channel not found")
		case "not_in_channel":
			return nil, errors.New("not_member", "Slack bot not in channel")
		case "is_archived":
			return nil, errors.New("room_archived", "Slack channel is archived")
		case "ratelimited":
			return nil, errors.New("rate_limit", "Slack rate limit")
		default:
			return nil, errors.New("bad_response", "Slack error: "+errCode)
		}
	}
	return doc, nil
}

func (s *SlackAdapter) resolveChannelID(ctx context.Context, room *string) (string, error) {
	targetName := s.channel
	if room != nil && *room != "" {
		targetName = *room
	}
	if targetName == "" {
		return "", errors.New("bad_config", "slack channel not configured")
	}
	if strings.HasPrefix(targetName, "C") || strings.HasPrefix(targetName, "G") {
		return targetName, nil
	}
	s.mu.Lock()
	if room == nil && s.channelID != "" {
		cid := s.channelID
		s.mu.Unlock()
		return cid, nil
	}
	s.mu.Unlock()

	doc, err := s.apiCall(ctx, "conversations.list", map[string]any{
		"types":            "public_channel,private_channel",
		"exclude_archived": "false",
		"limit":            "200",
	})
	if err != nil {
		return "", err
	}
	chans, _ := doc["channels"].([]any)
	for _, ch := range chans {
		if m, ok := ch.(map[string]any); ok {
			if m["name"] == targetName {
				id, _ := m["id"].(string)
				if room == nil && id != "" {
					s.mu.Lock()
					s.channelID = id
					s.mu.Unlock()
				}
				return id, nil
			}
		}
	}
	return "", errors.New("no_room", fmt.Sprintf("Slack channel %q not found", targetName))
}

func (s *SlackAdapter) Send(ctx context.Context, env *envelope.Envelope, opts SendOptions) (*SendReceipt, error) {
	if err := envelope.Validate(env); err != nil {
		return nil, err
	}
	text := envelope.ToText(env)
	if len(text) > s.maxSize {
		return nil, errors.New("too_large", fmt.Sprintf("Slack text exceeds max_size %d", s.maxSize))
	}
	var cid string
	if env.Room != nil && !env.IsBroadcast() && (!opts.System || env.ReplyTo != nil) {
		// Room context on a private message must never select a shared channel.
		cid = s.users[env.To]
		if !slackUserIDRe.MatchString(cid) {
			return nil, errors.New("unknown_recipient", "private Slack delivery requires a mapped recipient")
		}
	} else {
		var err error
		cid, err = s.resolveChannelID(ctx, env.Room)
		if err != nil {
			return nil, err
		}
	}
	// The canonical envelope is data. Slack must not expand its text into
	// a second set of recipients (including native channel-wide pings).
	doc, err := s.apiCall(ctx, "chat.postMessage", map[string]any{
		"channel":    cid,
		"text":       text,
		"mrkdwn":     false,
		"link_names": false,
	})
	if err != nil {
		return nil, err
	}
	ts, _ := doc["ts"].(string)
	targets := opts.Recipients
	if targets == nil {
		targets = []string{env.To}
	}
	return &SendReceipt{
		Adapter:   s.name,
		ID:        env.ID,
		Ref:       fmt.Sprintf("slack:%s/%s", cid, ts),
		Duplicate: false,
		Delivered: targets,
	}, nil
}

// ReceiptTime decodes Slack's cursor without rounding its microsecond suffix.
// The transport timestamp is independent of any sender-supplied wire metadata.
func (s *SlackAdapter) ReceiptTime(cursor string) (time.Time, bool) {
	if !slackTimestampRe.MatchString(cursor) {
		return time.Time{}, false
	}
	seconds, micros, _ := strings.Cut(cursor, ".")
	sec, _ := strconv.ParseInt(seconds, 10, 64)
	us, _ := strconv.ParseInt(micros, 10, 64)
	return time.Unix(sec, us*1_000).UTC(), true
}

func (s *SlackAdapter) History(ctx context.Context, filter HistoryFilter) ([]InboundMessage, error) {
	cid, err := s.resolveChannelID(ctx, filter.Room)
	if err != nil {
		return nil, err
	}
	params := map[string]any{"channel": cid, "limit": "100"}
	if filter.Since != "" {
		params["oldest"] = filter.Since
	}
	doc, err := s.apiCall(ctx, "conversations.history", params)
	if err != nil {
		return nil, err
	}
	msgs, _ := doc["messages"].([]any)
	var out []InboundMessage
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		text, _ := m["text"].(string)
		ts, _ := m["ts"].(string)
		posted, valid := s.ReceiptTime(ts)
		if !valid || text == "" || ts == filter.Since {
			continue
		}
		userID, _ := m["user"].(string)
		kind := "agent"
		// Preserve wire metadata, but never mint a new ID or use the read
		// time for a bare post. Retries and reconnects replay the same row.
		defaults := envelope.ParseDefaults{
			ID: "slack:" + cid + ":" + ts, TS: posted.Format(time.RFC3339Nano),
			To: s.agent, Room: filter.Room,
		}
		env, pErr := envelope.ParseText(text, defaults)
		if pErr != nil {
			// Check person mapping if message lacks wire envelope header
			senderName := ""
			for agentID, uid := range s.users {
				if uid == userID {
					senderName = agentID
					break
				}
			}
			if senderName == "" {
				continue
			}
			pm := envelope.ParsePersonText(text)
			if pm == nil {
				continue
			}
			to := s.agent
			if pm.To != nil && *pm.To != "" {
				to = *pm.To
			} else if s.humanTo != "" {
				to = s.humanTo
			}
			var createErr error
			env, createErr = envelope.CreateEnvelope(envelope.CreateInput{
				ID:      defaults.ID,
				TS:      defaults.TS,
				From:    senderName,
				To:      to,
				Marker:  pm.Marker,
				Subject: pm.Subject,
				Body:    pm.Body,
				Room:    filter.Room,
				Via:     []string{s.name},
			})
			if createErr != nil {
				continue
			}
			kind = "person"
		}
		if filter.Thread != "" && env.Thread != filter.Thread {
			continue
		}
		out = append(out, InboundMessage{
			Adapter:  s.name,
			Cursor:   ts,
			Envelope: env,
			Kind:     kind,
		})
	}
	return out, nil
}

func (s *SlackAdapter) Subscribe(ctx context.Context, filter HistoryFilter, onMsg func(InboundMessage)) (func(), error) {
	stopCh := make(chan struct{})
	var once sync.Once
	since := filter.Since
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				f := filter
				f.Since = since
				rows, err := s.History(ctx, f)
				if err != nil {
					continue
				}
				for _, r := range rows {
					since = r.Cursor
					if onMsg != nil {
						onMsg(r)
					}
				}
			}
		}
	}()
	return func() { once.Do(func() { close(stopCh) }) }, nil
}

func (s *SlackAdapter) Health(ctx context.Context) (map[string]any, error) {
	_, err := s.apiCall(ctx, "auth.test", nil)
	if err != nil {
		return map[string]any{"ok": false, "type": "slack", "error": err.Error()}, err
	}
	return map[string]any{"ok": true, "type": "slack"}, nil
}

func (s *SlackAdapter) Close() error { return nil }
