package bus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/reactions"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// SendOptions parameterizes Send.
type SendOptions struct {
	To                   string
	Marker               string
	Subject              string
	Body                 string
	Thread               string
	Room                 string
	Needs                string
	ReplyTo              string
	Refs                 []string
	Mentions, Responders []string
	MentionAddresses     []string
	TTLSeconds           *float64
	Record               bool
	SubmissionID         string
	ProtocolFields       map[string]any
	MachineFields        *envelope.MachineLineFields
}

// SendTyped dispatches a message through Context.Router and returns the typed router result.
func (c *Context) SendTyped(ctx context.Context, opts SendOptions) (*router.SendResult, error) {
	if c.Router == nil {
		return nil, buserr.New("bad_config", "router not initialized")
	}
	var roomPtr *string
	if opts.Room != "" {
		rm := opts.Room
		roomPtr = &rm
	}
	var repPtr *string
	if opts.ReplyTo != "" {
		rp := opts.ReplyTo
		repPtr = &rp
	}
	var recPtr *bool
	if opts.Record {
		b := true
		recPtr = &b
	}
	return c.Router.Send(ctx, router.SendRequest{
		To:       opts.To,
		Room:     roomPtr,
		Thread:   opts.Thread,
		Marker:   strings.ToUpper(opts.Marker),
		Subject:  opts.Subject,
		Body:     opts.Body,
		Refs:     opts.Refs,
		Mentions: opts.Mentions, Responders: opts.Responders,
		MentionAddresses: opts.MentionAddresses,
		ReplyTo:          repPtr,
		Needs:            opts.Needs,
		TTL:              opts.TTLSeconds,
		Record:           recPtr,
		SubmissionID:     opts.SubmissionID,
		ProtocolFields:   opts.ProtocolFields,
		MachineFields:    opts.MachineFields,
	})
}

// Send dispatches a message through Context.Router and formats a golden-compatible result map.
func (c *Context) Send(ctx context.Context, opts SendOptions) (map[string]any, error) {
	res, err := c.SendTyped(ctx, opts)
	if err != nil {
		return nil, err
	}
	return FormatSendResult(res, opts.SubmissionID), nil
}

// FormatSendResult converts router.SendResult into canonical JSON response shape matching Node v1.4.0.
func FormatSendResult(res *router.SendResult, submissionID string) map[string]any {
	deliv := make([]map[string]any, 0, len(res.Receipts))
	for _, r := range res.Receipts {
		deliv = append(deliv, map[string]any{
			"adapter": r.Adapter,
			"receipt": r,
		})
	}
	failed := res.Failed
	if failed == nil {
		failed = []router.RouteFailure{}
	}
	notices := res.Notices
	if notices == nil {
		notices = []string{}
	}
	out := map[string]any{
		"envelope":      res.Envelope,
		"delivered":     deliv,
		"skipped":       []any{},
		"failed":        failed,
		"missing":       []any{},
		"record":        res.Recorded,
		"notices":       notices,
		"auto_archived": []any{},
	}
	if a := envelope.AttentionFor(res.Envelope); len(a.Mentions) > 0 {
		out["mentions"] = a.Mentions
		out["responders"] = append([]string{}, a.Responders...)
	}
	if submissionID != "" {
		out["submission_id"] = submissionID
	}
	return out
}

// InboxOptions parameterizes Inbox.
type InboxOptions struct {
	Thread         string
	Room           string
	Markers        []string
	Needs          []string
	InfoOnly       bool
	MentionedOnly  bool
	MetadataOnly   bool
	IncludeHandled bool
	Peek           bool
	Chronological  bool
	Latest         bool
	Limit          int
}

func replyCandidate(item router.InboxItem) bool {
	e := item.Envelope
	return e != nil && item.Kind != "person" && e.Needs == "none" &&
		e.ReplyTo != nil && *e.ReplyTo != "" && (e.Marker == "ANSWER" || e.Marker == "ACK")
}

// Inbox reads and classifies messages without code duplication between CLI and MCP.
// Plain ANSWER/ACK replies to messages sent by this identity are auto-closed once read
// unless Peek, IncludeHandled, or MetadataOnly is set.
func (c *Context) Inbox(ctx context.Context, opts InboxOptions) (*router.ReceiveResult, []map[string]any, error) {
	if c.Router == nil {
		return nil, nil, buserr.New("bad_config", "router not initialized")
	}
	var roomPtr *string
	if opts.Room != "" {
		rm := opts.Room
		roomPtr = &rm
	}
	rcv, err := c.Router.Receive(ctx, router.ReceiveFilter{
		Thread:         opts.Thread,
		Room:           roomPtr,
		Markers:        opts.Markers,
		Needs:          opts.Needs,
		InfoOnly:       opts.InfoOnly,
		MentionedOnly:  opts.MentionedOnly,
		IncludeHandled: opts.IncludeHandled,
		Chronological:  opts.Chronological,
		Latest:         opts.Latest,
		Limit:          opts.Limit,
		DryRun:         opts.Peek,
	})
	if err != nil {
		return nil, nil, err
	}
	if opts.Latest && len(rcv.Errors) != 0 {
		return nil, nil, buserr.New("network", "incomplete inbox page")
	}
	if opts.MetadataOnly {
		return rcv, router.WaitMetadata(rcv.Messages), nil
	}

	replyIDs := map[string]bool{}
	closedIDs := map[string]bool{}
	if slices.ContainsFunc(rcv.Messages, replyCandidate) {
		sent, _, _ := c.Router.SentMessages(ctx)
		var closingItems []router.InboxItem
		var closingEnvs []*envelope.Envelope
		byID := map[string]router.InboxItem{}
		for _, m := range rcv.Messages {
			e := m.Envelope
			if replyCandidate(m) {
				if parent, own := sent[*e.ReplyTo]; own && parent.MatchesReply(m) {
					replyIDs[e.ID] = true
					if !opts.Peek && !opts.IncludeHandled && !m.Handled {
						closingItems = append(closingItems, m)
						closingEnvs = append(closingEnvs, e)
						byID[e.ID] = m
					}
				}
			}
		}
		if len(closingItems) > 0 {
			closeWork := func(held []*envelope.Envelope) error {
				heldItems := make([]router.InboxItem, 0, len(held))
				for _, he := range held {
					if it, ok := byID[he.ID]; ok {
						heldItems = append(heldItems, it)
					}
				}
				if len(heldItems) == 0 {
					return nil
				}
				if err := c.Router.MarkHandled(ctx, heldItems, "ack"); err != nil {
					return err
				}
				for _, it := range heldItems {
					closedIDs[it.Envelope.ID] = true
				}
				return nil
			}
			if c.Identity != nil {
				_ = c.Identity.WithAckClaims(ctx, closingEnvs, closeWork)
			} else {
				_ = closeWork(closingEnvs)
			}
			for i := range rcv.Messages {
				if rcv.Messages[i].Envelope != nil && closedIDs[rcv.Messages[i].Envelope.ID] {
					rcv.Messages[i].Handled = true
				}
			}
		}
	}

	deferredAt := state.PrefetchDispositions(ctx, c.State, len(rcv.Messages), func(i int) (bool, error) {
		m := rcv.Messages[i]
		if m.Envelope == nil || m.Handled || c.State == nil {
			return false, nil
		}
		return c.State.IsDeferred(ctx, c.Router.Self, m.Envelope.ID)
	})
	rows := make([]map[string]any, 0, len(rcv.Messages))
	for index, m := range rcv.Messages {
		if m.Envelope == nil {
			continue
		}
		b, _ := json.Marshal(m.Envelope)
		var row map[string]any
		_ = json.Unmarshal(b, &row)
		kind := m.Kind
		if kind == "" {
			kind = "agent"
		}
		row["adapter"] = m.Adapter
		row["cursor"] = m.Cursor
		row["held"] = m.Held
		row["handled"] = m.Handled
		if deferred, err := deferredAt(index); err != nil {
			return nil, nil, err
		} else if deferred {
			row["disposition"] = "deferred"
		}
		row["kind"] = kind
		if m.SignatureVerified {
			row["signature_verified"] = true
		}
		if a := m.Attention(); len(a.Mentions) > 0 {
			row["mentions"] = a.Mentions
			row["responders"] = append([]string{}, a.Responders...)
			row["mentioned"] = m.Mentioned
			row["reply_requested"] = m.ReplyRequested
		}
		if replyIDs[m.Envelope.ID] {
			row["class"] = "reply"
			row["closed"] = closedIDs[m.Envelope.ID]
		}
		rows = append(rows, row)
	}
	return rcv, rows, nil
}

// ReplyOptions parameterizes Reply.
type ReplyOptions struct {
	Subject              string
	ID                   string
	Body                 string
	Marker               string
	Needs                string
	Keep                 bool
	SubmissionID         string
	NoReply              bool
	TTLSeconds           *float64
	Refs                 []string
	Mentions, Responders []string
	MentionAddresses     []string
}

