package bus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
)

// QueueAck records an idempotent ACK intent in the agent's local/KV ack queue.
func QueueAck(ctx context.Context, r *router.Router, env *envelope.Envelope) error {
	if r.Self == "" {
		return buserr.New("no_agent", "no agent configured")
	}
	if r.State == nil || env == nil {
		return nil
	}
	sum := sha256.Sum256([]byte(env.ID))
	subID := "ack-" + hex.EncodeToString(sum[:])
	var roomPtr any
	if env.Room != nil && env.To == *env.Room {
		roomPtr = *env.Room
	}
	rec := map[string]any{
		"submission_id": subID,
		"from":          r.Self,
		"to":            env.From,
		"marker":        "ACK",
		"subject":       env.Subject,
		"thread":        env.Thread,
		"room":          roomPtr,
		"reply_to":      env.ID,
	}
	if refs := inheritCorrelation(env, nil); len(refs) > 0 {
		rec["refs"] = refs
	}
	_, err := r.State.QueueAck(ctx, r.Self, env.ID, rec)
	return err
}

// FlushAcks dispatches queued ACKs via the Router and removes succeeded ones.
func FlushAcks(ctx context.Context, r *router.Router) (sent []map[string]any, failed []map[string]any, err error) {
	if r.Self == "" {
		return nil, nil, buserr.New("no_agent", "no agent configured")
	}
	sent = []map[string]any{}
	failed = []map[string]any{}
	if r.State == nil {
		return sent, failed, nil
	}
	pending, err := r.State.PendingAcks(ctx, r.Self)
	if err != nil {
		return nil, nil, err
	}
	for _, rec := range pending {
		to, _ := rec["to"].(string)
		replyTo, _ := rec["reply_to"].(string)
		subID, _ := rec["submission_id"].(string)
		subj, _ := rec["subject"].(string)
		thread, _ := rec["thread"].(string)
		var roomPtr *string
		if rm, ok := rec["room"].(string); ok && rm != "" {
			roomPtr = &rm
		}
		res, sendErr := r.Send(ctx, router.SendRequest{
			To:           to,
			Room:         roomPtr,
			Marker:       "ACK",
			Subject:      subj,
			Thread:       thread,
			ReplyTo:      &replyTo,
			Refs:         anyToStrings(rec["refs"]),
			SubmissionID: subID,
		})
		if sendErr != nil {
			failed = append(failed, map[string]any{
				"id":      replyTo,
				"code":    buserr.Classify(sendErr).Code,
				"message": sendErr.Error(),
			})
			continue
		}
		if len(res.Failed) > 0 {
			failed = append(failed, map[string]any{"id": replyTo, "code": "partial"})
			continue
		}
		_ = r.State.RemoveAck(ctx, r.Self, replyTo)
		sent = append(sent, map[string]any{"id": replyTo, "to": to})
	}
	return sent, failed, nil
}

func decodeOutboxEnvelope(saved map[string]any) *envelope.Envelope {
	if saved == nil {
		return nil
	}
	raw := saved["envelope"]
	if raw == nil {
		return nil
	}
	if envPtr, ok := raw.(*envelope.Envelope); ok {
		return envPtr
	}
	if envMap, ok := raw.(map[string]any); ok {
		if inner, hasInner := envMap["envelope"]; hasInner && inner != nil {
			if envPtr, ok := inner.(*envelope.Envelope); ok {
				return envPtr
			}
			if b, err := json.Marshal(inner); err == nil {
				var e envelope.Envelope
				if json.Unmarshal(b, &e) == nil && e.ID != "" {
					return &e
				}
			}
		}
		if b, err := json.Marshal(envMap); err == nil {
			var e envelope.Envelope
			if json.Unmarshal(b, &e) == nil && e.ID != "" {
				return &e
			}
		}
	}
	return nil
}

// Outstanding inspects sent needs!=none messages awaiting ACK or ANSWER replies.
func Outstanding(ctx context.Context, r *router.Router) (map[string]any, error) {
	requests, errs, err := outstandingRequests(ctx, r)
	if err != nil {
		return nil, err
	}
	pending := make([]map[string]any, 0, len(requests))
	for _, request := range requests {
		e := request.Envelope
		pending = append(pending, map[string]any{
			"id":       e.ID,
			"thread":   e.Thread,
			"subject":  e.Subject,
			"needs":    e.Needs,
			"from":     e.From,
			"awaiting": request.Awaiting,
			"ts":       e.TS,
		})
	}
	if errs == nil {
		errs = []router.RouteFailure{}
	}
	return map[string]any{"pending": pending, "errors": errs}, nil
}

type pendingRequest struct {
	Envelope *envelope.Envelope
	Awaiting []string
}

