package mcp

import (
	"context"
	"maps"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/router"
)

// One connection, resource and bound mailbox own these positions. They never
// affect resource reads, handled floors, announcement claims or receipts.
type inboxSubscription struct {
	filter router.ReceiveFilter
	seen   map[string]string // envelope ID -> route, for pages that can repeat
}

func newInboxSubscription(uri string) *inboxSubscription {
	return &inboxSubscription{filter: router.ReceiveFilter{
		DryRun: true, MentionedOnly: uri == URIInboxMentions, After: make(map[string]string),
	}}
}

func (s *inboxSubscription) poll(ctx context.Context, bc *bus.Context, report func(error)) (bool, error) {
	if s.filter.MentionedOnly && !personalMailbox(bc) {
		return false, nil
	}
	batch, err := bc.Router.Receive(ctx, s.filter)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Presence can change on a directory refresh during the read. Never
	// advance a personal subscription while the session is only viewing.
	if s.filter.MentionedOnly && !personalMailbox(bc) {
		return false, nil
	}
	current := make(map[string]string, len(batch.Messages))
	if len(batch.Errors) > 0 {
		failed := make(map[string]bool)
		for _, failure := range batch.Errors {
			err := buserr.New(failure.Code, failure.Error)
			if failure.Code == "lease_held" {
				return false, err
			}
			report(err)
			failed[failure.Adapter] = true
		}
		for id, route := range s.seen {
			if failed[route] {
				current[id] = route
			}
		}
	}
	fresh := false
	for _, item := range batch.Messages {
		if item.Envelope == nil || item.Held {
			continue
		}
		id := item.Envelope.ID
		if _, old := s.seen[id]; !old {
			fresh = true
		}
		current[id] = item.Adapter
	}
	// Only the router can declare a complete, safe JetStream page. Held,
	// failed and retryable pages keep the previous cursor for another pass.
	maps.Copy(s.filter.After, batch.WatchAfter)
	s.seen = current
	return fresh, nil
}

func (m *subManager) subscribeInbox(ctx context.Context, cancel context.CancelFunc, uri string, bc *bus.Context, env ...map[string]string) error {
	inbox := newInboxSubscription(uri)
	report := func(err error) {
		if ctx.Err() == nil && m.onError != nil {
			m.onError(uri, err)
		}
	}
	wakes := make(chan struct{}, 1)
	wake := func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	}
	var unsubs []func()
	cleanup := func() {
		cancel()
		for _, unsubscribe := range unsubs {
			unsubscribe()
		}
		_ = bc.Close()
	}
	if inbox.filter.MentionedOnly && !personalMailbox(bc) {
		cleanup()
		return buserr.New("forbidden", "personal mentions require a bound mailbox")
	}
	// Install the signal before reading the baseline. A message arriving
	// during a slow initial read queues one follow-up, even on a busy room.
	for _, route := range bc.Router.Routes {
		ad := bc.Router.Adapters[route]
		if ad == nil {
			continue
		}
		unsubscribe, err := adapters.SubscribeInboxWake(ctx, ad, adapters.HistoryFilter{
			Address: bc.Router.Self, Box: "inbox", OnError: report,
		}, wake)
		if err == nil && unsubscribe != nil {
			unsubs = append(unsubs, unsubscribe)
		}
	}
	if _, err := inbox.poll(ctx, bc, report); err != nil {
		cleanup()
		return err
	}

	pollDur := 250 * time.Millisecond
	if cfgPoll := time.Duration(bc.Config.PollMS()) * time.Millisecond; cfgPoll > 0 && cfgPoll < pollDur {
		pollDur = cfgPoll
	}

	var feed *roomFeed
	var requests chan roomUpdateCall
	if uri == URIInboxUnread && len(env) == 1 && supportsRoomUpdates(bc) {
		requests = make(chan roomUpdateCall)
		feed = &roomFeed{ctx: ctx, env: maps.Clone(env[0]), requests: requests}
		// Each room operation resolves its own grant before borrowing.
		if bc.Identity.ActorKind == "operator" {
			feed.transport = bc
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cleanup()
		idle := time.NewTimer(pollDur)
		defer idle.Stop()
		var heartbeat <-chan time.Time
		if bc.Identity != nil {
			ticker := time.NewTicker(max(50*time.Millisecond, bc.Identity.LeaseTTL()/3))
			defer ticker.Stop()
			heartbeat = ticker.C
		}
		readRoom := func(call roomUpdateCall) {
			page, err := readRoomUpdates(call.Ctx, bc, call.Input)
			call.Response <- roomUpdateResponse{page, err}
		}
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case call := <-requests:
				readRoom(call)
				continue
			case <-heartbeat:
				if err := bc.Identity.RenewLease(ctx); err != nil {
					report(err)
					if buserr.HasCode(err, "lease_held") {
						return
					}
				}
				continue
			case <-wakes:
			case <-idle.C:
			}
			// The select can pick a wake or timer over a waiting room read.
			// Give one queued read priority without starving the mailbox.
			select {
			case call := <-requests:
				readRoom(call)
			default:
			}
			if ctx.Err() != nil {
				return
			}
			// The next snapshot covers every wake already queued, including
			// one that arrived during the room read. Never drain after polling:
			// a post may have arrived while history was in flight.
			select {
			case <-wakes:
			default:
			}
			fresh, err := inbox.poll(ctx, bc, report)
			if err != nil {
				report(err)
				if buserr.HasCode(err, "lease_held") {
					return
				}
			} else if fresh && ctx.Err() == nil {
				m.notify(uri)
			}
			// A slow read should not queue another full poll behind itself.
			idle.Reset(pollDur)
		}
	}()

	m.mu.Lock()
	if uri == URIInboxUnread {
		m.feed = feed
	}
	previous := m.cancels[uri]
	m.cancels[uri] = func() {
		cancel()
		<-done
	}
	m.mu.Unlock()
	if previous != nil {
		previous()
	}
	return nil
}
