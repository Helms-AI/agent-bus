package router

import (
	"encoding/json"
	"slices"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
)

// A named JSON document gives the outbox the same canonical input before
// and after persistence, including pointer fields such as room and reply_to.
type submissionIntent struct {
	From       string   `json:"from"`
	To         string   `json:"to"`
	Room       *string  `json:"room"`
	Thread     string   `json:"thread"`
	Marker     string   `json:"marker"`
	Subject    string   `json:"subject"`
	Body       string   `json:"body"`
	ReplyTo    *string  `json:"reply_to"`
	Needs      string   `json:"needs"`
	Refs       []string `json:"refs"`
	Mentions   []string `json:"mentions,omitempty"`
	Responders []string `json:"responders,omitempty"`
	// MentionAddresses is omitted when empty, so older digests still match.
	MentionAddresses []string `json:"mention_addresses,omitempty"`
	TTL              *float64 `json:"ttl,omitempty"`
}

func newIntent(req SendRequest, env *envelope.Envelope) submissionIntent {
	intent := submissionIntent{
		From: req.From, To: env.To, Room: env.Room, Thread: env.Thread,
		Marker: env.Marker, Subject: env.Subject, Body: req.Body,
		ReplyTo: env.ReplyTo, Needs: env.Needs, Refs: append([]string{}, env.Refs...),
		Mentions: req.Mentions, Responders: req.Responders, MentionAddresses: req.MentionAddresses,
	}
	// A deadline's remaining lifetime changes on replay. The absolute
	// deadline and any explicitly supplied SPI lifetime are in signed refs.
	if !slices.ContainsFunc(env.Refs, func(ref string) bool {
		values, ok := envelope.ParseMessagingMetadata(ref)
		return ok && values.Get("deadline") != ""
	}) {
		intent.TTL = req.TTL
	}
	return intent
}

func sameValue[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

// Older Go outboxes hashed string pointers as null and omitted TTL. Check
// those fields against the original envelope before matching a legacy digest.
func (i submissionIntent) forRecord(original *envelope.Envelope, signature string) submissionIntent {
	if original == nil || signature == "" || len(envelope.AttentionFor(original).Mentions) > 0 ||
		!sameValue(i.Room, original.Room) || !sameValue(i.ReplyTo, original.ReplyTo) ||
		(i.TTL != nil && !sameValue(i.TTL, original.TTL)) {
		return i
	}
	legacy := i
	legacy.Room, legacy.ReplyTo, legacy.TTL = nil, nil, nil
	if data, err := canonical.Bytes(legacy, false); err == nil && crypto.SHA256Hex(data) == signature {
		return legacy
	}
	return i
}

// The journal stores both the original wire envelope and the caller's input.
func storedIntent(record map[string]any, env *envelope.Envelope) (submissionIntent, error) {
	var intent submissionIntent
	raw, err := json.Marshal(record["input"])
	if err != nil {
		return intent, err
	}
	if err := json.Unmarshal(raw, &intent); err != nil {
		return intent, err
	}
	signature, _ := record["signature"].(string)
	return intent.forRecord(env, signature), nil
}
