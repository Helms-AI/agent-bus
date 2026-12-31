package router

import (
	"context"
	"slices"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

// signed_room_chat is a sibling of agents, never an ordinary registry
// entry. Older readers of a closed registry still deny these senders.
type signedRoomGrant struct {
	room, device string
}

// A scoped sender never falls through to general marker permissions or
// control/enrollment exceptions, even when the grant is malformed.
func (r *Router) signedRoomGrant(from, principal string) (signedRoomGrant, bool) {
	registry, _ := r.RawConfig["registry"].(map[string]any)
	raw, configured := registry["signed_room_chat"]
	if !configured {
		return signedRoomGrant{}, false
	}
	grants, ok := raw.(map[string]any)
	agents, _ := registry["agents"].(map[string]any)
	if !ok || len(agents) == 0 {
		return signedRoomGrant{}, true
	}
	if _, scoped := grants[principal]; scoped && principal != from {
		return signedRoomGrant{}, true
	}
	value, scoped := grants[from]
	if !scoped {
		return signedRoomGrant{}, false
	}
	fields, _ := value.(map[string]any)
	receiver, _ := fields["receiver"].(string)
	room, _ := fields["room"].(string)
	device, _ := fields["device"].(string)
	self, _ := agents[r.Self].(map[string]any)
	_, overlap := agents[from]
	if self == nil || overlap || len(fields) != 3 || receiver != r.Self || !envelope.RoomRe.MatchString(room) || !envelope.Hex64Re.MatchString(device) {
		return signedRoomGrant{}, true
	}
	return signedRoomGrant{room: room, device: device}, true
}

func (grant signedRoomGrant) allows(e *envelope.Envelope) bool {
	return e.IsBroadcast() && e.To == grant.room && (e.Marker == "PROGRESS" || e.Marker == "NOTE") &&
		e.Needs == "none" && e.ReplyTo == nil && e.TTL == nil && e.ProtocolFields == nil &&
		e.Thread == envelope.DefaultThread(e.Subject) && envelope.ParseLine(e.Body) == nil &&
		!slices.ContainsFunc(e.Refs, func(ref string) bool { return !envelope.IsAttentionRef(ref) })
}

// Reuse only the current adapter's successful admission reads. A new wake
// or page must observe departures, room changes and device revocation.
type inboxRoom struct {
	members []adapters.RoomMember
	signers map[string]identity.RoomChatSigner
}

func (room *inboxRoom) joined(address string) bool {
	return slices.ContainsFunc(room.members, func(member adapters.RoomMember) bool {
		return member.Address == address && member.Status == "member"
	})
}

func (r *Router) verifyRoomChat(ctx context.Context, msg InboxItem, grant signedRoomGrant, room *inboxRoom) string {
	ad := r.Adapters[msg.Adapter]
	rc, ok := ad.(adapters.RoomCapable)
	if msg.Adapter != "nats" || !ok || ad.Type() != "nats" || ad.Agent() != r.Self {
		return "not_allowed"
	}
	if msg.Envelope.SessionAuth == nil {
		return "bad_signature"
	}
	if r.Identity == nil || r.Identity.IsViewer() || r.Identity.Mailbox != r.Self || room == nil || ctx.Err() != nil {
		return "verification_unavailable"
	}
	if !room.joined(r.Self) || !room.joined(msg.Envelope.From) {
		return "not_member"
	}
	if room.signers == nil {
		visible, err := rc.VisibleRoom(ctx, grant.room)
		if err != nil || visible == nil {
			return "verification_unavailable"
		}
		if visible.Name != grant.room || !visible.Private || visible.State != "open" {
			return "not_allowed"
		}
		room.signers = make(map[string]identity.RoomChatSigner)
	}
	id := msg.Envelope.SessionAuth.ID
	signer, found := room.signers[id]
	if !found {
		var err error
		signer, err = r.Identity.RoomChatSigner(ctx, id)
		if err != nil {
			return "verification_unavailable"
		}
		room.signers[id] = signer
	}
	if !signer.Verify(msg.Envelope, grant.device) {
		return "bad_signature"
	}
	return ""
}
