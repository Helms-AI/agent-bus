package extensions

import (
	"encoding/json"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// EventProjection selects the event fields a subprocess tap receives.
// An omitted projection keeps the original scrubbed event contract.
type EventProjection string

const ProjectionMetrics EventProjection = "metrics"

// UnmarshalJSON distinguishes an omitted projection from explicit null or "".
func (p *EventProjection) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || EventProjection(value) != ProjectionMetrics {
		return buserr.New("bad_package", "extension projection must be metrics when specified")
	}
	*p = ProjectionMetrics
	return nil
}

func (p EventProjection) validFor(mode string) bool {
	return p == "" || p == ProjectionMetrics && mode == ModeTap
}

// Form the allowlist at the last hop, after filtering, loop checks and deduplication.
// Never marshal even an empty canonical envelope here: it includes routing fields.
type metricsEvent struct {
	Kind     string           `json:"kind"`
	TS       string           `json:"ts,omitempty"`
	Seq      *uint64          `json:"seq,omitempty"`
	Envelope *metricsEnvelope `json:"envelope,omitempty"`
}

type metricsEnvelope struct {
	ID      string  `json:"id"`
	ReplyTo *string `json:"reply_to"`
	Needs   string  `json:"needs"`
	Marker  string  `json:"marker"`
	TS      string  `json:"ts"`
	IsRoom  bool    `json:"is_room"`
}

type subprocessEvent interface{ subprocessPayload() }

func (BackboneEvent) subprocessPayload() {}
func (metricsEvent) subprocessPayload()  {}

type eventParams struct {
	Event subprocessEvent `json:"event"`
}

type batchParams struct {
	Events []subprocessEvent `json:"events"`
}

func (s *SubprocessExtension) eventPayload(ev BackboneEvent) subprocessEvent {
	if s.projection == "" {
		return ScrubEvent(ev)
	}
	out := metricsEvent{Kind: ev.Kind, TS: ev.TS, Seq: ev.Seq}
	if env := ev.Envelope; ev.Kind == "post" && env != nil {
		out.Envelope = &metricsEnvelope{
			ID: env.ID, ReplyTo: env.ReplyTo, Needs: env.Needs,
			Marker: env.Marker, TS: env.TS, IsRoom: env.Room != nil && *env.Room != "",
		}
	}
	return out
}