// Reply answers an inbound message by ID or unique prefix, marks handled via WithAckClaims if configured, and flushes ACKs.
func (c *Context) Reply(ctx context.Context, opts ReplyOptions) (map[string]any, error) {
	target, err := c.resolveReply(ctx, opts.ID, false)
	if err != nil {
		return nil, err
	}
	result, err := c.sendReply(ctx, opts, target)
	if err != nil {
		return nil, err
	}
	out := FormatSendResult(result.send, opts.SubmissionID)
	out["acked"] = result.acked
	out["ack_sent"] = result.ackSent
	out["ack_failed"] = result.ackFailed
	return out, nil
}

type replyTarget struct {
	item       router.InboxItem
	fromOutbox bool
	address    string
	room       *string
}

type replyDelivery struct {
	send      *router.SendResult
	acked     []string
	ackSent   []map[string]any
	ackFailed []map[string]any
}

// An SPI caller must match an exact ID. The CLI also supports a unique prefix.
func (c *Context) resolveReply(ctx context.Context, id string, exact bool) (*replyTarget, error) {
	matches := func(candidate string) bool {
		return candidate == id || (!exact && strings.HasPrefix(candidate, id))
	}
	if c.Router == nil {
		return nil, buserr.New("bad_config", "router not initialized")
	}
	filter := router.ReceiveFilter{IncludeHandled: true, DryRun: true}
	if exact {
		filter.ExactID = id
	}
	rcv, err := c.Router.Receive(ctx, filter)
	if err != nil {
		return nil, err
	}
	if exact && len(rcv.Errors) > 0 {
		return nil, buserr.New("network", "incomplete inbox while resolving reply target")
	}
	var hits []router.InboxItem
	for _, m := range rcv.Messages {
		if m.Envelope != nil && matches(m.Envelope.ID) {
			hits = append(hits, m)
		}
	}
	fromOutbox := false
	if len(hits) == 0 {
		// Fall back to sender's outbox so peers can cleanly thread follow-ups onto their own messages.
		seen := map[string]struct{}{}
		for adName, ad := range c.Adapters {
			if ad == nil || !ad.Capabilities().History {
				continue
			}
			if c.State != nil {
				if paused, _ := c.State.IsPaused(ctx, ad.Name()); paused {
					continue
				}
			}
			addr := c.AddressFor(c.Endpoint, ad)
			if addr == "" {
				addr = c.Router.Self
			}
			hist, hErr := ad.History(ctx, adapters.HistoryFilter{
				Address: addr,
				Box:     "outbox",
				DryRun:  true,
			})
			if hErr != nil {
				continue
			}
			for _, m := range hist {
				if m.Envelope == nil || m.Envelope.From != c.Router.Self {
					continue
				}
				if !matches(m.Envelope.ID) {
					continue
				}
				if _, dup := seen[m.Envelope.ID]; dup {
					continue
				}
				seen[m.Envelope.ID] = struct{}{}
				hits = append(hits, router.InboxItem{
					Adapter:  adName,
					Cursor:   m.Cursor,
					Envelope: m.Envelope,
					Handled:  true,
				})
			}
		}
		fromOutbox = len(hits) > 0
	}
	if len(hits) != 1 {
		return nil, buserr.New("usage", fmt.Sprintf("%s matches %d messages in your inbox or outbox", id, len(hits)))
	}
	orig := hits[0]
	e := orig.Envelope
	inRoom := e.IsBroadcast()
	target := e.From
	if fromOutbox && (e.From == c.Router.Self || e.From == c.Endpoint) && !inRoom {
		target = e.To
	}
	roomPtr := e.Room
	if inRoom {
		target = *e.Room
	}
	return &replyTarget{item: orig, fromOutbox: fromOutbox, address: target, room: roomPtr}, nil
}

func (c *Context) sendReply(ctx context.Context, opts ReplyOptions, target *replyTarget) (*replyDelivery, error) {
	orig := target.item
	e := orig.Envelope
	marker := "ANSWER"
	if opts.Marker != "" {
		marker = strings.ToUpper(opts.Marker)
	}
	subject := e.Subject
	if opts.Subject != "" {
		subject = opts.Subject
	}
	open := !target.fromOutbox && !orig.Handled && !opts.Keep

	var out *replyDelivery
	work := func(held []*envelope.Envelope) error {
		if open && len(held) == 0 {
			return buserr.New("claimed_elsewhere", "Another session of this agent is handling this message. Nothing was sent.")
		}
		res, sErr := c.Router.Send(ctx, router.SendRequest{
			SubmissionID: opts.SubmissionID,
			To:           target.address,
			Direct:       !e.IsBroadcast(),
			Room:         target.room,
			Marker:       marker,
			Subject:      subject,
			Body:         opts.Body,
			Thread:       e.Thread,
			ReplyTo:      &e.ID,
			Needs:        opts.Needs,
			TTL:          opts.TTLSeconds,
			Refs:         inheritCorrelation(e, opts.Refs),
			Mentions:     opts.Mentions, Responders: opts.Responders,
			MentionAddresses: opts.MentionAddresses,
		})
		if sErr != nil {
			return sErr
		}
		whole := len(res.Failed) == 0 && len(res.Receipts) > 0
		acked := []string{}
		var ackSent, ackFailed []map[string]any
		if whole && open && len(held) > 0 {
			if e.Needs == "ack" && !opts.NoReply {
				_ = QueueAck(ctx, c.Router, e)
				ackSent, ackFailed, _ = FlushAcks(ctx, c.Router)
			}
			if err := c.Router.MarkHandled(ctx, []router.InboxItem{orig}, "accepted"); err != nil {
				return err
			}
			acked = append(acked, e.ID)
		}
		if ackSent == nil {
			ackSent = []map[string]any{}
		}
		if ackFailed == nil {
			ackFailed = []map[string]any{}
		}
		out = &replyDelivery{send: res, acked: acked, ackSent: ackSent, ackFailed: ackFailed}
		return nil
	}

	if open && c.Identity != nil {
		// A shared-mailbox claim becomes terminal on callback success. Keep
		// partial delivery retryable and still return the per-route receipts.
		incomplete := buserr.New("partial", "incomplete reply delivery")
		err := c.Identity.WithAckClaims(ctx, []*envelope.Envelope{e}, func(held []*envelope.Envelope) error {
			if err := work(held); err != nil {
				return err
			}
			if len(out.send.Failed) > 0 || len(out.send.Receipts) == 0 {
				return incomplete
			}
			return nil
		})
		if err != nil && err != incomplete {
			return nil, err
		}
	} else {
		if err := work([]*envelope.Envelope{e}); err != nil {
			return nil, err
		}
	}
	if out == nil {
		return nil, buserr.New("claimed_elsewhere", "another session is handling this message")
	}
	return out, nil
}

// AckOptions parameterizes Ack.
type AckOptions struct {
	IDs      []string
	All      bool
	InfoOnly bool
	Markers  []string
	Needs    []string
	Thread   string
	Room     string
	NoReply  bool
}

// Ack marks matching unhandled messages as handled and sends requested ACK replies.
func (c *Context) Ack(ctx context.Context, opts AckOptions) (map[string]any, error) {
	if c.Router == nil {
		return nil, buserr.New("bad_config", "router not initialized")
	}
	selective := len(opts.Markers) > 0 || len(opts.Needs) > 0 || opts.InfoOnly || opts.Thread != "" || opts.Room != ""
	if len(opts.IDs) == 0 && !opts.All && !selective {
		return nil, buserr.New("usage", "ack requires a message ID, --all, or a selective filter (--marker, --needs, --info-only)")
	}
	if len(opts.IDs) > 0 && (opts.All || selective) {
		return nil, buserr.New("usage", "cannot combine message IDs with --all or selective filters")
	}

	var roomPtr *string
	if opts.Room != "" {
		rm := opts.Room
		roomPtr = &rm
	}
	filter := router.ReceiveFilter{DryRun: true}
	if len(opts.IDs) == 0 {
		filter = router.ReceiveFilter{
			Thread:   opts.Thread,
			Room:     roomPtr,
			Markers:  opts.Markers,
			Needs:    opts.Needs,
			InfoOnly: opts.InfoOnly,
			DryRun:   true,
		}
	}
	rcv, err := c.Router.Receive(ctx, filter)
	if err != nil {
		return nil, err
	}
	chosen := rcv.Messages
	if len(opts.IDs) > 0 {
		chosen = make([]router.InboxItem, 0, len(opts.IDs))
		for _, id := range opts.IDs {
			var hits []router.InboxItem
			for _, m := range rcv.Messages {
				if m.Envelope != nil && (m.Envelope.ID == id || strings.HasPrefix(m.Envelope.ID, id)) {
					hits = append(hits, m)
				}
			}
			if len(hits) != 1 {
				return nil, buserr.New("usage", fmt.Sprintf("%s matches %d unhandled messages", id, len(hits)))
			}
			chosen = append(chosen, hits[0])
		}
	}

	result, err := c.acknowledgeItems(ctx, chosen, "accepted", opts.NoReply)
	if err != nil {
		return nil, err
	}
	return map[string]any{"acked": result.acked, "failed": result.failed}, nil
}

