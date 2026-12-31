package mcp

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/router"
)

type roomUpdateRequest struct {
	Room  string `json:"room"`
	After string `json:"after"`
	Limit int    `json:"limit"`
}

type roomUpdateMember struct {
	Address string `json:"address"`
	Status  string `json:"status"`
}

// Flatten the admitted envelope just as inbox does. Clients never receive
// authority journal rows, unsigned events, or another participant's mailbox.
type roomUpdatePost struct {
	*envelope.Envelope
	Cursor            string   `json:"cursor"`
	Adapter           string   `json:"adapter"`
	Kind              string   `json:"kind"`
	Held              bool     `json:"held"`
	Handled           bool     `json:"handled"`
	SignatureVerified bool     `json:"signature_verified"`
	Mentioned         bool     `json:"mentioned,omitempty"`
	ReplyRequested    bool     `json:"reply_requested,omitempty"`
	Mentions          []string `json:"mentions,omitempty"`
	Responders        []string `json:"responders,omitempty"`
}

type roomUpdatePage struct {
	Room    string             `json:"room"`
	Cursor  string             `json:"cursor"`
	Reset   bool               `json:"reset"`
	Members []roomUpdateMember `json:"members"`
	Posts   []roomUpdatePost   `json:"posts"`
}

type roomUpdateResponse struct {
	Page roomUpdatePage
	Err  error
}
type roomUpdateCall struct {
	Ctx      context.Context
	Input    roomUpdateRequest
	Response chan roomUpdateResponse
}

// A feed belongs to one live authenticated inbox. Requests and polls are
// serialized by its owning goroutine. There is no new broker login per hint.
type roomFeed struct {
	ctx       context.Context
	env       map[string]string
	requests  chan roomUpdateCall
	transport *bus.Context
}

type roomFeedKey struct{}

func (m *subManager) bindRoomFeed(ctx context.Context, env map[string]string) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.feed == nil || m.feed.ctx.Err() != nil || !maps.Equal(m.feed.env, env) {
		return ctx
	}
	return context.WithValue(ctx, roomFeedKey{}, m.feed)
}

func validPosition(value string) bool {
	id, err := strconv.ParseUint(value, 10, 64)
	return err == nil && natsutil.CursorFor(id) == value
}

func registerRoomUpdates(reg *ToolRegistry) {
	limit := intProp("Maximum posts before a fresh snapshot is required.")
	limit["maximum"] = adapters.MaxRoomHistoryLimit
	registerTypedTool(reg, ToolDef{
		Name:        "room_updates",
		Description: "Read the next verified posts for a joined room from this connection's subscribed NATS inbox. Use the latest inbox cursor. A reset requires a fresh inbox snapshot. Never marks messages read.",
		InputSchema: objSchema(map[string]any{
			"room":  strProp("Joined room.", map[string]any{"pattern": envelope.RoomRe.String()}),
			"after": strProp("Last applied JetStream cursor, or empty for an empty room.", map[string]any{"pattern": "^([0-9]{16,20})?$"}),
			"limit": limit,
		}, "room", "after", "limit"),
		Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": true},
	}, func(ctx context.Context, _ map[string]string, in roomUpdateRequest) (roomUpdatePage, error) {
		if in.After == "" {
			in.After = natsutil.CursorFor(0)
		}
		if !validPosition(in.After) || in.Limit < 1 || in.Limit > adapters.MaxRoomHistoryLimit || !envelope.RoomRe.MatchString(in.Room) {
			return roomUpdatePage{}, buserr.New("usage", "invalid room update request")
		}
		feed, ok := ctx.Value(roomFeedKey{}).(*roomFeed)
		if !ok || feed.ctx.Err() != nil {
			return roomUpdatePage{}, buserr.New("forbidden", "a live bound inbox subscription is required")
		}
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		stop := context.AfterFunc(feed.ctx, cancel)
		defer stop()
		response := make(chan roomUpdateResponse, 1)
		select {
		case feed.requests <- roomUpdateCall{read, in, response}:
		case <-read.Done():
			return roomUpdatePage{}, read.Err()
		}
		select {
		case result := <-response:
			if err := feed.ctx.Err(); err != nil {
				return roomUpdatePage{}, err
			}
			if err := read.Err(); err != nil {
				return roomUpdatePage{}, err
			}
			return result.Page, result.Err
		case <-read.Done():
			return roomUpdatePage{}, read.Err()
		}
	})
}

