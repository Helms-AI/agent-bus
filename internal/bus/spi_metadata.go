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

// The v1 signing tuple covers refs on every transport. A single scoped URI
// carries extension metadata without changing signed protocol schemas or
// smuggling metadata into the human-readable body. It conveys no authority.
const spiReference = "urn:agent-bus:spi:v1?"

func metadataRefs(p spi.MessagingSendParams, now time.Time) ([]string, *float64, error) {
	for _, ref := range p.Refs {
		if strings.HasPrefix(ref, spiReference) {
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

// Do not treat arbitrary native references as SPI state. Only accept known,
// canonical values from a versioned URI. Other references pass through intact.
func parseMetadata(ref string) (url.Values, bool) {
	raw, ok := strings.CutPrefix(ref, spiReference)
	if !ok || raw == "" {
		return nil, false
	}
	values, err := url.ParseQuery(raw)
	if err != nil || raw != values.Encode() {
		return nil, false
	}
	for name, fields := range values {
		if len(fields) != 1 {
			return nil, false
		}
		switch name {
		case "correlation", "submission":
			if !envelope.IDRe.MatchString(fields[0]) {
				return nil, false
			}
		case "deadline":
			if _, err := time.Parse(time.RFC3339Nano, fields[0]); err != nil {
				return nil, false
			}
		case "ttl":
			if ttl, err := strconv.ParseUint(fields[0], 10, 64); err != nil || ttl == 0 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return values, true
}

func spiMessage(e *envelope.Envelope) spi.AgentMessage {
	msg := spi.AgentMessage{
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