type acknowledgment struct {
	acked  []string
	failed []map[string]any
}

// Both native and SPI acknowledgments take the same signed claim before
// committing a terminal disposition or dispatching a requested receipt.
func (c *Context) acknowledgeItems(ctx context.Context, chosen []router.InboxItem, how string, noReply bool) (*acknowledgment, error) {
	envs := make([]*envelope.Envelope, 0, len(chosen))
	byID := make(map[string]router.InboxItem, len(chosen))
	for _, m := range chosen {
		if m.Envelope != nil {
			envs = append(envs, m.Envelope)
			byID[m.Envelope.ID] = m
		}
	}
	var acked []string
	var ackFailed []map[string]any
	work := func(held []*envelope.Envelope) error {
		heldItems := make([]router.InboxItem, 0, len(held))
		for _, e := range held {
			if it, ok := byID[e.ID]; ok {
				heldItems = append(heldItems, it)
			}
			if !noReply && e.Needs == "ack" {
				if err := QueueAck(ctx, c.Router, e); err != nil {
					return err
				}
			}
			acked = append(acked, e.ID)
		}
		if len(held) > 0 && !noReply {
			var err error
			_, ackFailed, err = FlushAcks(ctx, c.Router)
			if err != nil {
				return err
			}
		}
		return c.Router.MarkHandled(ctx, heldItems, how)
	}

	if c.Identity != nil && len(envs) > 0 {
		if err := c.Identity.WithAckClaims(ctx, envs, work); err != nil {
			return nil, err
		}
	} else if err := work(envs); err != nil {
		return nil, err
	}
	if acked == nil {
		acked = []string{}
	}
	if ackFailed == nil {
		ackFailed = []map[string]any{}
	}
	return &acknowledgment{acked: acked, failed: ackFailed}, nil
}

// Threads summarizes inbound+outbox message threads and unhandled counts.
func (c *Context) Threads(ctx context.Context) ([]map[string]any, error) {
	if c.Router == nil {
		return nil, buserr.New("bad_config", "router not initialized")
	}
	rcv, err := c.Router.Receive(ctx, router.ReceiveFilter{IncludeHandled: true, DryRun: true})
	if err != nil {
		return nil, err
	}
	type tRow struct {
		Room      string
		Thread    string
		Messages  int
		Unhandled int
		LastTS    string
		Last      string
	}
	rows := map[string]*tRow{}
	add := func(e *envelope.Envelope, handled, sent bool) {
		if e == nil {
			return
		}
		rm := "-"
		if e.Room != nil && *e.Room != "" {
			rm = *e.Room
		}
		key := rm + "/" + e.Thread
		r := rows[key]
		if r == nil {
			r = &tRow{Room: rm, Thread: e.Thread}
			rows[key] = r
		}
		r.Messages++
		if !sent && !handled {
			r.Unhandled++
		}
		if e.TS >= r.LastTS {
			r.LastTS = e.TS
			r.Last = e.From + ": " + e.Marker
		}
	}
	for _, m := range rcv.Messages {
		add(m.Envelope, m.Handled, false)
	}
	for _, ad := range c.Adapters {
		if ad == nil {
			continue
		}
		if paused, _ := c.State.IsPaused(ctx, ad.Name()); paused {
			continue
		}
		hist, _ := ad.History(ctx, adapters.HistoryFilter{Address: c.AddressFor(c.Endpoint, ad), Box: "outbox"})
		for _, item := range hist {
			add(item.Envelope, true, true)
		}
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, map[string]any{
			"room":      r.Room,
			"thread":    r.Thread,
			"messages":  r.Messages,
			"unhandled": r.Unhandled,
			"last_ts":   r.LastTS,
			"last":      r.Last,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["last_ts"].(string) > out[j]["last_ts"].(string)
	})
	return out, nil
}

// FindNatsAdapterConfig locates the primary NATS adapter config in cfg.Raw["adapters"].
func FindNatsAdapterConfig(cfg *config.Config) (string, natsutil.ClientConfig, bool) {
	if cfg == nil {
		return "", natsutil.ClientConfig{}, false
	}
	adMap, _ := cfg.Raw["adapters"].(map[string]any)
	var names []string
	for k := range adMap {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		m, _ := adMap[name].(map[string]any)
		if m == nil {
			continue
		}
		tp, _ := m["type"].(string)
		if tp == "" {
			tp = name
		}
		if tp == "nats" {
			return name, natsutil.ClientConfigFromMap(m), true
		}
	}
	return "", natsutil.ClientConfig{}, false
}

// OpenPackageManager constructs a PackageManager backed by NATS JetStream KV + Object Store
// (`ABEXT_REGISTRY_<ns>` / `ABEXT_BLOBS_<ns>`) when a NATS adapter is configured, or local
// filesystem storage for standalone `routes: ["local"]`.
func OpenPackageManager(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool) (*extensions.PackageManager, func(), error) {
	stateDir := filepath.Join(cfg.Root(), "state")
	if _, cc, ok := FindNatsAdapterConfig(cfg); ok {
		if pool != nil {
			js, rel, err := pool.Acquire(ctx, cc, env)
			if err != nil {
				return nil, nil, err
			}
			st, err := extensions.NewNatsPackageStoreWithClient(js, cc.Namespace)
			if err != nil {
				rel()
				return nil, nil, err
			}
			return &extensions.PackageManager{Store: st, StateDir: stateDir}, rel, nil
		}
		st, err := extensions.NewNatsPackageStore(ctx, cc, env)
		if err != nil {
			return nil, nil, err
		}
		return &extensions.PackageManager{Store: st, StateDir: stateDir}, func() { _ = st.Close() }, nil
	}
	st := extensions.NewFilePackageStore(stateDir)
	return &extensions.PackageManager{Store: st, StateDir: stateDir}, func() { _ = st.Close() }, nil
}

// OpenReactionStore constructs a durable ReactionStore backed by NATS JetStream KV (`ABREACT_<ns>`)
// when NATS is configured, or atomic local filesystem storage under `<root>/state/reactions/`.
func OpenReactionStore(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool) (reactions.ReactionStore, func(), error) {
	stateDir := filepath.Join(cfg.Root(), "state")
	if _, cc, ok := FindNatsAdapterConfig(cfg); ok {
		if pool != nil {
			js, rel, err := pool.Acquire(ctx, cc, env)
			if err != nil {
				return nil, nil, err
			}
			st, err := reactions.NewNatsReactionStoreWithClient(js, cc.Namespace)
			if err != nil {
				rel()
				return nil, nil, err
			}
			return st, rel, nil
		}
		js, err := natsutil.OpenJetStream(ctx, cc, env)
		if err != nil {
			return nil, nil, err
		}
		st, err := reactions.NewNatsReactionStoreWithClient(js, cc.Namespace)
		if err != nil {
			js.Close()
			return nil, nil, err
		}
		return st, func() { js.Close() }, nil
	}
	st := reactions.NewFileReactionStore(stateDir)
	return st, func() { _ = st.Close() }, nil
}

func (c *Context) reactionStore(ctx context.Context) (reactions.ReactionStore, func(), error) {
	base, closeStore, err := OpenReactionStore(ctx, c.Config, c.Env, c.Pool)
	if err != nil {
		return nil, nil, err
	}
	name, cfg, ok := FindNatsAdapterConfig(c.Config)
	if ad, isNats := c.Adapters[name].(*adapters.NatsAdapter); ok && isNats && !cfg.Provision && c.Identity != nil && c.Identity.Address != "" {
		return reactions.ViaAuthority(base, func(ctx context.Context, req reactions.RoomRequest) (json.RawMessage, error) {
			return ad.RPC(ctx, "room_reactions", req)
		}), closeStore, nil
	}
	return base, closeStore, nil
}

// ReactOptions parameterizes Context.React and Context.Unreact.
type ReactOptions struct {
	TargetID string
	Emoji    string
	Room     string
}

// ReactionsListOptions parameterizes Context.Reactions.
type ReactionsListOptions struct {
	TargetID string
	Room     string
	Actor    string
	Limit    int
}

