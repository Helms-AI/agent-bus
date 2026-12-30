package router

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/plainenglish"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// RoomNoteSubmission carries only the original user inputs. The current
// authenticated session determines the sender and the mailbox to read.
type RoomNoteSubmission struct {
	Room             string   `json:"room"`
	To               string   `json:"to"`
	Marker           string   `json:"marker"`
	Subject          string   `json:"subject"`
	Body             string   `json:"body"`
	Needs            string   `json:"needs"`
	SubmissionID     string   `json:"submission_id"`
	MentionAddresses []string `json:"mention_addresses,omitempty"`
}

type submittedNote struct {
	Key       string           `json:"key"`
	Signature string           `json:"signature"`
	Input     submissionIntent `json:"input"`
	Routes    []string         `json:"routes"`
	Envelope  struct {
		ID         string             `json:"id"`
		From       string             `json:"from"`
		To         string             `json:"to"`
		Marker     string             `json:"marker"`
		Recipients []string           `json:"recipients"`
		Message    *envelope.Envelope `json:"envelope"`
	} `json:"envelope"`
	Destinations map[string]struct {
		OK        bool     `json:"ok"`
		ID        string   `json:"id"`
		Ref       string   `json:"ref"`
		Delivered []string `json:"delivered"`
	} `json:"destinations"`
}

func (r *Router) matchesRoomNote(note RoomNoteSubmission, saved *submittedNote) bool {
	post := saved.Envelope.Message
	if post == nil || post.SessionAuth == nil || post.SessionAuth.ID != r.Identity.ID ||
		post.From != r.Self || post.ID != saved.Envelope.ID || post.From != saved.Envelope.From ||
		post.Marker != saved.Envelope.Marker || post.To != saved.Envelope.To || post.To != note.Room ||
		!post.IsBroadcast() || post.ReplyTo != nil || post.TTL != nil || post.ProtocolFields != nil ||
		post.Marker != note.Marker || post.Needs != note.Needs || envelope.Validate(post) != nil ||
		!r.Identity.VerifyEnvelope(post) {
		return false
	}
	subject, body := note.Subject, note.Body
	if plainenglish.ShouldEnforce(note.Marker, false, false, r.isOperatorSender()) && r.plainLanguagePolicy().Mode != plainenglish.ModeOff {
		subject = plainenglish.FormatSubject(subject)
		body = plainenglish.FormatBody(body)
	}
	if post.Subject != subject || post.Body != body || post.Thread != envelope.DefaultThread(subject) ||
		slices.ContainsFunc(post.Refs, func(ref string) bool { return !envelope.IsAttentionRef(ref) }) {
		return false
	}
	// Reuse Send's exact canonical input, including the original unformatted
	// body, typed mentions and bound attention. Never resolve a handle again.
	intent := newIntent(SendRequest{Body: note.Body, MentionAddresses: note.MentionAddresses}, post)
	for _, candidate := range []submissionIntent{intent, saved.Input} {
		data, err := canonical.Bytes(candidate, false)
		if err != nil || crypto.SHA256Hex(data) != saved.Signature {
			return false
		}
	}
	return true
}

func (r *Router) roomReceipt(ctx context.Context, route string, saved *submittedNote) *adapters.SendReceipt {
	ad := r.Adapters[route]
	room, ok := ad.(adapters.RoomCapable)
	if !ok || !ad.Capabilities().Rooms || ad.Agent() != r.Self {
		return nil
	}
	if paused, err := r.State.IsPaused(ctx, route); err != nil || paused {
		return nil
	}
	post := saved.Envelope.Message
	if !r.joinedOpenRoom(ctx, room, post.To) {
		return nil
	}
	var ref string
	switch ad.Type() {
	case "local":
		ref = "local:" + r.Self + "/" + post.ID
	case "nats":
		configs, _ := r.RawConfig["adapters"].(map[string]any)
		config, _ := configs[route].(map[string]any)
		ns, err := natsutil.ValidateNamespace(natsutil.ClientConfigFromMap(config).Namespace)
		if config == nil || err != nil {
			return nil
		}
		ref = "nats:" + ns + "/" + post.ID
	default:
		return nil
	}
	receipt := saved.Destinations[route]
	if !receipt.OK {
		// JetStream commits the audience and post in the same journal entry.
		// The filesystem writes its room log before writing recipients, so
		// that log alone cannot establish a successful delivery.
		if ad.Type() != "nats" || !r.committedRoomPost(ctx, ad, post) || !r.joinedOpenRoom(ctx, room, post.To) {
			return nil
		}
		receipt.Delivered = saved.Envelope.Recipients
	} else if receipt.Ref != ref || receipt.ID != post.ID || !slices.Equal(receipt.Delivered, saved.Envelope.Recipients) {
		return nil
	}
	return &adapters.SendReceipt{Adapter: route, ID: post.ID, Ref: ref, Delivered: receipt.Delivered}
}

