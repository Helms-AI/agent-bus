package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/reactions"
	"github.com/Helms-AI/agent-bus/internal/router"
)

func readBodyArg(flags ParsedFlags, rt *Runtime) (string, error) {
	if flags.Has("body-file") {
		f := flags.Str("body-file")
		if f == "-" {
			b, err := io.ReadAll(rt.Stdin)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	return flags.Str("body"), nil
}

func parseProtocolFields(flags ParsedFlags) (map[string]any, error) {
	var pf map[string]any
	fj := flags.Str("fields-json")
	if fj == "" {
		fj = flags.Str("fields")
	}
	if fj != "" {
		if err := json.Unmarshal([]byte(fj), &pf); err != nil {
			return nil, buserr.New("usage", "--fields / --fields-json must be valid JSON object")
		}
	}
	if fkv := flags.Strs("field"); len(fkv) > 0 {
		if pf == nil {
			pf = map[string]any{}
		}
		for _, item := range fkv {
			k, v, ok := strings.Cut(item, "=")
			if !ok || k == "" {
				return nil, buserr.New("usage", "--field expects KEY=VALUE")
			}
			pf[k] = parseTypedFieldValue(v)
		}
	}
	return pf, nil
}

func parseMachineFields(flags ParsedFlags, ticketPattern string) (*envelope.MachineLineFields, error) {
	mlInput := map[string]any{}
	if flags.Has("key") {
		mlInput["key"] = flags.Str("key")
	}
	if flags.Has("state") {
		mlInput["state"] = flags.Str("state")
	}
	if flags.Has("pr") {
		mlInput["pr"] = flags.Str("pr")
	}
	if flags.Has("head") {
		mlInput["head"] = flags.Str("head")
	} else if flags.Has("commit") {
		mlInput["head"] = flags.Str("commit")
	}
	if flags.Has("asof") {
		mlInput["asof"] = flags.Str("asof")
	}
	if flags.Has("re") {
		mlInput["re"] = flags.Str("re")
	}
	if flags.Has("jira") {
		mlInput["jira"] = flags.Str("jira")
	} else if flags.Has("ref-id") {
		mlInput["refId"] = flags.Str("ref-id")
	}
	if flags.Has("turn") {
		mlInput["turn"] = flags.Str("turn")
	}
	if len(mlInput) == 0 {
		return nil, nil
	}
	return envelope.MachineFields(mlInput, ticketPattern)
}

func parseTypedFieldValue(raw string) any {
	if raw == "true" {
		return true
	}
	if raw == "false" {
		return false
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && strconv.FormatInt(n, 10) == raw {
		return n
	}
	return raw
}

// deliveryFailureText explains the failed routes of a formatted send result.
// It is empty when every route accepted the message.
func deliveryFailureText(res map[string]any) string {
	failed, _ := res["failed"].([]router.RouteFailure)
	if len(failed) == 0 {
		return ""
	}
	state := "not delivered"
	if delivered, _ := res["delivered"].([]map[string]any); len(delivered) > 0 {
		state = "partly delivered"
	}
	var id, to string
	if env, _ := res["envelope"].(*envelope.Envelope); env != nil {
		id, to = env.ID, env.To
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s -> %s", state, id, to)
	for _, f := range failed {
		fmt.Fprintf(&b, "\n  %s: %s (%s)", f.Adapter, f.Error, f.Code)
	}
	key, _ := res["submission_id"].(string)
	if key == "" {
		key = id
	}
	fmt.Fprintf(&b, "\nRetry without sending a duplicate: agent-bus retry %s", key)
	return b.String()
}

// printDelivery never reports success in plain output for a failed route.
func (rt *Runtime) printDelivery(flags ParsedFlags, res map[string]any, success string) {
	if failure := deliveryFailureText(res); failure != "" && !flags.Bool("json") {
		rt.errOut(failure)
		return
	}
	rt.print(flags, res, success)
}

func cmdSend(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	to := flags.Str("to")
	marker := flags.Str("marker")
	subject := flags.Str("subject")
	var posBody string
	if to == "" && marker == "" && subject == "" && len(rest) >= 3 {
		to, marker, subject = rest[0], rest[1], rest[2]
		if len(rest) > 3 {
			posBody = strings.Join(rest[3:], " ")
		}
	}
	if to == "" || marker == "" || subject == "" {
		return ExitUsage, buserr.New("usage", "usage: agent-bus send <to> <marker> <subject> [body...] | --to RECIPIENT --marker MARKER --subject SUBJECT [--body TEXT] [--mention HANDLE] [--responder HANDLE]")
	}
	body, err := readBodyArg(flags, rt)
	if err != nil {
		return ExitError, err
	}
	if body == "-" {
		b, rErr := io.ReadAll(rt.Stdin)
		if rErr != nil {
			return ExitError, rErr
		}
		body = string(b)
	}
	if body == "" && posBody != "" {
		if posBody == "-" {
			b, rErr := io.ReadAll(rt.Stdin)
			if rErr != nil {
				return ExitError, rErr
			}
			body = string(b)
		} else {
			body = posBody
		}
	}
	pf, err := parseProtocolFields(flags)
	if err != nil {
		return ExitUsage, err
	}
	ttl, err := bus.ParseTTLDuration(flags.Str("ttl"))
	if err != nil {
		return ExitUsage, err
	}

	bc, err := rt.openBus(ctx, flags, false, true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()

	ticketPat := ""
	if bc.Config != nil {
		if recCfg, _ := bc.Config.Raw["record"].(map[string]any); recCfg != nil {
			if tp, ok := recCfg["ticket_pattern"].(string); ok && tp != "" {
				ticketPat = tp
			}
		}
	}
	ml, err := parseMachineFields(flags, ticketPat)
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}

	res, err := bc.Send(ctx, bus.SendOptions{
		To:             to,
		Marker:         strings.ToUpper(marker),
		Subject:        subject,
		Body:           body,
		Thread:         flags.Str("thread"),
		Room:           flags.Str("room"),
		Needs:          flags.Str("needs"),
		ReplyTo:        flags.Str("reply-to"),
		Refs:           flags.Strs("ref"),
		Mentions:       flags.Strs("mention"),
		Responders:     flags.Strs("responder"),
		TTLSeconds:     ttl,
		Record:         flags.Bool("record") && !flags.Bool("no-record"),
		SubmissionID:   flags.Str("submission-id"),
		ProtocolFields: pf,
		MachineFields:  ml,
	})
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}

	failed, _ := res["failed"].([]router.RouteFailure)
	ackFailed, _ := res["ack_failed"].([]map[string]any)
	code := ExitOK
	if len(failed) > 0 || len(ackFailed) > 0 {
		code = ExitPartial
	}
	envObj, _ := res["envelope"].(*envelope.Envelope)
	idStr := ""
	if envObj != nil {
		idStr = envObj.ID
	}
	rt.printDelivery(flags, res, fmt.Sprintf("sent %s -> %s (%s)", idStr, to, strings.ToUpper(marker)))
	return code, nil
}

func cmdRetry(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	subID := flags.Str("submission-id")
	if subID == "" && len(rest) > 0 {
		subID = rest[0]
	}
	if subID == "" {
		return ExitUsage, buserr.New("usage", "usage: agent-bus retry <submission-id>")
	}
	bc, err := rt.openBus(ctx, flags, false, true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()
	res, err := bc.Router.RetrySubmission(ctx, subID)
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}
	out := bus.FormatSendResult(res, subID)
	code := ExitOK
	if len(res.Failed) > 0 {
		code = ExitPartial
	}
	rt.printDelivery(flags, out, fmt.Sprintf("retried %s (%d route(s))", subID, len(res.Receipts)))
	return code, nil
}

func cmdReply(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	id := flags.Str("id")
	var posBody string
	if id == "" && len(rest) > 0 {
		id = rest[0]
		if len(rest) > 1 {
			posBody = strings.Join(rest[1:], " ")
		}
	}
	if id == "" {
		return ExitUsage, buserr.New("usage", "usage: agent-bus reply <message-id> <body...|--body TEXT> [--mention HANDLE] [--responder HANDLE]")
	}
	body, err := readBodyArg(flags, rt)
	if err != nil {
		return ExitError, err
	}
	if body == "" && posBody != "" {
		if posBody == "-" {
			b, rErr := io.ReadAll(rt.Stdin)
			if rErr != nil {
				return ExitError, rErr
			}
			body = string(b)
		} else {
			body = posBody
		}
	}
	if body == "" {
		return ExitUsage, buserr.New("usage", "reply requires --body or --body-file")
	}
	bc, err := rt.openBus(ctx, flags, false, true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()
	res, err := bc.Reply(ctx, bus.ReplyOptions{
		ID:           id,
		Body:         body,
		Marker:       flags.Str("marker"),
		Needs:        flags.Str("needs"),
		Keep:         flags.Bool("keep"),
		SubmissionID: flags.Str("submission-id"),
		Refs:         flags.Strs("ref"),
		Mentions:     flags.Strs("mention"),
		Responders:   flags.Strs("responder"),
	})
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}
	failed, _ := res["failed"].([]router.RouteFailure)
	ackFailed, _ := res["ack_failed"].([]map[string]any)
	code := ExitOK
	if len(failed) > 0 || len(ackFailed) > 0 {
		code = ExitPartial
	}
	rt.printDelivery(flags, res, fmt.Sprintf("replied to %s", id))
	return code, nil
}

func cmdReact(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags, add bool) error {
	id := flags.Str("id")
	emoji := flags.Str("emoji")
	args := rest
	if id == "" && len(args) > 0 {
		id = args[0]
		args = args[1:]
	}
	if emoji == "" && len(args) > 0 {
		emoji = args[0]
	}
	verb := "react"
	if !add {
		verb = "unreact"
	}
	if id == "" || emoji == "" {
		return buserr.New("usage", fmt.Sprintf("usage: agent-bus %s <message-id> <emoji> [--room ROOM]", verb))
	}
	bc, err := rt.openBus(ctx, flags, false, false, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	opts := bus.ReactOptions{
		TargetID: id,
		Emoji:    emoji,
		Room:     flags.Str("room"),
	}
	var res map[string]any
	if add {
		res, err = bc.React(ctx, opts)
	} else {
		res, err = bc.Unreact(ctx, opts)
	}
	if err != nil {
		return err
	}
	em, _ := res["emoji"].(string)
	tid, _ := res["target_id"].(string)
	if len(tid) > 12 {
		tid = tid[:12]
	}
	rt.print(flags, res, fmt.Sprintf("%s %s on %s", verb, em, tid))
	return nil
}

func cmdReactions(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) error {
	id := flags.Str("id")
	if id == "" && len(rest) > 0 {
		id = rest[0]
	}
	limit := 0
	if flags.Has("limit") {
		n, err := flags.PositiveInt("limit")
		if err != nil {
			return err
		}
		limit = n
	}
	bc, err := rt.openBus(ctx, flags, true, false, flags.Bool("no-register"))
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	res, err := bc.Reactions(ctx, bus.ReactionsListOptions{
		TargetID: id,
		Room:     flags.Str("room"),
		Actor:    flags.Str("actor"),
		Limit:    limit,
	})
	if err != nil {
		return err
	}
	human := "no reactions"
	if list, ok := res["reactions"].([]reactions.ReactionSummary); ok && len(list) > 0 {
		lines := make([]string, 0, len(list))
		for _, item := range list {
			parts := make([]string, 0, len(item.Groups))
			for _, g := range item.Groups {
				label := g.Emoji
				if g.Unicode != "" {
					label = g.Unicode + " " + g.Emoji
				}
				parts = append(parts, fmt.Sprintf("%s (%d)", label, g.Count))
			}
			tid := item.TargetID
			if len(tid) > 12 {
				tid = tid[:12]
			}
			lines = append(lines, fmt.Sprintf("%s  %s", tid, strings.Join(parts, ", ")))
		}
		human = strings.Join(lines, "\n")
	}
	rt.print(flags, res, human)
	return nil
}

func attentionLabel(mentioned, replyRequested bool) string {
	if replyRequested {
		return " [mentioned] [reply requested]"
	}
	if mentioned {
		return " [mentioned]"
	}
	return ""
}

func formatInboxLines(items []router.InboxItem) string {
	if len(items) == 0 {
		return "inbox empty"
	}
	lines := make([]string, 0, len(items))
	for _, item := range items {
		e := item.Envelope
		if e == nil {
			continue
		}
		id := e.ID
		if len(id) > 8 {
			id = id[:8]
		}
		mark := ""
		if item.Handled {
			mark = " [handled]"
		}
		mark += attentionLabel(item.Mentioned, item.ReplyRequested)
		lines = append(lines, fmt.Sprintf("%s  %-10s  from=%-14s  %s%s", id, e.Marker, e.From, e.Subject, mark))
	}
	return strings.Join(lines, "\n")
}

func cmdInbox(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	readOnly := flags.Bool("peek") || flags.Bool("latest") || flags.Bool("metadata-only") || flags.Bool("all") || flags.Bool("include-handled")
	bc, err := rt.openBus(ctx, flags, readOnly, true, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	if bc.Protocol != nil {
		if _, err := bc.Protocol.ReadyForWork(ctx); err != nil {
			return err
		}
	}
	var needs []string
	if flags.Has("needs") {
		needs = flags.CSV("needs")
	}
	var markersList []string
	for _, m := range flags.CSV("marker") {
		markersList = append(markersList, strings.ToUpper(m))
	}
	limit := 0
	if flags.Has("limit") {
		limit, err = flags.PositiveInt("limit")
		if err != nil {
			return err
		}
	}
	batch, rows, err := bc.Inbox(ctx, bus.InboxOptions{
		Thread:         flags.Str("thread"),
		Room:           flags.Str("room"),
		Markers:        markersList,
		Needs:          needs,
		InfoOnly:       flags.Bool("info-only"),
		MetadataOnly:   flags.Bool("metadata-only"),
		MentionedOnly:  flags.Bool("mentioned-only"),
		Chronological:  flags.Bool("chronological"),
		Latest:         flags.Bool("latest"),
		IncludeHandled: flags.Bool("all") || flags.Bool("include-handled"),
		Peek:           flags.Bool("peek"),
		Limit:          limit,
	})
	if err != nil {
		return err
	}
	rt.print(flags, rows, formatInboxLines(batch.Messages))
	if flags.Bool("json") && !readOnly {
		bc.RecordReads(ctx, batch.Messages)
	}
	return nil
}

type restorePresence func()

// Watching a personal inbox or a room the operator has joined must leave
// their mailbox eligible for mentions. Only observers advertise viewing.
func observeRoom(ctx context.Context, bc *bus.Context, flags ParsedFlags) restorePresence {
	unchanged := func() {}
	if bc.Identity == nil || bc.Identity.ActorKind != identity.ActorKindOperator || flags.Bool("mentioned-only") {
		return unchanged
	}
	room := flags.Str("viewing-room")
	if room == "" {
		room = flags.Str("room")
		if room == "" || bc.Identity.Presence == identity.PresenceViewing {
			return unchanged
		}
		members, err := bc.Router.Rooms.Members(ctx, room)
		if err != nil {
			return unchanged
		}
		for _, member := range members {
			if member.Status == "member" && member.Address == bc.Router.Self {
				return unchanged
			}
		}
	}
	if err := bc.Identity.SetPresence(ctx, identity.PresenceViewing, room); err != nil {
		return unchanged
	}
	return func() {
		clearCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bc.Identity.SetPresence(clearCtx, identity.PresenceActive, "")
	}
}

// Keep wait's flat envelope wire format. Personal flags are present even
// when false on a directed post, and absent on ordinary messages.
type waitLine struct {
	*envelope.Envelope
	Adapter           string `json:"adapter"`
	Cursor            string `json:"cursor"`
	Held              bool   `json:"held"`
	Handled           bool   `json:"handled"`
	Kind              string `json:"kind"`
	SignatureVerified bool   `json:"signature_verified,omitempty"`
	*envelope.Attention
	Mentioned      *bool `json:"mentioned,omitempty"`
	ReplyRequested *bool `json:"reply_requested,omitempty"`
}

func waitRows(items []router.InboxItem) []waitLine {
	rows := make([]waitLine, 0, len(items))
	for _, item := range items {
		if item.Envelope == nil {
			continue
		}
		row := waitLine{
			Envelope: item.Envelope, Adapter: item.Adapter, Cursor: item.Cursor,
			Held: item.Held, Handled: item.Handled, Kind: item.Kind, SignatureVerified: item.SignatureVerified,
		}
		if row.Kind == "" {
			row.Kind = "agent"
		}
		if a := item.Attention(); len(a.Mentions) > 0 {
			if a.Responders == nil {
				a.Responders = []string{}
			}
			row.Attention = &a
			row.Mentioned = &item.Mentioned
			row.ReplyRequested = &item.ReplyRequested
		}
		rows = append(rows, row)
	}
	return rows
}

func cmdWait(ctx context.Context, rt *Runtime, flags ParsedFlags) (int, error) {
	timeoutSec := 30
	if flags.Has("timeout") {
		t, err := flags.NonnegInt("timeout")
		if err != nil {
			return ExitUsage, err
		}
		timeoutSec = t
	}
	bc, err := rt.openBus(ctx, flags, !flags.Bool("auto-receipt"), true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()

	var needs []string
	if flags.Has("needs") {
		needs = flags.CSV("needs")
	}
	var markersList []string
	for _, m := range flags.CSV("marker") {
		markersList = append(markersList, strings.ToUpper(m))
	}

	var roomPtr *string
	if rm := flags.Str("room"); rm != "" {
		roomPtr = &rm
	}
	defer observeRoom(ctx, bc, flags)()

	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	var gotItems []router.InboxItem
	var errMu sync.Mutex
	var lastErr error
	_, watchErr := bus.WatchInbox(ctx, bc.Router, bus.WatchOptions{
		Filter: router.ReceiveFilter{
			MentionedOnly:  flags.Bool("mentioned-only"),
			Thread:         flags.Str("thread"),
			Room:           roomPtr,
			Markers:        markersList,
			Needs:          needs,
			IncludeHandled: flags.Bool("include-handled"),
			DryRun:         true,
		},
		Once:     true,
		Claim:    flags.Bool("auto-receipt"),
		Deadline: deadline,
		Interval: 150 * time.Millisecond,
		OnBatch: func(items []router.InboxItem) {
			if len(gotItems) == 0 && len(items) > 0 {
				gotItems = items
			}
		},
		OnError: func(e error) {
			if e != nil {
				errMu.Lock()
				lastErr = e
				errMu.Unlock()
			}
		},
	})
	if watchErr != nil {
		return buserr.Classify(watchErr).CLIExit, watchErr
	}
	if len(gotItems) > 0 {
		rt.print(flags, waitRows(gotItems), formatInboxLines(gotItems))
		return ExitOK, nil
	}
	errMu.Lock()
	surfacedErr := lastErr
	errMu.Unlock()
	if surfacedErr != nil {
		return buserr.Classify(surfacedErr).CLIExit, surfacedErr
	}
	rt.print(flags, []map[string]any{}, "timeout: no matching messages")
	return ExitTimeout, nil
}

// watchLine preserves the ordinary envelope and carries resolved attention
// separately. No consumer has to interpret an untrusted body for routing.
type watchLine struct {
	router.InboxItem
	Mentions   []string `json:"mentions,omitempty"`
	Responders []string `json:"responders,omitempty"`
}

func cmdWatch(ctx context.Context, rt *Runtime, flags ParsedFlags) (int, error) {
	bc, err := rt.openBus(ctx, flags, !flags.Bool("auto-receipt"), true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()

	intervalMS := 500
	if flags.Has("interval") {
		iv, err := flags.PositiveInt("interval")
		if err != nil {
			return ExitUsage, err
		}
		intervalMS = iv
	}
	var roomPtr *string
	if rm := flags.Str("room"); rm != "" {
		roomPtr = &rm
	}
	defer observeRoom(ctx, bc, flags)()
	var deadline time.Time
	if flags.Has("timeout") {
		ts, err := flags.NonnegInt("timeout")
		if err != nil {
			return ExitUsage, err
		}
		if ts > 0 {
			deadline = time.Now().Add(time.Duration(ts) * time.Second)
		} else {
			deadline = time.Now()
		}
	}
	var markersList []string
	for _, m := range flags.CSV("marker") {
		markersList = append(markersList, strings.ToUpper(m))
	}
	cnt, err := bus.WatchInbox(ctx, bc.Router, bus.WatchOptions{
		Announce: true,
		Filter: router.ReceiveFilter{
			MentionedOnly: flags.Bool("mentioned-only"),
			Thread:        flags.Str("thread"),
			Room:          roomPtr,
			Markers:       markersList,
		},
		Interval: time.Duration(intervalMS) * time.Millisecond,
		Deadline: deadline,
		Once:     flags.Bool("once"),
		Claim:    flags.Bool("auto-receipt"),
		OnBatch: func(items []router.InboxItem) {
			for _, item := range items {
				if flags.Bool("json") {
					a := item.Attention()
					b, _ := json.Marshal(watchLine{InboxItem: item, Mentions: a.Mentions, Responders: a.Responders})
					rt.rawOut(string(b))
					continue
				}
				mark := attentionLabel(item.Mentioned, item.ReplyRequested)
				rt.out(fmt.Sprintf("%s  %s  from=%s  %s%s", item.Envelope.ID, item.Envelope.Marker, item.Envelope.From, item.Envelope.Subject, mark))
			}
		},
	})
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}
	if cnt == 0 && (flags.Bool("once") || !deadline.IsZero()) {
		return ExitTimeout, nil
	}
	return ExitOK, nil
}

func cmdThreads(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	bc, err := rt.openBus(ctx, flags, true, true, false)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	rows, err := bc.Threads(ctx)
	if err != nil {
		return err
	}
	rt.print(flags, rows, fmt.Sprintf("%d thread(s)", len(rows)))
	return nil
}

func cmdAck(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	var ids []string
	if id := flags.Str("id"); id != "" {
		ids = append(ids, id)
	}
	ids = append(ids, rest...)
	bc, err := rt.openBus(ctx, flags, false, true, false)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()

	var needs []string
	if flags.Has("needs") {
		needs = flags.CSV("needs")
	}
	var markersList []string
	for _, m := range flags.CSV("marker") {
		markersList = append(markersList, strings.ToUpper(m))
	}
	res, err := bc.Ack(ctx, bus.AckOptions{
		IDs:      ids,
		All:      flags.Bool("all"),
		InfoOnly: flags.Bool("info-only"),
		Markers:  markersList,
		Needs:    needs,
		Thread:   flags.Str("thread"),
		Room:     flags.Str("room"),
		NoReply:  flags.Bool("no-reply"),
	})
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}
	code := ExitOK
	if failed, _ := res["failed"].([]map[string]any); len(failed) > 0 {
		code = ExitPartial
	}
	rt.print(flags, res, fmt.Sprintf("acked %v message(s)", res["acked"]))
	return code, nil
}
