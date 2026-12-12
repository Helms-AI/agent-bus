package envelope

import (
	"net/url"
	"slices"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/errors"
)

// Attention is a signed room post's personal notification and answer lists.
// Neither list changes delivery, permissions, or the signed body.
type Attention struct {
	Mentions   []string `json:"mentions"`
	Responders []string `json:"responders"`
}

const (
	MaxAttention       = 12
	attentionNamespace = "urn:agent-bus:attention:"
	attentionV1        = attentionNamespace + "v1?"
)

func (e *Envelope) IsBroadcast() bool {
	return e != nil && e.Room != nil && *e.Room != "" && e.To == *e.Room
}

func IsAttentionRef(ref string) bool {
	return strings.HasPrefix(ref, attentionNamespace)
}

func (a Attention) Reference() string {
	return attentionV1 + url.Values{"mention": a.Mentions, "responder": a.Responders}.Encode()
}

func validTargets(names []string) bool {
	if len(names) > MaxAttention {
		return false
	}
	for i, name := range names {
		if !AgentRe.MatchString(name) || (i > 0 && names[i-1] >= name) {
			return false
		}
	}
	return true
}

// ParseAttention rejects malformed, duplicated or noncanonical metadata.
// Callers must verify session_auth before trusting this projection.
func ParseAttention(e *Envelope) (Attention, error) {
	var a Attention
	if e == nil {
		return a, nil
	}
	for _, ref := range e.Refs {
		if !IsAttentionRef(ref) {
			continue
		}
		raw, ok := strings.CutPrefix(ref, attentionV1)
		if !ok || len(ref) > MaxRefLength || !e.IsBroadcast() || len(a.Mentions) != 0 {
			return Attention{}, errors.New("bad_metadata", "expected a single room attention reference")
		}
		values, err := url.ParseQuery(raw)
		a = Attention{Mentions: values["mention"], Responders: values["responder"]}
		if err != nil || len(a.Mentions) == 0 || !validTargets(a.Mentions) || !validTargets(a.Responders) ||
			slices.Contains(a.Mentions, e.From) || a.Reference() != ref || (len(a.Responders) > 0 && e.Needs != "answer") || (len(a.Responders) == 0 && e.Needs != "none") {
			return Attention{}, errors.New("bad_metadata", "invalid room attention reference")
		}
		for _, responder := range a.Responders {
			if !slices.Contains(a.Mentions, responder) {
				return Attention{}, errors.New("bad_metadata", "responder must be a mention recipient")
			}
		}
	}
	return a, nil
}

func AttentionFor(e *Envelope) Attention {
	a, _ := ParseAttention(e)
	return a
}