func (r *Router) joinedOpenRoom(ctx context.Context, room adapters.RoomCapable, name string) bool {
	visible, err := room.VisibleRoom(ctx, name)
	if err != nil || visible == nil || visible.Name != name || visible.State != "open" {
		return false
	}
	members, err := room.Members(ctx, name)
	return err == nil && slices.ContainsFunc(members, func(member adapters.RoomMember) bool {
		return member.Address == r.Self && member.Status == "member"
	})
}

// Search a bounded number of recent pages on the exact same authority.
// A matching body, a prefix or a cursor alone cannot confirm a send.
func (r *Router) committedRoomPost(ctx context.Context, ad adapters.Adapter, post *envelope.Envelope) bool {
	history, ok := ad.(adapters.RoomHistoryCapable)
	if !ok {
		return false
	}
	query := adapters.RoomHistoryQuery{Room: post.To, Limit: adapters.MaxRoomHistoryLimit}
	for range 4 {
		if ctx.Err() != nil {
			return false
		}
		page, err := history.RoomHistory(ctx, query)
		if err != nil || page == nil || page.Room != query.Room {
			return false
		}
		for _, row := range page.Rows {
			item := row.Envelope
			if item == nil || item.ID != post.ID {
				continue
			}
			return item.From == r.Self && item.To == query.Room && item.IsBroadcast() &&
				item.SessionAuth != nil && *item.SessionAuth == *post.SessionAuth &&
				r.Identity.VerifyEnvelope(item)
		}
		if !page.HasMore || page.NextBefore == 0 || query.BeforeSeq > 0 && page.NextBefore >= query.BeforeSeq {
			return false
		}
		query.BeforeSeq = page.NextBefore
	}
	return false
}

// RoomSubmissionStatus only reads the signed outbox record and current
// membership. Every original route must still match and confirm delivery.
func (r *Router) RoomSubmissionStatus(ctx context.Context, note RoomNoteSubmission) (*SendResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if note.Room != note.To || !envelope.RoomRe.MatchString(note.Room) || !state.SafeKeyRe.MatchString(note.SubmissionID) ||
		(note.Marker != "PROGRESS" && note.Marker != "NOTE") || note.Needs != "none" || len(note.MentionAddresses) > envelope.MaxAttention {
		return nil, errors.New("usage", "provide the exact original room note and submission ID")
	}
	unavailable := errors.New("not_found", "room submission is unconfirmed")
	if r.Identity == nil || r.Identity.IsViewer() || r.Identity.LeaseRemaining() <= 0 || r.Self == "" || r.State == nil || !r.maySend(r.Self, note.Marker) {
		return nil, unavailable
	}
	record, err := r.State.Outbox(r.Self).Get(ctx, note.SubmissionID)
	if err != nil || record == nil {
		return nil, unavailable
	}
	var saved submittedNote
	data, err := json.Marshal(record)
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Key != note.SubmissionID || len(saved.Routes) == 0 ||
		!slices.Equal(saved.Routes, r.effectiveRoutes()) || !r.matchesRoomNote(note, &saved) {
		return nil, unavailable
	}
	result := &SendResult{Envelope: saved.Envelope.Message}
	for _, route := range saved.Routes {
		receipt := r.roomReceipt(ctx, route, &saved)
		if receipt == nil {
			return nil, unavailable
		}
		result.Receipts = append(result.Receipts, receipt)
	}
	if ctx.Err() != nil || r.Identity.LeaseRemaining() <= 0 {
		return nil, unavailable
	}
	return result, nil
}

