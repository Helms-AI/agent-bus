package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/router"
)

func cmdRoom(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) error {
	if len(rest) == 0 {
		return buserr.New("usage", "usage: agent-bus room <list|show|create|update|invite|join|history|leave|members|viewers|archive|sync> ...")
	}
	sub := rest[0]
	args := rest[1:]

	readOnly := sub == "list" || sub == "show" || sub == "info" || sub == "members" || sub == "viewers" || sub == "history"
	bc, err := rt.openBus(ctx, flags, readOnly, true, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()

	switch sub {
	case "list":
		res, err := bc.Router.Rooms.ListRooms(ctx, router.ListRoomsOptions{
			State: flags.Str("state"),
			Idle:  flags.Bool("idle"),
		})
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("%d room(s)", len(res)))
		return nil

	case "show", "info":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room show <room>")
		}
		res, err := bc.Router.Rooms.ShowRoom(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("room %s", name))
		return nil

	case "create":
		name := flags.Str("name")
		if name == "" {
			name = flags.Str("room")
		}
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room create <name> [--purpose TEXT] [--subject TEXT] [--private|--no-private] [--ref URI]")
		}
		var subPtr *string
		if s := flags.Str("subject"); s != "" {
			subPtr = &s
		}
		var privOverride *bool
		if flags.Has("private") {
			b := flags.Bool("private")
			privOverride = &b
		} else if flags.Bool("public") {
			b := false
			privOverride = &b
		}
		var replayOnJoin *int
		if flags.Has("replay-on-join") {
			v, perr := strconv.Atoi(strings.TrimSpace(flags.Str("replay-on-join")))
			if perr != nil || v < 0 || v > adapters.MaxRoomHistoryLimit {
				return buserr.New("bad_limit", fmt.Sprintf("--replay-on-join must be an integer between 0 and %d", adapters.MaxRoomHistoryLimit))
			}
			replayOnJoin = &v
		}
		res, err := bc.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
			Name:         name,
			Purpose:      flags.Str("purpose"),
			Subject:      subPtr,
			Refs:         flags.Strs("ref"),
			ReplayOnJoin: replayOnJoin,
		}, privOverride)
		if err != nil {
			return err
		}
		inviteTargets := flags.CSV("invite")
		if len(inviteTargets) > 0 {
			_, _ = bc.Router.Rooms.Invite(ctx, res.Room.Name, inviteTargets)
		}
		payload := bus.RoomCreatePayload(res, false)
		rt.print(flags, payload, fmt.Sprintf("room %s (created=%v)", res.Room.Name, res.Created))
		return nil

	case "update":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room update <name> [--purpose TEXT] [--subject TEXT] [--ref URI]")
		}
		in := adapters.UpdateRoomInput{Name: name}
		if flags.Has("purpose") {
			p := flags.Str("purpose")
			in.Purpose = &p
		}
		if flags.Has("subject") {
			s := flags.Str("subject")
			in.Subject = &s
		}
		if flags.Bool("clear-refs") {
			in.Refs = []string{}
		} else if flags.Has("ref") {
			in.Refs = flags.Strs("ref")
		}
		if flags.Has("replay-on-join") {
			v, perr := strconv.Atoi(strings.TrimSpace(flags.Str("replay-on-join")))
			if perr != nil || v < 0 || v > adapters.MaxRoomHistoryLimit {
				return buserr.New("bad_limit", fmt.Sprintf("--replay-on-join must be an integer between 0 and %d", adapters.MaxRoomHistoryLimit))
			}
			in.ReplayOnJoin = &v
		}
		res, err := bc.Router.Rooms.Update(ctx, in)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("updated room %s", name))
		return nil

	case "invite":
		name := flags.Str("room")
		var targets []string
		if name == "" && len(args) >= 2 {
			name = args[0]
			targets = args[1:]
		} else if name != "" {
			targets = append(targets, args...)
		}
		if flags.Has("to") {
			targets = append(targets, flags.CSV("to")...)
		}
		if flags.Has("agent") && len(args) > 0 && name == "" {
			name = args[0]
		}
		if name == "" || len(targets) == 0 {
			return buserr.New("usage", "usage: agent-bus room invite <room> <agent...>")
		}
		res, err := bc.Router.Rooms.Invite(ctx, name, targets)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("invited %s to %s", strings.Join(targets, ","), name))
		return nil

	case "join":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room join <room> [--replay-last N]")
		}
		replayLast := 0
		if flags.Has("replay-last") {
			v, perr := strconv.Atoi(strings.TrimSpace(flags.Str("replay-last")))
			if perr != nil || v < 0 || v > adapters.MaxRoomHistoryLimit {
				return buserr.New("bad_limit", fmt.Sprintf("--replay-last must be an integer between 0 and %d", adapters.MaxRoomHistoryLimit))
			}
			replayLast = v
		}
		if replayLast > 0 {
			res, err := bc.Router.Rooms.JoinWithOptions(ctx, name, adapters.JoinRoomOptions{ReplayLast: replayLast})
			if err != nil {
				return err
			}
			rt.print(flags, res, fmt.Sprintf("joined room %s (%d replayed)", name, len(res.Replayed)))
			return nil
		}
		res, err := bc.Router.Rooms.Join(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("joined room %s", name))
		return nil

	case "history":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room history <room> [--archived] [--log ID] [--before-seq N | --after-seq N] [--limit N]")
		}
		var beforeSeq, afterSeq uint64
		if flags.Has("before-seq") {
			v, perr := strconv.ParseUint(strings.TrimSpace(flags.Str("before-seq")), 10, 64)
			if perr != nil {
				return buserr.New("bad_cursor", "--before-seq must be a non-negative integer")
			}
			beforeSeq = v
		}
		if flags.Has("after-seq") {
			v, perr := strconv.ParseUint(strings.TrimSpace(flags.Str("after-seq")), 10, 64)
			if perr != nil {
				return buserr.New("bad_cursor", "--after-seq must be a non-negative integer")
			}
			afterSeq = v
		}
		limit := 0
		if flags.Has("limit") {
			v, perr := strconv.Atoi(strings.TrimSpace(flags.Str("limit")))
			if perr != nil || v <= 0 || v > adapters.MaxRoomHistoryLimit {
				return buserr.New("bad_limit", fmt.Sprintf("--limit must be an integer between 1 and %d", adapters.MaxRoomHistoryLimit))
			}
			limit = v
		}
		archived := flags.Bool("archived")
		logID := strings.TrimSpace(flags.Str("log"))
		if logID != "" && !archived {
			return buserr.New("usage", "--log requires --archived")
		}
		var page *adapters.RoomHistoryPage
		if archived {
			page, err = bc.Router.Rooms.ArchivedHistory(ctx, adapters.ArchivedRoomHistoryQuery{
				Room:      name,
				Log:       logID,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
				Limit:     limit,
			})
		} else {
			page, err = bc.Router.Rooms.History(ctx, adapters.RoomHistoryQuery{
				Room:      name,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
				Limit:     limit,
			})
		}
		if err != nil {
			return err
		}
		rt.print(flags, page, fmt.Sprintf("%d message(s) in %s (has_more=%v)", len(page.Rows), name, page.HasMore))
		return nil

	case "members":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room members <room>")
		}
		res, err := bc.Router.Rooms.Members(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("%d member(s) in %s", len(res), name))
		return nil

	case "viewers":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room viewers <room>")
		}
		res, err := bc.Router.Rooms.Viewers(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("%d viewer(s) in %s", len(res), name))
		return nil

	case "leave":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room leave <room>")
		}
		res, err := bc.Router.Rooms.Leave(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("left room %s", name))
		return nil

	case "archive":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		if name == "" {
			return buserr.New("usage", "usage: agent-bus room archive <room>")
		}
		res, err := bc.Router.Rooms.Archive(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("archived room %s", name))
		return nil

	case "sync":
		name := flags.Str("room")
		if name == "" && len(args) > 0 {
			name = args[0]
		}
		res, err := bc.SyncRooms(ctx, name)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("synced rooms"))
		return nil

	default:
		return buserr.New("usage", "unknown room subcommand: "+sub)
	}
}