func (c *Context) resolveReactionTarget(ctx context.Context, idOrPrefix, roomHint string) (targetID, room, thread string, err error) {
	q := strings.TrimSpace(idOrPrefix)
	if q == "" {
		return "", "", "", buserr.New("usage", "reaction requires a target message id")
	}
	room = strings.TrimSpace(roomHint)
	if c.Router != nil {
		var matched []*envelope.Envelope
		seen := map[string]struct{}{}
		addMatch := func(env *envelope.Envelope) {
			if env == nil {
				return
			}
			if env.ID != q && !strings.HasPrefix(env.ID, q) {
				return
			}
			if _, dup := seen[env.ID]; dup {
				return
			}
			seen[env.ID] = struct{}{}
			matched = append(matched, env)
		}
		if rcv, rErr := c.Router.Receive(ctx, router.ReceiveFilter{IncludeHandled: true, DryRun: true}); rErr == nil {
			for _, m := range rcv.Messages {
				addMatch(m.Envelope)
			}
		}
		for _, ad := range c.Adapters {
			if ad == nil || !ad.Capabilities().History {
				continue
			}
			if c.State != nil {
				if paused, _ := c.State.IsPaused(ctx, ad.Name()); paused {
					continue
				}
			}
			addr := c.AddressFor(c.Endpoint, ad)
			if addr == "" {
				addr = c.Router.Self
			}
			if hist, hErr := ad.History(ctx, adapters.HistoryFilter{Address: addr, Box: "outbox", DryRun: true}); hErr == nil {
				for _, m := range hist {
					addMatch(m.Envelope)
				}
			}
		}
		if len(matched) > 1 {
			return "", "", "", buserr.New("usage", fmt.Sprintf("%s matches %d messages; supply a longer prefix or full message id", q, len(matched)))
		}
		if len(matched) == 1 {
			env := matched[0]
			if env.Room != nil && strings.TrimSpace(*env.Room) != "" {
				envRoom := strings.TrimSpace(*env.Room)
				if room != "" && room != envRoom {
					return "", "", "", buserr.New("usage", fmt.Sprintf("message %s belongs to room %s, not %s", env.ID, envRoom, room))
				}
				room = envRoom
			}
			return env.ID, room, env.Thread, nil
		}
	}
	if !envelope.IDRe.MatchString(q) {
		return "", "", "", buserr.New("invalid_id", fmt.Sprintf("invalid target message id %q", q))
	}
	return q, room, "", nil
}