// SentRoomQuery limits the current history page before filtering. A room
// with recent traffic from other senders can legitimately return no notes.
type SentRoomQuery struct {
	Room  string `json:"room"`
	Limit int    `json:"limit"`
}

type SentRoomPost struct {
	*envelope.Envelope
	Adapter           string `json:"adapter"`
	Cursor            string `json:"cursor"`
	SignatureVerified bool   `json:"signature_verified"`
	Held              bool   `json:"held"`
}

type SentRoomPage struct {
	Room  string         `json:"room"`
	Posts []SentRoomPost `json:"posts"`
}

type sentRoomAuthority interface {
	adapters.Adapter
	adapters.RoomCapable
	adapters.RoomHistoryCapable
}

func (r *Router) canReadSent(ctx context.Context, room sentRoomAuthority, name string) bool {
	if ctx.Err() != nil || r.Identity == nil || r.Identity.IsViewer() || r.Identity.LeaseRemaining() <= 0 ||
		r.Self == "" || r.State == nil || r.Protocol == nil || room.Type() != "nats" || room.Agent() != r.Self ||
		!room.Capabilities().Rooms || !slices.Equal(r.effectiveRoutes(), []string{"nats"}) {
		return false
	}
	paused, err := r.State.IsPaused(ctx, "nats")
	return err == nil && !paused && r.joinedOpenRoom(ctx, room, name) && ctx.Err() == nil && r.Identity.LeaseRemaining() > 0
}

func (r *Router) ownRoomNote(ctx context.Context, name string, row adapters.HistoryRow) bool {
	e := row.Envelope
	if e == nil || e.From != r.Self || e.SessionAuth == nil || e.SessionAuth.ID != r.Identity.ID || e.To != name ||
		!e.IsBroadcast() || e.ReplyTo != nil || e.Needs != "none" || (e.Marker != "PROGRESS" && e.Marker != "NOTE") ||
		e.TTL != nil || e.ProtocolFields != nil || slices.ContainsFunc(e.Refs, func(ref string) bool { return !envelope.IsAttentionRef(ref) }) {
		return false
	}
	// The same signature, registry, secret scan and protocol checks used for
	// inbox admission apply here without touching handled state or cursors.
	item := InboxItem{Adapter: "nats", Cursor: row.Cursor, Envelope: e}
	if r.Notifications.isHeldByQuietHours(item) {
		return false
	}
	accepted := false
	_, err := r.InboundPipeline.Execute(ctx, map[string]any{"message": item}, func(context.Context, map[string]any) (map[string]any, error) {
		accepted = true
		return nil, nil
	})
	return err == nil && accepted
}

// RoomSent recovers a sender's own room notes even after the local draft
// and receipt are gone. Never inspect another mailbox or an archived log.
func (r *Router) RoomSent(ctx context.Context, query SentRoomQuery) (SentRoomPage, error) {
	var empty SentRoomPage
	if !envelope.RoomRe.MatchString(query.Room) || query.Limit < 1 || query.Limit > adapters.MaxRoomHistoryLimit {
		return empty, errors.New("usage", "provide a room and a limit from 1 to 100")
	}
	unavailable := errors.New("forbidden", "sent room notes unavailable")
	room, ok := r.Adapters["nats"].(sentRoomAuthority)
	if !ok || !r.canReadSent(ctx, room, query.Room) {
		return empty, unavailable
	}
	page, err := room.RoomHistory(ctx, adapters.RoomHistoryQuery{Room: query.Room, Limit: query.Limit})
	if err != nil || page == nil || page.Room != query.Room || len(page.Rows) > query.Limit {
		return empty, unavailable
	}
	result := SentRoomPage{Room: query.Room, Posts: make([]SentRoomPost, 0, len(page.Rows))}
	var previous uint64
	for _, row := range page.Rows {
		if row.Seq <= previous || row.Cursor != natsutil.CursorFor(row.Seq) {
			return empty, unavailable
		}
		previous = row.Seq
		if r.ownRoomNote(ctx, query.Room, row) {
			result.Posts = append(result.Posts, SentRoomPost{Envelope: row.Envelope, Adapter: "nats", Cursor: row.Cursor, SignatureVerified: true})
		}
	}
	if !r.canReadSent(ctx, room, query.Room) {
		return empty, unavailable
	}
	return result, nil
}