func cmdRecords(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) error {
	if len(rest) == 0 {
		return buserr.New("usage", "usage: agent-bus records <list|claim|next|done|fail|skip|get> ...")
	}
	sub := rest[0]
	args := rest[1:]
	readOnly := sub == "list" || sub == "get" || sub == "show"
	bc, err := rt.openBus(ctx, flags, readOnly, false, true)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	if bc.Sink == nil {
		return buserr.New("not_found", "record sink unavailable")
	}

	switch sub {
	case "list":
		stFilter := flags.Str("state")
		if stFilter == "" {
			stFilter = flags.Str("status")
		}
		var res []map[string]any
		if stFilter != "" {
			res, err = bc.Sink.List(ctx, stFilter)
		} else {
			res, err = bc.Sink.List(ctx)
		}
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("%d record(s)", len(res)))
		return nil

	case "get", "show":
		if len(args) == 0 {
			return buserr.New("usage", "usage: agent-bus records get <id>")
		}
		rec, err := bc.Sink.Get(ctx, args[0])
		if err != nil {
			return err
		}
		rt.print(flags, rec, fmt.Sprintf("record %s", args[0]))
		return nil

	case "claim":
		lim := 1
		if flags.Has("limit") {
			lim, err = flags.PositiveInt("limit")
			if err != nil {
				return err
			}
		}
		res, err := bc.Sink.Claim(ctx, lim)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("claimed %d record(s)", len(res)))
		return nil

	case "next":
		item, err := bc.Sink.Next(ctx)
		if err != nil {
			return err
		}
		if item == nil {
			rt.print(flags, map[string]any{"record": nil}, "no pending records")
			return nil
		}
		rt.print(flags, item, fmt.Sprintf("%s  marker=%s  lease=%s", item.ID, item.Marker, item.Lease))
		return nil

	case "done":
		if len(args) == 0 {
			return buserr.New("usage", "usage: agent-bus records done <id> [--meta-json JSON] [--lease TOKEN]")
		}
		var meta map[string]any
		if rawMeta := flags.Str("meta-json"); rawMeta != "" {
			if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
				return buserr.New("usage", "--meta-json must be valid JSON object")
			}
		}
		if meta == nil {
			meta = map[string]any{}
		}
		if l := flags.Str("lease"); l != "" {
			meta["lease"] = l
		}
		if r := flags.Str("ref"); r != "" {
			meta["ref"] = r
		}
		res, err := bc.Sink.Done(ctx, args[0], meta)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("record %s done", args[0]))
		return nil

	case "fail", "skip":
		if len(args) == 0 {
			return buserr.New("usage", fmt.Sprintf("usage: agent-bus records %s <id> [--reason TEXT] [--lease TOKEN]", sub))
		}
		reason := flags.Str("reason")
		if reason == "" {
			reason = flags.Str("error")
		}
		lease := flags.Str("lease")
		var res map[string]any
		if sub == "fail" {
			if lease != "" {
				res, err = bc.Sink.Fail(ctx, args[0], reason, lease)
			} else {
				res, err = bc.Sink.Fail(ctx, args[0], reason)
			}
		} else {
			if lease != "" {
				res, err = bc.Sink.Skip(ctx, args[0], reason, lease)
			} else {
				res, err = bc.Sink.Skip(ctx, args[0], reason)
			}
		}
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("record %s %s", args[0], sub))
		return nil

	default:
		return buserr.New("usage", "unknown records subcommand: "+sub)
	}
}
