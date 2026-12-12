package bus

import (
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

const spiReference = envelope.MessagingReference

func metadataRefs(p spi.MessagingSendParams, now time.Time) ([]string, *float64, error) {
	for _, ref := range p.Refs {
		if strings.HasPrefix(ref, spiReference) || envelope.IsAttentionRef(ref) {
			return nil, nil, buserr.New("bad_metadata", "reserved messaging reference")
		}
	}
	metadata := url.Values{}
	if p.CorrelationID != nil {
		if !envelope.IDRe.MatchString(*p.CorrelationID) {
			return nil, nil, buserr.New("bad_id", "invalid correlationId")
		}
		metadata.Set("correlation", *p.CorrelationID)
	}
	if p.SubmissionID != "" {
		if !envelope.IDRe.MatchString(p.SubmissionID) {
			return nil, nil, buserr.New("bad_submission", "invalid submissionId")
		}
		metadata.Set("submission", p.SubmissionID)
	}
	ttl := p.TTLSeconds
	if ttl != nil {
		if *ttl < 1 || *ttl != math.Trunc(*ttl) || *ttl > float64(math.MaxInt64/int64(time.Second)) {
			return nil, nil, buserr.New("usage", "ttlSeconds must be a positive whole number of seconds")
		}
		// A changed TTL is a changed submission even when it is superseded by
		// the absolute deadline. The outbox includes refs in its digest.
		metadata.Set("ttl", strconv.FormatFloat(*ttl, 'f', 0, 64))
	}
	if p.Deadline != "" {
		due, err := time.Parse(time.RFC3339Nano, p.Deadline)
		if err != nil || !due.After(now) || due.Sub(now) == time.Duration(math.MaxInt64) {
			return nil, nil, buserr.New("usage", "deadline must be a future RFC3339 timestamp")
		}
		metadata.Set("deadline", due.UTC().Format(time.RFC3339Nano))
		seconds := math.Ceil(due.Sub(now).Seconds())
		if ttl == nil || seconds < *ttl {
			ttl = &seconds
		}
	}
	refs := slices.Clone(p.Refs)
	if len(metadata) > 0 {
		refs = append(refs, spiReference+metadata.Encode())
	}
	return refs, ttl, nil
}

func parseMetadata(ref string) (url.Values, bool) {
	return envelope.ParseMessagingMetadata(ref)
}

func spiMessage(e *envelope.Envelope) spi.AgentMessage {
	attention := envelope.AttentionFor(e)
	msg := spi.AgentMessage{
		Mentions: attention.Mentions, Responders: attention.Responders,
		ID: e.ID, From: e.From, To: e.To, Room: e.Room, Timestamp: e.TS,
		Subject: e.Subject, Body: e.Body, Needs: e.Needs, Marker: e.Marker,
		ConversationID: e.Thread,
	}
	if e.ReplyTo != nil {
		msg.ReplyTo = *e.ReplyTo
	}
	sent, _ := time.Parse(time.RFC3339Nano, e.TS)
	if e.TTL != nil && *e.TTL > 0 && *e.TTL <= float64(math.MaxInt64/int64(time.Second)) {
		seconds := math.Ceil(*e.TTL)
		msg.TTLSeconds = &seconds
		if !sent.IsZero() {
			msg.Deadline = sent.Add(time.Duration(*e.TTL * float64(time.Second))).UTC().Format(time.RFC3339Nano)
		}
	}
	for _, ref := range e.Refs {
		if envelope.IsAttentionRef(ref) {
			continue
		}
		values, ok := parseMetadata(ref)
		if !ok {
			msg.Refs = append(msg.Refs, ref)
			continue
		}
		if corr := values.Get("correlation"); corr != "" {
			msg.CorrelationID = &corr
		}
		msg.SubmissionID = values.Get("submission")
		if due, err := time.Parse(time.RFC3339Nano, values.Get("deadline")); err == nil {
			if expiry, err := time.Parse(time.RFC3339Nano, msg.Deadline); err == nil && due.Before(expiry) {
				msg.Deadline = due.UTC().Format(time.RFC3339Nano)
			}
		}
	}
	return msg
}

// Carry correlation into a native CLI/MCP reply too. Parent submission IDs,
// deadlines and references are private to that submission.
func inheritCorrelation(parent *envelope.Envelope, refs []string) []string {
	if slices.ContainsFunc(refs, func(ref string) bool { return strings.HasPrefix(ref, spiReference) }) {
		return refs
	}
	if msg := spiMessage(parent); msg.CorrelationID != nil {
		return append(slices.Clone(refs), spiReference+"correlation="+url.QueryEscape(*msg.CorrelationID))
	}
	return refs
}
