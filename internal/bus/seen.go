package bus

import (
	"context"
	"time"

	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/router"
)

// RecordReads adds a best-effort receipt for verified full room messages. Only
// callers that actually consume content may invoke this. Never publish the ID
// of a direct message, even when it carries a room for conversational context.
func (c *Context) RecordReads(ctx context.Context, items []router.InboxItem) {
	if c.Identity == nil || c.Identity.Presence == identity.PresenceViewing || c.Config == nil || c.Router == nil || c.Env["AGENT_BUS_AUTO_SEEN"] == "0" {
		return
	}
	if c.State != nil {
		if paused, err := c.State.IsPaused(ctx, "ALL"); err != nil || paused {
			return
		}
	}
	actor, _, _ := c.reactionActor()
	if actor == "" {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, item := range items {
		e := item.Envelope
		if e == nil || !item.SignatureVerified || item.Held || item.Handled || e.Room == nil || *e.Room == "" || (e.To != *e.Room && e.To != "room:"+*e.Room) || e.From == actor || e.From == c.Endpoint || e.From == c.Router.Self {
			continue
		}
		if bounded.Err() != nil {
			return
		}
		if _, err := c.applyReaction(bounded, "eyes", e.ID, *e.Room, e.Thread, true); err != nil {
			continue
		}
	}
}