func supportsRoomUpdates(bc *bus.Context) bool {
	if bc.Router == nil || !personalMailbox(bc) || !slices.Equal(bc.Router.Routes, []string{"nats"}) {
		return false
	}
	ad := bc.Router.Adapters["nats"]
	_, ok := ad.(adapters.RoomCapable)
	return ok && ad.Type() == "nats" && ad.Capabilities().Rooms
}

func readRoomUpdates(ctx context.Context, bc *bus.Context, in roomUpdateRequest) (roomUpdatePage, error) {
	if !supportsRoomUpdates(bc) || bc.Protocol == nil {
		return roomUpdatePage{}, buserr.New("forbidden", "room subscription unavailable")
	}
	if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
		return roomUpdatePage{}, err
	}
	if paused, err := bc.State.IsPaused(ctx, "nats"); err != nil || paused {
		return roomUpdatePage{}, buserr.New("unavailable", "room transport paused or unavailable")
	}
	room := in.Room
	batch, err := bc.Router.Receive(ctx, router.ReceiveFilter{
		After: map[string]string{"nats": in.After}, Room: &room, DryRun: true, IncludeHandled: true,
		WatchLimit: in.Limit,
	})
	if err != nil {
		return roomUpdatePage{}, err
	}
	if len(batch.Errors) != 0 {
		return roomUpdatePage{}, buserr.New("network", "incomplete mailbox read")
	}
	// Even an empty page must pass the live authority check. Never authorize a
	// cached row from an earlier membership or an archived room.
	source := bc.Router.Adapters["nats"].(adapters.RoomCapable)
	visible, err := source.VisibleRoom(ctx, room)
	if err != nil || visible == nil || visible.Name != room || visible.State != "open" {
		return roomUpdatePage{}, buserr.New("forbidden", "room unavailable")
	}
	members, err := source.Members(ctx, room)
	if err != nil {
		return roomUpdatePage{}, err
	}
	if !personalMailbox(bc) || ctx.Err() != nil {
		return roomUpdatePage{}, buserr.New("forbidden", "inbox subscription expired")
	}
	return makeRoomUpdatePage(in, bc.Router.Self, members, batch)
}

func makeRoomUpdatePage(in roomUpdateRequest, self string, members []adapters.RoomMember, batch *router.ReceiveResult) (roomUpdatePage, error) {
	page := roomUpdatePage{Room: in.Room, Cursor: in.After, Posts: []roomUpdatePost{}}
	joined := false
	for _, member := range members {
		if member.Address == self && member.Status == "member" {
			joined = true
		}
		page.Members = append(page.Members, roomUpdateMember{member.Address, member.Status})
	}
	if !joined {
		return roomUpdatePage{}, buserr.New("not_member", "not a member of this room")
	}
	reset := roomUpdatePage{Room: in.Room, Cursor: in.After, Reset: true, Posts: []roomUpdatePost{}, Members: page.Members}
	if batch.WatchOverflow || len(batch.Messages) > in.Limit || len(batch.Errors) > 0 || len(batch.Rejected) > 0 {
		return reset, nil
	}
	// The normal inbox strategy ranks by priority. Deltas always use journal order.
	rows := slices.Clone(batch.Messages)
	slices.SortFunc(rows, func(a, b router.InboxItem) int { return comparePosition(a.Cursor, b.Cursor) })
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		e := row.Envelope
		if e == nil || e.Room == nil || *e.Room != in.Room || e.ID == "" || seen[e.ID] || row.Adapter != "nats" || row.Held || !row.SignatureVerified || !validPosition(row.Cursor) || comparePosition(row.Cursor, page.Cursor) <= 0 {
			return reset, nil
		}
		seen[e.ID] = true
		a := row.Attention()
		page.Posts = append(page.Posts, roomUpdatePost{Envelope: e, Adapter: row.Adapter, Cursor: row.Cursor, Kind: row.Kind, Handled: row.Handled, SignatureVerified: true, Mentioned: row.Mentioned, ReplyRequested: row.ReplyRequested, Mentions: a.Mentions, Responders: a.Responders})
		page.Cursor = row.Cursor
	}
	end := batch.WatchAfter["nats"]
	if (len(rows) > 0 || end != "") && end != page.Cursor {
		return reset, nil
	}
	return page, nil
}
func comparePosition(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}