func (c *Context) roomCapableAdapters(ctx context.Context) []adapters.Adapter {
	names := make([]string, 0, len(c.Adapters))
	for name := range c.Adapters {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []adapters.Adapter
	for _, name := range names {
		ad := c.Adapters[name]
		if ad == nil || !ad.Capabilities().Rooms {
			continue
		}
		if _, ok := ad.(adapters.RoomCapable); !ok {
			continue
		}
		if c.State != nil {
			if paused, _ := c.State.IsPaused(ctx, ad.Name()); paused {
				continue
			}
		}
		out = append(out, ad)
	}
	return out
}

func (c *Context) canQueryAdapterRooms(ad adapters.Adapter) bool {
	if ad == nil {
		return false
	}
	if ad.Type() == "nats" {
		return c.Identity != nil
	}
	return true
}

func (c *Context) callerAddresses(ad adapters.Adapter) map[string]struct{} {
	addrs := map[string]struct{}{}
	add := func(s string) {
		if s != "" {
			addrs[s] = struct{}{}
		}
	}
	if ad != nil {
		add(c.AddressFor(c.Endpoint, ad))
		add(ad.Agent())
	}
	add(c.Endpoint)
	if c.Router != nil {
		add(c.Router.Self)
	}
	if c.Identity != nil {
		add(c.Identity.Address)
	}
	return addrs
}

func (c *Context) checkReactionRoomAccess(ctx context.Context, roomName string, requirePrivateMember, rejectArchived bool) error {
	roomName = strings.TrimSpace(roomName)
	if roomName == "" {
		return nil
	}
	ads := c.roomCapableAdapters(ctx)
	if len(ads) == 0 {
		return nil
	}
	queried := false
	sawUnauthNats := false
	for _, ad := range ads {
		if !c.canQueryAdapterRooms(ad) {
			sawUnauthNats = true
			continue
		}
		queried = true
		rc := ad.(adapters.RoomCapable)
		rm, err := rc.VisibleRoom(ctx, roomName)
		if err != nil {
			return err
		}
		if rm == nil {
			continue
		}
		if rejectArchived && rm.State == "archived" {
			return buserr.New("room_archived", fmt.Sprintf("room %s is archived", roomName))
		}
		if requirePrivateMember && rm.Private {
			members, mErr := rc.Members(ctx, roomName)
			if mErr != nil {
				return mErr
			}
			addrs := c.callerAddresses(ad)
			joined := false
			for _, m := range members {
				if m.Status == "member" {
					if _, ok := addrs[m.Address]; ok {
						joined = true
						break
					}
				}
			}
			if !joined {
				return buserr.New("not_member", fmt.Sprintf("not a member of private room %s", roomName))
			}
		}
		return nil
	}
	if !queried && sawUnauthNats {
		return buserr.New("not_member", fmt.Sprintf("cannot verify access to room %s without an authenticated session", roomName))
	}
	return buserr.New("not_member", fmt.Sprintf("room %s is not accessible", roomName))
}

func (c *Context) visibleReactionRooms(ctx context.Context) (map[string]bool, bool, error) {
	ads := c.roomCapableAdapters(ctx)
	if len(ads) == 0 {
		return nil, false, nil
	}
	visible := map[string]bool{}
	for _, ad := range ads {
		if !c.canQueryAdapterRooms(ad) {
			continue
		}
		rc := ad.(adapters.RoomCapable)
		rooms, err := rc.ListRooms(ctx)
		if err != nil {
			return nil, true, err
		}
		for _, r := range rooms {
			visible[r.Name] = true
		}
	}
	return visible, true, nil
}

func (c *Context) reactionActor() (actor, actorKind string, op *identity.OperatorInfo) {
	if c.Identity != nil {
		actor = c.Identity.Address
		actorKind = c.Identity.ActorKind
		op = identity.CloneOperator(c.Identity.Operator)
	}
	if actor == "" && c.Router != nil {
		actor = c.Router.Self
	}
	if actor == "" {
		actor = c.Agent
	}
	if actorKind == "" {
		actorKind = identity.ActorKindAgent
	}
	return actor, actorKind, op
}

func (c *Context) mutateReaction(ctx context.Context, opts ReactOptions, add bool) (map[string]any, error) {
	if c.State != nil {
		if paused, _ := c.State.IsPaused(ctx, "ALL"); paused {
			return nil, buserr.New("paused", "all adapters are paused; cannot update reactions")
		}
	}
	if hits := secrets.ScanFields(map[string]any{"emoji": opts.Emoji, "room": opts.Room}); len(hits) > 0 {
		if c.Events != nil {
			_, _ = c.Events.Emit(events.CreateInput{
				Type:   "reaction.secret_blocked",
				Tier:   "warn",
				Source: "reactions",
				Data:   map[string]any{"field": hits[0].Field, "rule": hits[0].Rule},
			})
		}
		return nil, buserr.New("secret_detected", fmt.Sprintf("refused: reaction %s looks like it contains a secret (%s). Nothing was updated.", hits[0].Field, hits[0].Rule))
	}
	targetID, room, thread, err := c.resolveReactionTarget(ctx, opts.TargetID, opts.Room)
	if err != nil {
		return nil, err
	}
	return c.applyReaction(ctx, opts.Emoji, targetID, room, thread, add)
}

// applyReaction takes an admitted target or an exact result from resolveReactionTarget.
func (c *Context) applyReaction(ctx context.Context, emoji, targetID, room, thread string, add bool) (map[string]any, error) {
	actor, actorKind, op := c.reactionActor()
	if actor == "" {
		return nil, buserr.New("bad_identity", "no active session identity for reaction")
	}
	store, closeStore, err := c.reactionStore(ctx)
	if err != nil {
		return nil, err
	}
	defer closeStore()

	existing, gErr := store.Get(ctx, targetID)
	if gErr != nil {
		return nil, gErr
	}
	if existing != nil && strings.TrimSpace(existing.Room) != "" {
		existingRoom := strings.TrimSpace(existing.Room)
		if err := c.checkReactionRoomAccess(ctx, existingRoom, true, true); err != nil {
			return nil, err
		}
		if room != "" && room != existingRoom {
			return nil, buserr.New("usage", fmt.Sprintf("message %s belongs to room %s, not %s", targetID, existingRoom, room))
		}
		room = existingRoom
	} else if room != "" {
		if err := c.checkReactionRoomAccess(ctx, room, true, true); err != nil {
			return nil, err
		}
	}

	in := reactions.MutateInput{
		TargetID:  targetID,
		Room:      room,
		Thread:    thread,
		Emoji:     emoji,
		Actor:     actor,
		ActorKind: actorKind,
		Operator:  op,
	}
	var res *reactions.MutateResult
	if add {
		res, err = store.Add(ctx, in)
	} else {
		res, err = store.Remove(ctx, in)
	}
	if err != nil {
		return nil, err
	}

	if res.Changed && c.Events != nil {
		evType := "reaction.added"
		action := "add"
		if !add {
			evType = "reaction.removed"
			action = "remove"
		}
		actorCopy := actor
		_, _ = c.Events.Emit(events.CreateInput{
			Type:   evType,
			Tier:   "info",
			Source: "reactions",
			Actor:  &actorCopy,
			Data: map[string]any{
				"action":     action,
				"target_id":  res.TargetID,
				"room":       res.Room,
				"thread":     res.Thread,
				"emoji":      res.Emoji,
				"unicode":    res.Unicode,
				"actor":      actor,
				"actor_kind": actorKind,
				"operator":   op,
			},
		})
	}

	actionKey := "added"
	if !add {
		actionKey = "removed"
	}
	return map[string]any{
		"ok":              true,
		actionKey:         res.Changed,
		"target_id":       res.TargetID,
		"room":            res.Room,
		"thread":          res.Thread,
		"emoji":           res.Emoji,
		"unicode":         res.Unicode,
		"actor":           res.Actor,
		"storage_backend": store.Backend(),
		"bucket":          store.Bucket(),
		"summary":         res.Summary,
	}, nil
}

// React adds an idempotent Slack-style emoji reaction to a target message without polluting inbox unread counts.
func (c *Context) React(ctx context.Context, opts ReactOptions) (map[string]any, error) {
	return c.mutateReaction(ctx, opts, true)
}

// Unreact removes the caller's emoji reaction from a target message (idempotent).
func (c *Context) Unreact(ctx context.Context, opts ReactOptions) (map[string]any, error) {
	return c.mutateReaction(ctx, opts, false)
}

// Reactions lists aggregated reactions for one target message, a room, or all visible reacted messages.
func (c *Context) Reactions(ctx context.Context, opts ReactionsListOptions) (map[string]any, error) {
	if c.Identity == nil && opts.TargetID == "" && opts.Room == "" && opts.Actor == "" {
		name, cfg, ok := FindNatsAdapterConfig(c.Config)
		if ad, isNats := c.Adapters[name].(*adapters.NatsAdapter); ok && isNats && !cfg.Provision {
			data, err := ad.RPC(ctx, "room_seen", reactions.PassiveRequest{})
			if err != nil {
				return nil, err
			}
			var result reactions.RoomResponse
			if err = json.Unmarshal(data, &result); err != nil {
				return nil, err
			}
			if opts.Limit > 0 && len(result.Rows) > opts.Limit {
				result.Rows = result.Rows[:opts.Limit]
			}
			if result.Rows == nil {
				result.Rows = []reactions.ReactionSummary{}
			}
			return map[string]any{"storage_backend": "nats-jetstream", "reactions": result.Rows}, nil
		}
	}
	store, closeStore, err := c.reactionStore(ctx)
	if err != nil {
		return nil, err
	}
	defer closeStore()

	reqRoom := strings.TrimSpace(opts.Room)
	if reqRoom != "" {
		if err := c.checkReactionRoomAccess(ctx, reqRoom, false, false); err != nil {
			return nil, err
		}
	}

	targetID := strings.TrimSpace(opts.TargetID)
	if targetID != "" {
		resolved, resolvedRoom, _, rErr := c.resolveReactionTarget(ctx, targetID, reqRoom)
		if rErr != nil {
			return nil, rErr
		}
		if resolvedRoom != "" && resolvedRoom != reqRoom {
			if err := c.checkReactionRoomAccess(ctx, resolvedRoom, false, false); err != nil {
				return nil, err
			}
		}
		sum, gErr := store.Get(ctx, resolved)
		if gErr != nil {
			return nil, gErr
		}
		if sum != nil && strings.TrimSpace(sum.Room) != "" {
			if err := c.checkReactionRoomAccess(ctx, sum.Room, false, false); err != nil {
				return nil, err
			}
		}
		list := []reactions.ReactionSummary{}
		if sum != nil && sum.Total > 0 {
			list = []reactions.ReactionSummary{*sum}
		}
		return map[string]any{
			"storage_backend": store.Backend(),
			"bucket":          store.Bucket(),
			"target_id":       resolved,
			"summary":         sum,
			"reactions":       list,
		}, nil
	}

	var visible map[string]bool
	enforced := false
	listLimit := opts.Limit
	if reqRoom == "" {
		visible, enforced, err = c.visibleReactionRooms(ctx)
		if err != nil {
			return nil, err
		}
		if enforced {
			listLimit = 0
		}
	}

	items, err := store.List(ctx, reactions.ListFilter{
		Room:  reqRoom,
		Actor: strings.TrimSpace(opts.Actor),
		Limit: listLimit,
	})
	if err != nil {
		return nil, err
	}
	if enforced && reqRoom == "" {
		filtered := make([]reactions.ReactionSummary, 0, len(items))
		for _, item := range items {
			if item.Room != "" && !visible[item.Room] {
				continue
			}
			filtered = append(filtered, item)
			if opts.Limit > 0 && len(filtered) >= opts.Limit {
				break
			}
		}
		items = filtered
	}
	if items == nil {
		items = []reactions.ReactionSummary{}
	}
	return map[string]any{
		"storage_backend": store.Backend(),
		"bucket":          store.Bucket(),
		"room":            reqRoom,
		"reactions":       items,
	}, nil
}

// CreateExtensionHost wires an ExtensionHost over the configured NATS backbone, File/Memory
// ExtensionStore, static `config.json` extensions, and JetStream/filesystem installed packages.
func CreateExtensionHost(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, nameFilter string) (*extensions.ExtensionHost, error) {
	return CreateExtensionHostWithPool(ctx, cfg, env, sess, proto, evBus, nil, nameFilter)
}

// OpenNatsJS acquires a pooled or standalone JetStream client and namespace for extension/control ops.
func OpenNatsJS(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool) (*natsutil.JSClient, natsutil.ClientConfig, func(), error) {
	_, cc, ok := FindNatsAdapterConfig(cfg)
	if !ok {
		return nil, natsutil.ClientConfig{}, nil, buserr.New("bad_config", "no NATS adapter configured")
	}
	if pool != nil {
		js, rel, err := pool.Acquire(ctx, cc, env)
		if err != nil {
			return nil, natsutil.ClientConfig{}, nil, err
		}
		return js, cc, rel, nil
	}
	js, err := natsutil.OpenJetStream(ctx, cc, env)
	if err != nil {
		return nil, natsutil.ClientConfig{}, nil, err
	}
	return js, cc, func() { js.Close() }, nil
}

// SetExtensionPaused persists extension pause state to local state AND (when NATS is configured)
// to the shared JetStream `ABEXT_CHECKPOINT_<ns>` KV bucket watched by ExtensionSupervisor.
func SetExtensionPaused(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool, name string, paused bool) error {
	fileStore := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), false)
	defer func() { _ = fileStore.Close() }()
	if err := fileStore.SetPaused(ctx, name, paused); err != nil {
		return err
	}
	if js, cc, rel, err := OpenNatsJS(ctx, cfg, env, pool); err == nil {
		defer rel()
		if buckets, bErr := natsutil.ExtensionPackageBuckets(cc.Namespace); bErr == nil {
			if kvStore, kErr := extensions.NewKVExtensionStore(ctx, extensions.KVStoreOptions{
				Client:       js,
				ClientConfig: cc,
				Env:          env,
				Bucket:       buckets.Checkpoint,
				DLQBucket:    buckets.DLQ,
				Prefix:       "ext",
			}); kErr == nil {
				defer func() { _ = kvStore.Close() }()
				if err := kvStore.SetPaused(ctx, name, paused); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// FetchExtensionLogs queries the active ExtensionSupervisor Control Bus RPC for scrubbed stderr logs,
// falling back to `ABEXT_STATE_<ns>` cached `recent_stderr` when the extension is stopped/quarantined.
func FetchExtensionLogs(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool, name string, lines int) (map[string]any, error) {
	if lines <= 0 {
		lines = 100
	}
	js, cc, rel, err := OpenNatsJS(ctx, cfg, env, pool)
	if err != nil {
		return nil, err
	}
	defer rel()
	resp, rpcErr := extensions.ControlExtension(ctx, js, cc.Namespace, name, "logs", map[string]any{"lines": lines})
	if rpcErr == nil {
		return resp, nil
	}
	_, states, sErr := extensions.ListSupervisorSnapshots(ctx, js, cc.Namespace)
	if sErr == nil {
		if st, ok := states[name]; ok {
			outLines := st.RecentStderr
			if outLines == nil {
				outLines = []string{}
			}
			if len(outLines) > lines {
				outLines = outLines[len(outLines)-lines:]
			}
			return map[string]any{
				"ok":            true,
				"name":          name,
				"supervisor_id": st.SupervisorID,
				"fsm_state":     st.FSMState,
				"last_error":    st.LastError,
				"lines":         outLines,
				"source":        "state_snapshot",
			}, nil
		}
	}
	return nil, rpcErr
}

// SupervisorStatusSnapshot returns all active supervisor node heartbeats and supervised extension states.
func SupervisorStatusSnapshot(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool) (map[string]any, error) {
	js, cc, rel, err := OpenNatsJS(ctx, cfg, env, pool)
	if err != nil {
		return nil, err
	}
	defer rel()
	buckets, err := natsutil.ExtensionPackageBuckets(cc.Namespace)
	if err != nil {
		return nil, err
	}
	nodes, states, err := extensions.ListSupervisorSnapshots(ctx, js, cc.Namespace)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"namespace":  cc.Namespace,
		"buckets":    buckets,
		"nodes":      nodes,
		"extensions": states,
	}, nil
}

// CheckExtensionHealth queries active ExtensionSupervisor Control Bus health RPCs for supervised
// NATS packages first (avoiding spawning duplicate local subprocesses on remote/UI clients),
// merging with local static config.json extensions and falling back locally when no supervisor responds.
func CheckExtensionHealth(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, pool *natsutil.ConnectionPool, nameFilter string) (map[string]any, error) {
	extCfg, _ := cfg.Raw["extensions"].(map[string]any)
	isStatic := nameFilter != "" && extCfg != nil && extCfg[nameFilter] != nil

	// 1. Named supervised extension -> query active ExtensionSupervisor Control Bus first!
	if nameFilter != "" && !isStatic {
		if js, cc, rel, err := OpenNatsJS(ctx, cfg, env, pool); err == nil {
			defer rel()
			if resp, rpcErr := extensions.ControlExtension(ctx, js, cc.Namespace, nameFilter, "health", nil); rpcErr == nil && resp != nil {
				okVal, _ := resp["ok"].(bool)
				extEntry := map[string]any{"ok": okVal}
				if hm, _ := resp["health"].(map[string]any); hm != nil {
					for k, v := range hm {
						extEntry[k] = v
					}
				}
				if d, _ := resp["detail"].(string); d != "" {
					extEntry["detail"] = d
				}
				if e, _ := resp["error"].(string); e != "" {
					extEntry["error"] = e
				}
				supID := ""
				if st, _ := resp["state"].(map[string]any); st != nil {
					if fs, _ := st["fsm_state"].(string); fs != "" {
						extEntry["fsm_state"] = fs
					}
					if sid, _ := st["supervisor_id"].(string); sid != "" {
						supID = sid
						extEntry["supervisor_id"] = sid
					}
				} else if fs, _ := resp["fsm_state"].(string); fs != "" {
					extEntry["fsm_state"] = fs
				}
				out := map[string]any{
					"ok":         okVal,
					"source":     "supervisor",
					"extensions": map[string]any{nameFilter: extEntry},
				}
				if supID != "" {
					out["supervisor_id"] = supID
				}
				return out, nil
			}
		}
	}

	// 2. Wildcard health on a NATS cluster with active supervisor -> check static locally + supervised via Control Bus!
	if nameFilter == "" {
		if js, cc, rel, err := OpenNatsJS(ctx, cfg, env, pool); err == nil {
			nodes, states, sErr := extensions.ListSupervisorSnapshots(ctx, js, cc.Namespace)
			if sErr == nil && (len(nodes) > 0 || len(states) > 0) {
				defer rel()
				allOK := true
				merged := map[string]any{}
				if len(extCfg) > 0 {
					if sh, _, shErr := CreateStaticExtensionHostFaultIsolated(ctx, cfg, env, sess, proto, evBus, pool, nil); shErr == nil {
						if rep, hErr := sh.Health(ctx); hErr == nil {
							if rOK, _ := rep["ok"].(bool); !rOK {
								allOK = false
							}
							if em, _ := rep["extensions"].(map[string]any); em != nil {
								for k, v := range em {
									merged[k] = v
								}
							}
						}
						_ = sh.Close(ctx)
					}
				}
				supNames := make([]string, 0, len(states))
				for n := range states {
					supNames = append(supNames, n)
				}
				sort.Strings(supNames)
				for _, n := range supNames {
					st := states[n]
					if resp, rpcErr := extensions.ControlExtension(ctx, js, cc.Namespace, n, "health", nil); rpcErr == nil && resp != nil {
						okVal, _ := resp["ok"].(bool)
						if !okVal {
							allOK = false
						}
						entry := map[string]any{"ok": okVal, "fsm_state": st.FSMState, "supervisor_id": st.SupervisorID}
						if hm, _ := resp["health"].(map[string]any); hm != nil {
							for k, v := range hm {
								entry[k] = v
							}
						}
						merged[n] = entry
					} else {
						okVal := st.FSMState == extensions.FSMReady || st.FSMState == extensions.FSMPaused || st.FSMState == extensions.FSMStopped
						if !okVal {
							allOK = false
						}
						entry := map[string]any{"ok": okVal, "fsm_state": st.FSMState, "supervisor_id": st.SupervisorID}
						if st.LastError != "" {
							entry["detail"] = st.LastError
						}
						merged[n] = entry
					}
				}
				return map[string]any{
					"ok":         allOK,
					"source":     "supervisor",
					"extensions": merged,
				}, nil
			}
			rel()
		}
	}

	// 3. Fallback: local static or offline ExtensionHost health probe.
	host, err := CreateExtensionHostWithPool(ctx, cfg, env, sess, proto, evBus, pool, nameFilter)
	if err != nil {
		return nil, err
	}
	defer func() { _ = host.Close(ctx) }()
	return host.Health(ctx)
}

func openNatsKVExtensionStore(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool) (*extensions.KVExtensionStore, func(), error) {
	js, cc, rel, err := OpenNatsJS(ctx, cfg, env, pool)
	if err != nil {
		return nil, nil, err
	}
	buckets, err := natsutil.ExtensionPackageBuckets(cc.Namespace)
	if err != nil {
		rel()
		return nil, nil, err
	}
	kvStore, err := extensions.NewKVExtensionStore(ctx, extensions.KVStoreOptions{
		Client:       js,
		ClientConfig: cc,
		Env:          env,
		Bucket:       buckets.Checkpoint,
		DLQBucket:    buckets.DLQ,
		Prefix:       "ext",
	})
	if err != nil {
		rel()
		return nil, nil, err
	}
	return kvStore, func() {
		_ = kvStore.Close()
		rel()
	}, nil
}

// ListExtensionDeadLetters merges local filesystem DLQ items with JetStream `ABEXT_DLQ_<ns>` items
// across static config.json extensions and persisted installed extension packages.
func ListExtensionDeadLetters(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool, nameFilter string, limit int) ([]extensions.DeadLetterRecord, error) {
	names := []string{}
	seenNames := map[string]struct{}{}
	if nameFilter != "" {
		names = []string{nameFilter}
	} else {
		if extCfg, _ := cfg.Raw["extensions"].(map[string]any); extCfg != nil {
			for n := range extCfg {
				names = append(names, n)
				seenNames[n] = struct{}{}
			}
		}
		if pm, pmClose, pmErr := OpenPackageManager(ctx, cfg, env, pool); pmErr == nil && pm != nil {
			if recs, lErr := pm.Store.ListRecords(ctx); lErr == nil {
				for _, r := range recs {
					if _, dup := seenNames[r.Name]; !dup {
						names = append(names, r.Name)
						seenNames[r.Name] = struct{}{}
					}
				}
			}
			pmClose()
		}
		sort.Strings(names)
	}

	items := []extensions.DeadLetterRecord{}
	seenIDs := map[string]struct{}{}
	addRows := func(list []extensions.DeadLetterRecord) {
		for _, rec := range list {
			key := rec.Extension + "\x00" + rec.ID
			if _, dup := seenIDs[key]; dup {
				continue
			}
			seenIDs[key] = struct{}{}
			items = append(items, rec)
		}
	}

	fileStore := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), true)
	defer func() { _ = fileStore.Close() }()
	for _, n := range names {
		list, lErr := fileStore.ListDeadLetters(ctx, n, 0)
		if lErr != nil && nameFilter != "" {
			return nil, lErr
		}
		addRows(list)
	}

	if kvStore, kvClose, kvErr := openNatsKVExtensionStore(ctx, cfg, env, pool); kvErr == nil {
		defer kvClose()
		for _, n := range names {
			if list, lErr := kvStore.ListDeadLetters(ctx, n, 0); lErr == nil {
				addRows(list)
			}
		}
	}

	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// PurgeExtensionDeadLetters clears DLQ items from both local filesystem state and JetStream `ABEXT_DLQ_<ns>`
// (notifying the active ExtensionSupervisor via Control Bus `dlq_purge` when running).
func PurgeExtensionDeadLetters(ctx context.Context, cfg *config.Config, env map[string]string, pool *natsutil.ConnectionPool, name string) (int, error) {
	total := 0
	fileStore := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), false)
	defer func() { _ = fileStore.Close() }()
	nFile, err := fileStore.ClearDeadLetters(ctx, name)
	if err != nil {
		return 0, err
	}
	total += nFile

	if js, cc, rel, jErr := OpenNatsJS(ctx, cfg, env, pool); jErr == nil {
		defer rel()
		if resp, rpcErr := extensions.ControlExtension(ctx, js, cc.Namespace, name, "dlq_purge", nil); rpcErr == nil && resp != nil && resp["ok"] == true {
			if np, ok := resp["purged"].(float64); ok {
				total += int(np)
			}
			return total, nil
		}
		if buckets, bErr := natsutil.ExtensionPackageBuckets(cc.Namespace); bErr == nil {
			if kvStore, kErr := extensions.NewKVExtensionStore(ctx, extensions.KVStoreOptions{
				Client:       js,
				ClientConfig: cc,
				Env:          env,
				Bucket:       buckets.Checkpoint,
				DLQBucket:    buckets.DLQ,
				Prefix:       "ext",
			}); kErr == nil {
				defer func() { _ = kvStore.Close() }()
				if nKV, cErr := kvStore.ClearDeadLetters(ctx, name); cErr == nil {
					total += nKV
				}
			}
		}
	}
	return total, nil
}