// Use one matching rule for pending requests in the CLI, MCP, SPI and context summaries.
func outstandingRequests(ctx context.Context, r *router.Router) ([]pendingRequest, []router.RouteFailure, error) {
	if r.Self == "" {
		return nil, nil, buserr.New("no_agent", "no agent configured")
	}
	rcv, err := r.Receive(ctx, router.ReceiveFilter{IncludeHandled: true, DryRun: true})
	if err != nil {
		return nil, nil, err
	}
	replies := map[string][]*envelope.Envelope{}
	for _, m := range rcv.Messages {
		if m.Envelope != nil && m.Envelope.ReplyTo != nil && *m.Envelope.ReplyTo != "" {
			replies[*m.Envelope.ReplyTo] = append(replies[*m.Envelope.ReplyTo], m.Envelope)
		}
	}

	type sentRecord struct {
		env    *envelope.Envelope
		recips []string
	}
	seenIDs := map[string]struct{}{}
	records := []sentRecord{}

	resolveFallbackRecips := func(e *envelope.Envelope) []string {
		if e.Room == nil || e.To != *e.Room {
			return []string{e.To}
		}
		members, mErr := r.Rooms.Members(ctx, *e.Room)
		if mErr != nil {
			return nil
		}
		out := make([]string, 0, len(members))
		for _, m := range members {
			if m.Status == "member" && m.Address != e.From {
				out = append(out, m.Address)
			}
		}
		return out
	}

	if r.State != nil {
		savedList, err := r.State.Outbox(r.Self).List(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, saved := range savedList {
			e := decodeOutboxEnvelope(saved)
			if e == nil || e.From != r.Self || e.Needs == "" || e.Needs == "none" {
				continue
			}
			if _, dup := seenIDs[e.ID]; dup {
				continue
			}
			seenIDs[e.ID] = struct{}{}
			recips := []string{}
			if dests, _ := saved["destinations"].(map[string]any); dests != nil {
				for _, rawDest := range dests {
					if dm, ok := rawDest.(map[string]any); ok {
						for _, u := range anyToStrings(dm["unresolved"]) {
							if !slices.Contains(recips, u) {
								recips = append(recips, u)
							}
						}
						for _, rec := range anyToStrings(dm["recipients"]) {
							if !slices.Contains(recips, rec) {
								recips = append(recips, rec)
							}
						}
						for _, del := range anyToStrings(dm["delivered"]) {
							if !slices.Contains(recips, del) {
								recips = append(recips, del)
							}
						}
					}
				}
			}
			if len(recips) == 0 {
				recips = resolveFallbackRecips(e)
			}
			records = append(records, sentRecord{env: e, recips: recips})
		}
	}

	// Merge any needs!=none outbound envelopes from adapter outbox history not present in local outbox state.
	for _, ad := range r.Adapters {
		if ad == nil {
			continue
		}
		if r.State != nil {
			if paused, _ := r.State.IsPaused(ctx, ad.Name()); paused {
				continue
			}
		}
		hist, hErr := ad.History(ctx, adapters.HistoryFilter{Address: r.Self, Box: "outbox"})
		if hErr != nil {
			rcv.Errors = append(rcv.Errors, router.RouteFailure{Adapter: ad.Name(), Code: buserr.Classify(hErr).Code, Error: hErr.Error()})
			continue
		}
		for _, item := range hist {
			e := item.Envelope
			if e == nil || e.From != r.Self || e.Needs == "" || e.Needs == "none" {
				continue
			}
			if _, dup := seenIDs[e.ID]; dup {
				continue
			}
			seenIDs[e.ID] = struct{}{}
			records = append(records, sentRecord{env: e, recips: resolveFallbackRecips(e)})
		}
	}

	principalOf := func(addr string) string {
		if r.Identity == nil || addr == "" {
			return ""
		}
		if owner := r.Identity.OwnerOf(addr); owner != "" {
			return owner
		}
		if d, lErr := r.Identity.Lookup(addr); lErr == nil && d != nil && d.Principal != "" {
			return d.Principal
		}
		return ""
	}

	pending := []pendingRequest{}
	for _, sr := range records {
		e := sr.env
		recips := slices.Clone(sr.recips)
		wantMarker := "ANSWER"
		if e.Needs == "ack" {
			wantMarker = "ACK"
		}
		for _, rep := range replies[e.ID] {
			if rep.Marker != wantMarker || rep.Thread != e.Thread {
				continue
			}
			recips = removeString(recips, rep.From)
			if repPrin := principalOf(rep.From); repPrin != "" {
				filtered := recips[:0]
				for _, cand := range recips {
					if strings.EqualFold(cand, repPrin) || strings.EqualFold(principalOf(cand), repPrin) {
						continue
					}
					filtered = append(filtered, cand)
				}
				recips = filtered
			}
		}
		if len(recips) > 0 {
			pending = append(pending, pendingRequest{Envelope: e, Awaiting: recips})
		}
	}
	return pending, rcv.Errors, nil
}

// WatchOptions configures WatchInbox for `wait`, `watch`, and MCP inbox subscriptions.
type WatchOptions struct {
	Filter   router.ReceiveFilter
	Once     bool
	Deadline time.Time
	Interval time.Duration
	Limit    int
	Claim    bool
	OnBatch  func([]router.InboxItem)
	OnError  func(error)
	OnReady  func()
}

// WatchInbox subscribes to adapter wake events with periodic fallback reconcile until Deadline or Limit.
func WatchInbox(ctx context.Context, r *router.Router, opts WatchOptions) (int, error) {
	if r.Self == "" {
		return 0, buserr.New("no_agent", "no agent configured")
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	wakeCh := make(chan struct{}, 8)
	signalWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}

	var unsubs []func()
	for _, ad := range r.Adapters {
		if ad == nil {
			continue
		}
		if paused, _ := r.State.IsPaused(ctx, ad.Name()); paused {
			continue
		}
		unsub, err := ad.Subscribe(ctx, adapters.HistoryFilter{
			Address: r.Self,
			Box:     "inbox",
			Thread:  opts.Filter.Thread,
			Room:    opts.Filter.Room,
			OnError: func(subErr error) {
				if opts.OnError != nil {
					opts.OnError(subErr)
				}
			},
		}, func(_ adapters.InboundMessage) {
			signalWake()
		})
		if err != nil {
			if opts.OnError != nil {
				opts.OnError(err)
			}
		} else if unsub != nil {
			unsubs = append(unsubs, unsub)
		}
	}
	defer func() {
		for _, fn := range unsubs {
			fn()
		}
	}()

	var mu sync.Mutex
	seen := map[string]struct{}{}
	receiptDone := map[string]struct{}{}
	count := 0
	readySignaled := false

	pollOnce := func() bool {
		rcv, err := r.Receive(ctx, opts.Filter)
		if err != nil {
			if opts.OnError != nil {
				opts.OnError(err)
			}
		}
		if rcv != nil && len(rcv.Errors) > 0 && opts.OnError != nil {
			for _, rf := range rcv.Errors {
				opts.OnError(buserr.New(rf.Code, rf.Error))
			}
		}
		if !readySignaled {
			readySignaled = true
			if opts.OnReady != nil {
				opts.OnReady()
			}
		}
		if rcv == nil || len(rcv.Messages) == 0 {
			return false
		}
		if opts.Claim {
			var pendingReceipts []router.InboxItem
			mu.Lock()
			for _, it := range rcv.Messages {
				if it.Envelope == nil || it.Held {
					continue
				}
				if _, done := receiptDone[it.Envelope.ID]; !done {
					pendingReceipts = append(pendingReceipts, it)
					if len(pendingReceipts) >= 5 {
						break
					}
				}
			}
			mu.Unlock()
			if len(pendingReceipts) > 0 {
				res, rErr := r.SendReceipts(ctx, pendingReceipts)
				if rErr != nil && opts.OnError != nil {
					opts.OnError(rErr)
				}
				failedSet := map[string]struct{}{}
				if res != nil {
					if fl, ok := res["failed"].([]map[string]any); ok {
						for _, f := range fl {
							if id, _ := f["id"].(string); id != "" {
								failedSet[id] = struct{}{}
							}
						}
					}
				}
				mu.Lock()
				for _, it := range pendingReceipts {
					if _, failed := failedSet[it.Envelope.ID]; !failed {
						receiptDone[it.Envelope.ID] = struct{}{}
					}
				}
				mu.Unlock()
			}
		}
		var fresh []router.InboxItem
		mu.Lock()
		for _, it := range rcv.Messages {
			if it.Envelope == nil || it.Held {
				continue
			}
			if _, ok := seen[it.Envelope.ID]; ok {
				continue
			}
			seen[it.Envelope.ID] = struct{}{}
			fresh = append(fresh, it)
			if opts.Limit > 0 && count+len(fresh) >= opts.Limit {
				break
			}
		}
		mu.Unlock()
		if len(fresh) == 0 {
			return false
		}
		count += len(fresh)
		if opts.OnBatch != nil {
			opts.OnBatch(fresh)
		}
		if opts.Once || (opts.Limit > 0 && count >= opts.Limit) {
			return true
		}
		return false
	}

	if pollOnce() {
		return count, nil
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var hbTicker *time.Ticker
	var hbCh <-chan time.Time
	if r.Identity != nil {
		hbDur := r.Identity.LeaseTTL() / 3
		if hbDur < 50*time.Millisecond {
			hbDur = 50 * time.Millisecond
		}
		hbTicker = time.NewTicker(hbDur)
		defer hbTicker.Stop()
		hbCh = hbTicker.C
	}

	var deadlineCh <-chan time.Time
	var timer *time.Timer
	if !opts.Deadline.IsZero() {
		d := time.Until(opts.Deadline)
		if d <= 0 {
			return count, nil
		}
		timer = time.NewTimer(d)
		defer timer.Stop()
		deadlineCh = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return count, ctx.Err()
		case <-deadlineCh:
			return count, nil
		case <-hbCh:
			if rErr := r.Identity.RenewLease(ctx); rErr != nil && ctx.Err() == nil && opts.OnError != nil {
				opts.OnError(rErr)
			}
		case <-wakeCh:
			if pollOnce() {
				return count, nil
			}
		case <-ticker.C:
			if pollOnce() {
				return count, nil
			}
		}
	}
}

func removeString(list []string, target string) []string {
	var out []string
	for _, s := range list {
		if !strings.EqualFold(s, target) {
			out = append(out, s)
		}
	}
	return out
}
