package router

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/crypto"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	"github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/markers"
)

const (
	receiptMaxPerCall = 5
	receiptMaxAge     = 10 * time.Minute
)

// TimeoutItem summarizes an expired unanswered question (`needs: "answer"`).
type TimeoutItem struct {
	ID       string   `json:"id"`
	To       string   `json:"to"`
	Marker   string   `json:"marker"`
	Subject  string   `json:"subject"`
	Thread   string   `json:"thread"`
	TS       string   `json:"ts"`
	TTL      int      `json:"ttl"`
	Awaiting []string `json:"awaiting"`
	Posted   bool     `json:"posted"`
	SentNow  bool     `json:"sent_now,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// TimeoutsResult lists (and optionally posts TIMEOUT notices for) expired questions.
type TimeoutsResult struct {
	Timeouts []TimeoutItem `json:"timeouts"`
}

// NotificationCoordinator handles quiet hours holding/release, auto-receipts, digests, and TTL timeouts.
type NotificationCoordinator struct {
	router *Router
}

func (nc *NotificationCoordinator) IsUrgent(env *envelope.Envelope) bool {
	if env == nil {
		return false
	}
	urgent := strSlice(nc.router.RawConfig["urgent_markers"])
	if len(urgent) == 0 {
		urgent = markers.DefaultUrgentMarkers
	}
	return slices.Contains(urgent, env.Marker)
}

func (nc *NotificationCoordinator) isHeldByQuietHours(item InboxItem) bool {
	if item.Envelope == nil || nc.IsUrgent(item.Envelope) {
		return false
	}
	target := nc.router.Self
	if target == "" {
		target = item.Envelope.To
	}
	rawHours := nc.router.hoursFor(target)
	if rawHours == nil {
		return false
	}
	return !WithinHours(rawHours, nc.router.Now())
}

// QuietNotice returns a once-per-local-day advisory notice when recipient is outside configured quiet hours
// and the envelope marker is non-urgent, matching Node v1.4.0 lib/notifications.mjs.
func (nc *NotificationCoordinator) QuietNotice(ctx context.Context, agent string, env *envelope.Envelope) string {
	if agent == "" || env == nil || nc.IsUrgent(env) {
		return ""
	}
	hours := nc.router.hoursFor(agent)
	if hours == nil || WithinHours(hours, nc.router.Now()) {
		return ""
	}
	if nc.router.State != nil {
		targetKey := nc.router.principalOf(agent)
		if targetKey == "" {
			targetKey = agent
		}
		key := fmt.Sprintf("quiet.%s.%s.%s", nc.router.Self, targetKey, LocalDay(hours, nc.router.Now()))
		fresh, err := nc.router.State.Once(ctx, key)
		if err != nil || !fresh {
			return ""
		}
	}
	tz := hours.TZ
	if tz == "" {
		tz = "UTC"
	}
	open := NextOpen(hours, nc.router.Now())
	when := "when its hours open"
	if !open.IsZero() {
		when = "from " + open.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return fmt.Sprintf("%s is outside quiet hours (%s-%s %s). The message is delivered and will wake %s %s. Silence until then is not a refusal.",
		agent, hours.Start, hours.End, tz, agent, when)
}

// A transport with a server-issued timestamp can independently limit receipts
// on history replays, even when the embedded envelope claims to be recent.
type receiptTimeSource interface {
	ReceiptTime(cursor string) (time.Time, bool)
}

func recentForReceipt(now, posted time.Time) bool {
	return !posted.After(now) && now.Sub(posted) < receiptMaxAge
}

// SendReceipts sends automatic ACK receipts for received messages carrying `receipt_markers`
// (e.g. QUESTION, HV-REQUEST) or verified `kind == "person"` operator messages, matching Node v1.4.0.
func (nc *NotificationCoordinator) SendReceipts(ctx context.Context, items []InboxItem) (map[string]any, error) {
	receiptMarkers := strSlice(nc.router.RawConfig["receipt_markers"])
	if len(receiptMarkers) == 0 {
		receiptMarkers = markers.DefaultReceiptMarkers
	}
	now := nc.router.Now()
	sent := []string{}
	failed := []map[string]any{}

	for _, it := range items {
		if len(sent)+len(failed) >= receiptMaxPerCall {
			break
		}
		e := it.Envelope
		if e == nil || e.From == nc.router.Self || e.Marker == "ACK" || it.Handled || it.Held {
			continue
		}
		if targets := it.Attention().Responders; len(targets) > 0 && !slices.Contains(targets, nc.router.Self) {
			continue
		}
		if strings.HasPrefix(e.Marker, "ENROLL") || markers.Contains(markers.EnrollMarkers, e.Marker) || markers.Contains(markers.NeverRecordMarkers, e.Marker) {
			continue
		}
		if !(it.Kind == "person" || slices.Contains(receiptMarkers, e.Marker)) {
			continue
		}
		var line *envelope.ParsedMachineLine
		if it.Kind != "person" {
			line = envelope.ParseLine(e.Body)
			if line != nil && line.Extra["turn"] == "none" {
				continue
			}
		}
		if sentAt, err := time.Parse(time.RFC3339Nano, e.TS); err != nil || !recentForReceipt(now, sentAt) {
			continue
		}
		if source, ok := nc.router.Adapters[it.Adapter].(receiptTimeSource); ok {
			if posted, valid := source.ReceiptTime(it.Cursor); !valid || !recentForReceipt(now, posted) {
				continue
			}
		}
		if already, _ := nc.router.State.IsReceipted(ctx, nc.router.Self, e.ID); already {
			continue
		}

		brief := strings.Join(strings.Fields(e.Subject), " ")
		if len(brief) > 100 {
			brief = brief[:100]
		}
		body := fmt.Sprintf("Receipt only, from the watcher: %s has this message and will reply in this thread. No model has read it yet.", nc.router.Self)
		if line != nil {
			prefix := envelope.FormatLine(nc.router.Self, "ACK", envelope.MachineLineFields{
				Key:   line.Key,
				PR:    line.PR,
				State: "queued",
			})
			body = prefix + "\n\n" + body
		}
		subID := "receipt-" + crypto.SHA256Hex([]byte(e.ID))
		res, err := nc.router.Send(ctx, SendRequest{
			To:           e.From,
			Direct:       true,
			Room:         e.Room,
			Thread:       e.Thread,
			Marker:       "ACK",
			Subject:      fmt.Sprintf("received %s: %s", e.Marker, brief),
			Body:         body,
			ReplyTo:      &e.ID,
			Needs:        "none",
			SubmissionID: subID,
		})
		if err != nil || res == nil || len(res.Failed) > 0 {
			errMsg := "send_failed"
			if err != nil {
				errMsg = err.Error()
			} else if res != nil && len(res.Failed) > 0 {
				errMsg = res.Failed[0].Error
			}
			failed = append(failed, map[string]any{"id": e.ID, "error": errMsg})
			continue
		}
		_, _ = nc.router.State.MarkReceipted(ctx, nc.router.Self, e.ID)
		sent = append(sent, e.ID)
		nc.router.emit("message.receipt_sent", "router", map[string]any{
			"id":      e.ID,
			"to":      e.From,
			"adapter": it.Adapter,
			"marker":  e.Marker,
			"thread":  e.Thread,
			"room":    e.Room,
		})
	}
	return map[string]any{"sent": sent, "failed": failed}, nil
}

// NextAnnouncements emits unread/released notifications atomically under ClaimAnnouncements lock.
func (nc *NotificationCoordinator) NextAnnouncements(ctx context.Context, filter ReceiveFilter) (*ReceiveResult, error) {
	resAny, err := nc.router.State.ClaimAnnouncements(ctx, nc.router.Self, func() (any, error) {
		rec, err := nc.router.Receive(ctx, filter)
		if err != nil {
			return nil, err
		}
		var announced []InboxItem
		for _, it := range rec.Messages {
			if it.Held {
				continue
			}
			fresh, _ := nc.router.State.MarkAnnounced(ctx, nc.router.Self, it.Envelope.ID)
			if fresh {
				announced = append(announced, it)
			}
		}
		if announced == nil {
			announced = []InboxItem{}
		}
		rec.Messages = announced
		return rec, nil
	})
	if err != nil {
		return nil, err
	}
	out, _ := resAny.(*ReceiveResult)
	return out, nil
}

// Timeouts uses the same admitted replies and remaining recipients as Outstanding.
func (nc *NotificationCoordinator) Timeouts(ctx context.Context, post bool) (*TimeoutsResult, error) {
	now := nc.router.Now()
	pending, failures, err := nc.router.Outstanding(ctx)
	if err != nil {
		return nil, err
	}
	if len(failures) > 0 {
		return nil, errors.New("network", "incomplete history while checking timeouts")
	}
	out := &TimeoutsResult{Timeouts: []TimeoutItem{}}
	for _, request := range pending {
		e := request.Envelope
		if e.Needs != "answer" || e.TTL == nil || *e.TTL <= 0 {
			continue
		}
		id := e.ID
		sentAt, err := time.Parse(time.RFC3339Nano, e.TS)
		if err != nil {
			continue
		}
		deadline := sentAt.Add(time.Duration(*e.TTL * float64(time.Second)))
		for _, ref := range e.Refs {
			if metadata, ok := envelope.ParseMessagingMetadata(ref); ok {
				if due, err := time.Parse(time.RFC3339Nano, metadata.Get("deadline")); err == nil && due.Before(deadline) {
					deadline = due
				}
			}
		}
		if now.Before(deadline) {
			continue
		}

		alreadyPosted, _ := nc.router.State.IsTimedOut(ctx, nc.router.Self, id)
		item := TimeoutItem{
			ID:       e.ID,
			To:       e.To,
			Marker:   e.Marker,
			Subject:  e.Subject,
			Thread:   e.Thread,
			TS:       e.TS,
			TTL:      int(*e.TTL),
			Posted:   alreadyPosted,
			Awaiting: request.Awaiting,
		}
		if post && !alreadyPosted {
			// Keep one immutable notice even when a retry crosses a minute
			// boundary or a partial answer arrives between attempts.
			subID := "timeout-" + crypto.SHA256Hex([]byte(e.ID))
			res, sendErr := nc.router.Send(ctx, SendRequest{
				To:           e.To,
				Direct:       !e.IsBroadcast(),
				Room:         e.Room,
				Thread:       e.Thread,
				Marker:       "TIMEOUT",
				Subject:      "Reply overdue",
				Body:         "Replies were still pending at " + deadline.UTC().Format(time.RFC3339Nano) + ".",
				ReplyTo:      &e.ID,
				Needs:        "none",
				SubmissionID: subID,
			})
			if sendErr != nil {
				item.Error = sendErr.Error()
			} else if res != nil && len(res.Failed) > 0 {
				item.Error = res.Failed[0].Error
			} else {
				_, _ = nc.router.State.MarkTimedOut(ctx, nc.router.Self, id)
				item.Posted = true
				item.SentNow = true
			}
		}
		out.Timeouts = append(out.Timeouts, item)
	}
	return out, nil
}