// ReplayExtensionDeadLetters delegates DLQ replay to the active ExtensionSupervisor Control Bus RPC
// (`dlq_replay`) when available, falling back to local ExtensionHost replay otherwise.
func ReplayExtensionDeadLetters(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, pool *natsutil.ConnectionPool, name, idFilter string, limit int) (map[string]any, error) {
	extCfg, _ := cfg.Raw["extensions"].(map[string]any)
	isStatic := extCfg != nil && extCfg[name] != nil

	if !isStatic {
		if js, cc, rel, jErr := OpenNatsJS(ctx, cfg, env, pool); jErr == nil {
			defer rel()
			params := map[string]any{}
			if idFilter != "" {
				params["id"] = idFilter
			}
			if limit > 0 {
				params["limit"] = limit
			}
			if resp, rpcErr := extensions.ControlExtension(ctx, js, cc.Namespace, name, "dlq_replay", params); rpcErr == nil && resp != nil {
				if resp["ok"] == true {
					if rMap, ok := resp["result"].(map[string]any); ok && rMap != nil {
						rMap["source"] = "supervisor"
						return rMap, nil
					}
					return resp, nil
				}
				if errStr, _ := resp["error"].(string); errStr != "" {
					return nil, buserr.New("bad_extension", errStr)
				}
			}
		}
	}

	host, err := CreateExtensionHostWithPool(ctx, cfg, env, sess, proto, evBus, pool, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = host.Close(ctx) }()
	if err := host.Start(ctx); err != nil {
		return nil, err
	}
	return host.ReplayDeadLetters(ctx, name, idFilter, limit)
}

