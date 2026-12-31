package mcp

import (
	"context"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// Borrow only a connection. Each command keeps its original open mode,
// including no enrollment or renewal for confirmation reads.
func roomSessionOptions(ctx context.Context, cwd string, env map[string]string) (context.Context, bus.OpenOptions, func()) {
	opts := bus.OpenOptions{CWD: cwd, Env: env}
	feed, _ := ctx.Value(roomFeedKey{}).(*roomFeed)
	if feed == nil || feed.transport == nil {
		return ctx, opts, func() {}
	}
	opts.SessionTransport = feed.transport
	read, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(feed.ctx, cancel)
	return read, opts, func() { stop(); cancel() }
}

func registerRoomSubmissionStatus(reg *ToolRegistry, opts ServerOptions, addresses map[string]any) {
	registerTypedTool(reg, ToolDef{
		Name:        "room_sent",
		Description: "Read your verified broadcast notes from the newest authorized JetStream room history page. Excludes replies, direct messages and notes from other sessions. Never sends a message.",
		InputSchema: objSchema(map[string]any{
			"room":  strProp("Exact joined room name."),
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": adapters.MaxRoomHistoryLimit, "description": "Maximum history rows to examine."},
		}, "room", "limit"),
		Annotations: map[string]any{"readOnlyHint": true},
	}, func(ctx context.Context, env map[string]string, query router.SentRoomQuery) (router.SentRoomPage, error) {
		read, open, closeRead := roomSessionOptions(ctx, opts.CWD, env)
		defer closeRead()
		return bus.RoomSent(read, open, query)
	})
	registerTypedTool(reg, ToolDef{
		Name:        "room_submission_status",
		Description: "Check whether your exact room note was committed. Supply its original send arguments. Returns the original receipt only when confirmed. Never resends the note.",
		InputSchema: objSchema(map[string]any{
			"room":              strProp("Original room name."),
			"to":                strProp("Same room name as room."),
			"marker":            strProp("Original note marker.", map[string]any{"enum": []string{"PROGRESS", "NOTE"}}),
			"subject":           strProp("Original subject."),
			"body":              strProp("Original note body."),
			"needs":             strProp("Room notes require none.", map[string]any{"enum": []string{"none"}}),
			"submission_id":     strProp("Exact submission ID from send.", map[string]any{"pattern": state.SafeKeyRe.String()}),
			"mention_addresses": addresses,
		}, "room", "to", "marker", "subject", "body", "needs", "submission_id"),
		Annotations: map[string]any{"readOnlyHint": true},
	}, func(ctx context.Context, env map[string]string, note router.RoomNoteSubmission) (bus.ConfirmedRoomNote, error) {
		read, open, closeRead := roomSessionOptions(ctx, opts.CWD, env)
		defer closeRead()
		return bus.RoomSubmissionStatus(read, open, note)
	})
}