// CreateExtensionHostWithPool builds ExtensionHost reusing an optional pooled NATS connection.
func CreateExtensionHostWithPool(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, pool *natsutil.ConnectionPool, nameFilter string) (*extensions.ExtensionHost, error) {
	host, _, err := buildExtensionHost(ctx, cfg, env, sess, proto, evBus, pool, nameFilter, false, true, nil)
	return host, err
}

// CreateExtensionHostFaultIsolated builds an ExtensionHost for long-running server daemons
// (`service`, `nats serve`), isolating per-extension build/hydration/runtime failures into the
// returned failed map so one broken or runtime-incompatible extension never prevents healthy
// extensions or the Messaging Authority from starting.
func CreateExtensionHostFaultIsolated(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, pool *natsutil.ConnectionPool) (*extensions.ExtensionHost, map[string]string, error) {
	return buildExtensionHost(ctx, cfg, env, sess, proto, evBus, pool, "", true, true, nil)
}

// CreateStaticExtensionHostFaultIsolated builds a fault-isolated ExtensionHost containing ONLY
// static `config.json` extensions (used when JetStream packages are managed live by ExtensionSupervisor).
func CreateStaticExtensionHostFaultIsolated(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, pool *natsutil.ConnectionPool, dir identity.Directory) (*extensions.ExtensionHost, map[string]string, error) {
	return buildExtensionHost(ctx, cfg, env, sess, proto, evBus, pool, "", true, false, dir)
}

func buildExtensionHost(ctx context.Context, cfg *config.Config, env map[string]string, sess *identity.Session, proto *protocol.Runtime, evBus *events.BusEventBus, pool *natsutil.ConnectionPool, nameFilter string, faultIsolate, includePackages bool, dir identity.Directory) (*extensions.ExtensionHost, map[string]string, error) {
	extCfg, _ := cfg.Raw["extensions"].(map[string]any)
	var src extensions.EventSource
	if natsName, cc, ok := FindNatsAdapterConfig(cfg); ok {
		src = extensions.NewNatsEventSource(extensions.NatsEventSourceOptions{
			Name:     natsName,
			Config:   cc,
			Env:      env,
			Agent:    cfg.Agent(),
			Identity: sess,
		})
	}
	if src == nil {
		src = extensions.NewMemoryEventSource("local")
	}

	failed := map[string]string{}

	// Reconcile persisted installed extension packages (JetStream KV + Object Store or local fallback).
	var installed []*extensions.InstalledExtensionRecord
	var pm *extensions.PackageManager
	if includePackages {
		var pmClose func()
		var pmErr error
		pm, pmClose, pmErr = OpenPackageManager(ctx, cfg, env, pool)
		if pmErr == nil && pm != nil {
			defer pmClose()
			recs, lErr := pm.Store.ListRecords(ctx)
			if lErr == nil {
				installed = recs
			} else if !faultIsolate && nameFilter != "" && (extCfg == nil || extCfg[nameFilter] == nil) {
				return nil, nil, lErr
			} else if faultIsolate {
				failed["_packages"] = secrets.ScrubText(lErr.Error())
			}
		} else if pmErr != nil {
			if !faultIsolate && nameFilter != "" && (extCfg == nil || extCfg[nameFilter] == nil) {
				return nil, nil, pmErr
			} else if faultIsolate {
				failed["_packages"] = secrets.ScrubText(pmErr.Error())
			}
		}
	}

	if nameFilter != "" {
		foundStatic := extCfg != nil && extCfg[nameFilter] != nil
		foundInstalled := false
		for _, r := range installed {
			if r.Name == nameFilter {
				foundInstalled = true
				break
			}
		}
		if !foundStatic && !foundInstalled {
			return nil, nil, buserr.New("not_found", "unknown extension "+nameFilter)
		}
	}

	store := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), false)
	host := extensions.NewExtensionHost(extensions.HostOptions{
		EventSource:          src,
		Store:                store,
		Identity:             sess,
		Protocol:             proto,
		Events:               evBus,
		AttachRuntimeOnStart: true,
	})

	admins := resolveRoomAdmins(cfg.Raw)
	registered := map[string]struct{}{}
	var names []string
	for n := range extCfg {
		if nameFilter == "" || n == nameFilter {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		rawCfg, _ := extCfg[n].(map[string]any)
		ext, err := extensions.CreateExtension(n, rawCfg, extensions.FactoryDeps{
			VerifyEnvelope: func(e *envelope.Envelope) bool {
				if sess != nil {
					return sess.VerifyEnvelope(e)
				}
				return identity.VerifyDirectoryEnvelope(ctx, dir, e)
			},
			Agent:  cfg.Agent(),
			Admins: admins,
			Env:    env,
		})
		if err != nil {
			if faultIsolate {
				failed[n] = secrets.ScrubText(err.Error())
				continue
			}
			_ = host.Close(ctx)
			return nil, nil, err
		}
		if wt, ok := ext.(*extensions.WiretapExtension); ok && rawCfg != nil {
			if rawFmt, hasFmt := rawCfg["format"]; hasFmt && rawFmt != nil {
				fmtStr, isStr := rawFmt.(string)
				if !isStr {
					err := buserr.New("bad_config", fmt.Sprintf("wiretap extension %q format must be a string", n))
					if faultIsolate {
						failed[n] = secrets.ScrubText(err.Error())
						continue
					}
					_ = host.Close(ctx)
					return nil, nil, err
				}
				if fErr := wt.SetFormat(fmtStr); fErr != nil {
					if faultIsolate {
						failed[n] = secrets.ScrubText(fErr.Error())
						continue
					}
					_ = host.Close(ctx)
					return nil, nil, fErr
				}
			}
		}
		if err := host.Register(ext); err != nil {
			if faultIsolate {
				failed[n] = secrets.ScrubText(err.Error())
				continue
			}
			_ = host.Close(ctx)
			return nil, nil, err
		}
		registered[n] = struct{}{}
	}

	// Register persisted installed packages (hydrating offline from JetStream Object Store / blob store).
	if pm != nil {
		for _, rec := range installed {
			if _, exists := registered[rec.Name]; exists {
				continue
			}
			if nameFilter != "" && rec.Name != nameFilter {
				continue
			}
			if nameFilter == "" && !rec.Enabled {
				continue
			}
			ext, err := pm.BuildExtension(ctx, rec, env)
			if err != nil {
				if faultIsolate {
					failed[rec.Name] = secrets.ScrubText(err.Error())
					continue
				}
				_ = host.Close(ctx)
				return nil, nil, err
			}
			if err := host.Register(ext); err != nil {
				if faultIsolate {
					failed[rec.Name] = secrets.ScrubText(err.Error())
					continue
				}
				_ = host.Close(ctx)
				return nil, nil, err
			}
			registered[rec.Name] = struct{}{}
		}
	}
	if len(failed) == 0 {
		failed = nil
	}
	return host, failed, nil
}

// ParseTTLDuration parses seconds or `<n>[smhd]` durations cleanly.
func ParseTTLDuration(raw string) (*float64, error) {
	if raw == "" {
		return nil, nil
	}
	mult := 1.0
	numStr := raw
	last := raw[len(raw)-1]
	switch last {
	case 's':
		numStr = raw[:len(raw)-1]
	case 'm':
		mult = 60
		numStr = raw[:len(raw)-1]
	case 'h':
		mult = 3600
		numStr = raw[:len(raw)-1]
	case 'd':
		mult = 86400
		numStr = raw[:len(raw)-1]
	}
	n, err := strconv.ParseFloat(numStr, 64)
	if err != nil || n < 0 {
		return nil, buserr.New("usage", fmt.Sprintf(`--ttl "%s": use seconds or a number with s, m, h or d`, raw))
	}
	val := n * mult
	return &val, nil
}

// ArchiveSubject closes every open room matching subject across adapters.
func (c *Context) ArchiveSubject(ctx context.Context, subject string) ([]map[string]any, error) {
	rooms, err := c.Router.Rooms.ListRooms(ctx, router.ListRoomsOptions{State: "open"})
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, rm := range rooms {
		// Adapter-backed rows carry a pointer. Persisted rows carry a string.
		value := rm["subject"]
		if ptr, ok := value.(*string); ok && ptr != nil {
			value = *ptr
		}
		if value != subject {
			continue
		}
		name, _ := rm["name"].(string)
		_, err := c.Router.Rooms.Archive(ctx, name)
		if err != nil {
			out = append(out, map[string]any{"room": name, "ok": false, "error": err.Error()})
		} else {
			out = append(out, map[string]any{"room": name, "ok": true})
		}
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out, nil
}

// SyncRooms reconciles local room state across configured RoomCapable adapters.
func (c *Context) SyncRooms(ctx context.Context, singleRoom string) (map[string]any, error) {
	var merged []string
	var errs []map[string]any
	seenVisible := map[string]bool{}
	anyCapable := false
	for _, ad := range c.Adapters {
		rc, ok := ad.(adapters.RoomCapable)
		if !ok {
			continue
		}
		anyCapable = true
		var list []adapters.Room
		if singleRoom != "" {
			r, err := rc.VisibleRoom(ctx, singleRoom)
			if err != nil {
				errs = append(errs, map[string]any{"adapter": ad.Name(), "error": err.Error()})
				continue
			}
			if r != nil {
				list = append(list, *r)
			}
		} else {
			l, err := rc.ListRooms(ctx)
			if err != nil {
				errs = append(errs, map[string]any{"adapter": ad.Name(), "error": err.Error()})
				continue
			}
			list = l
		}
		for _, r := range list {
			seenVisible[r.Name] = true
			raw := map[string]any{
				"name":       r.Name,
				"purpose":    r.Purpose,
				"subject":    r.Subject,
				"private":    r.Private,
				"owner":      r.Owner,
				"state":      r.State,
				"created_at": r.CreatedAt,
				"refs":       r.Refs,
			}
			if err := c.State.PutRoom(ctx, raw); err == nil && !slices.Contains(merged, r.Name) {
				merged = append(merged, r.Name)
			}
		}
	}
	if anyCapable && len(errs) == 0 && c.State != nil {
		if singleRoom != "" {
			if !seenVisible[singleRoom] {
				_ = c.State.DeleteRoom(ctx, singleRoom)
			}
		} else if cached, err := c.State.ListRooms(ctx); err == nil {
			for _, cr := range cached {
				if name, _ := cr["name"].(string); name != "" && !seenVisible[name] {
					_ = c.State.DeleteRoom(ctx, name)
				}
			}
		}
	}
	if merged == nil {
		merged = []string{}
	}
	if errs == nil {
		errs = []map[string]any{}
	}
	return map[string]any{"merged": merged, "errors": errs}, nil
}

// RoomCreatePayload mirrors Node `room_create` output shape cleanly.
func RoomCreatePayload(res *adapters.CreateRoomResult, _ bool) map[string]any {
	return map[string]any{
		"room":     res.Room,
		"created":  res.Created,
		"adapters": map[string]any{},
		"skipped":  []any{},
	}
}

// NatsGrantsOptions parameterizes ComputeNatsGrants across CLI and MCP.
type NatsGrantsOptions struct {
	Role           string
	Namespace      string
	Agent          string
	InboxPrefix    string
	Bucket         string
	Bridge         bool
	Write          *bool
	ResolveAgentFn func(ctx context.Context) string
}

// ComputeNatsGrants computes least-privilege NATS publish/subscribe subject allowlists
// for agent, authority, extension, mailbox, directory, reactions, and supervisor roles.
func ComputeNatsGrants(ctx context.Context, cfg *config.Config, opts NatsGrantsOptions) (map[string]any, error) {
	role := strings.TrimSpace(opts.Role)
	if role == "" {
		return nil, buserr.New("usage", "nats grants requires a role (agent|authority|extension|mailbox|directory|reactions|supervisor)")
	}
	ns := strings.TrimSpace(opts.Namespace)
	if ns == "" && cfg != nil {
		if _, cc, ok := FindNatsAdapterConfig(cfg); ok && cc.Namespace != "" {
			ns = cc.Namespace
		}
	}
	var err error
	ns, err = natsutil.ValidateNamespace(ns)
	if err != nil {
		return nil, err
	}
	agent := strings.TrimSpace(opts.Agent)
	if agent == "" && (role == "agent" || role == "mailbox") {
		if cfg != nil {
			agent = cfg.Agent()
		}
		if agent == "" && opts.ResolveAgentFn != nil {
			agent = strings.TrimSpace(opts.ResolveAgentFn(ctx))
		}
	}
	inboxPrefix := strings.TrimSpace(opts.InboxPrefix)
	bucket := strings.TrimSpace(opts.Bucket)

	var perms natsutil.PermissionSet
	switch role {
	case "agent":
		if agent == "" {
			return nil, buserr.New("usage", "nats grants for role=agent requires agent")
		}
		perms = natsutil.MessagingGrants(natsutil.MessagingGrantsOptions{
			Namespace:   ns,
			Agent:       agent,
			InboxPrefix: inboxPrefix,
		})
	case "authority":
		perms = natsutil.AuthorityGrants(natsutil.AuthorityGrantsOptions{
			Namespace: ns,
			Inbox:     inboxPrefix,
		})
	case "extension":
		var agents []string
		if agent != "" {
			agents = []string{agent}
		}
		perms = natsutil.ExtensionGrants(natsutil.ExtensionGrantsOptions{
			Namespace: ns,
			Bridge:    opts.Bridge,
			Agents:    agents,
			Inbox:     inboxPrefix,
		})
	case "mailbox":
		if agent == "" {
			return nil, buserr.New("usage", "nats grants for role=mailbox requires agent")
		}
		perms = natsutil.MailboxGrants(natsutil.MailboxGrantsOptions{
			Bucket: bucket,
			Agent:  agent,
			Inbox:  inboxPrefix,
		})
	case "directory":
		perms = natsutil.DirectoryGrants(natsutil.DirectoryGrantsOptions{
			Bucket: bucket,
			Write:  opts.Write,
			Inbox:  inboxPrefix,
		})
	case "reactions":
		perms = natsutil.ReactionGrants(natsutil.ReactionGrantsOptions{
			Namespace: ns,
			Write:     opts.Write,
			Inbox:     inboxPrefix,
		})
	case "supervisor":
		perms = natsutil.SupervisorGrants(natsutil.SupervisorGrantsOptions{
			Namespace: ns,
			Write:     opts.Write,
			Inbox:     inboxPrefix,
		})
	default:
		return nil, buserr.New("usage", "unknown nats grants role: "+role)
	}

	nullIfEmpty := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	return map[string]any{
		"role":         role,
		"namespace":    ns,
		"agent":        nullIfEmpty(agent),
		"bucket":       nullIfEmpty(bucket),
		"inbox_prefix": nullIfEmpty(inboxPrefix),
		"permissions":  perms,
		"publish":      perms.Publish,
		"subscribe":    perms.Subscribe,
	}, nil
}

func sha256StringHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func init() {
	_ = os.DevNull
}
