package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/time/rate"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	// Path is the one address that agents connect to.
	Path = "/v1/live"

	closeUnauthorized websocket.StatusCode = 4401
	closeReplaced     websocket.StatusCode = 4409

	maxFrameBytes = 256 << 10
	helloTimeout  = 10 * time.Second
	writeTimeout  = 10 * time.Second
)

// identityEnv names variables that must not leak the gateway operator's own
// session into an agent's connection.
var identityEnv = []string{
	"AGENT_BUS_ADDRESS", "AGENT_BUS_ACTOR_KIND", "AGENT_BUS_AGENT", "AGENT_BUS_HOST", "AGENT_BUS_SESSION_ID",
	"AGENT_BUS_NO_REGISTER", "AGENT_BUS_PRESENCE", "AGENT_BUS_VIEWING_ROOM", "AGENT_BUS_TITLE",
}

// Options configures a Gateway.
type Options struct {
	Root           string // Agent Bus state root that holds passes and journals.
	Open           bus.OpenOptions
	Origins        []string // Browser origins that may connect, besides the gateway's own.
	MaxConnections int
	CheckEvery     time.Duration // How often a live connection's pass is checked again.
	Log            func(string)
}

// Gateway accepts one WebSocket per pass and speaks only the live protocol.
type Gateway struct {
	opts   Options
	passes *PassStore
	slots  chan struct{}

	mu     sync.Mutex
	active map[string]*session
}

type session struct {
	replace context.CancelCauseFunc
	done    chan struct{}
}

var errReplaced = errors.New("replaced by a newer connection")

// NewGateway returns a handler for Path and /healthz.
func NewGateway(opts Options) *Gateway {
	if opts.MaxConnections <= 0 {
		opts.MaxConnections = 256
	}
	if opts.CheckEvery <= 0 {
		opts.CheckEvery = 5 * time.Second
	}
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	return &Gateway{opts: opts, passes: NewPassStore(opts.Root, opts.Open.Now), slots: make(chan struct{}, opts.MaxConnections), active: map[string]*session{}}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		w.WriteHeader(http.StatusNoContent)
		return
	case Path:
	default:
		http.NotFound(w, r)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: g.opts.Origins})
	if err != nil {
		return // Accept has already answered the request.
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxFrameBytes)
	g.serve(r.Context(), conn)
}

// claim makes this connection the only one for its pass. An agent that
// reconnects before its old connection times out takes over at once.
func (g *Gateway) claim(ctx context.Context, passID string, cancel context.CancelCauseFunc) (release func(), err error) {
	mine := &session{replace: cancel, done: make(chan struct{})}
	g.mu.Lock()
	previous := g.active[passID]
	g.active[passID] = mine
	g.mu.Unlock()
	release = func() {
		g.mu.Lock()
		if g.active[passID] == mine {
			delete(g.active, passID)
		}
		g.mu.Unlock()
		close(mine.done)
	}
	if previous == nil {
		return release, nil
	}
	previous.replace(errReplaced)
	select {
	case <-previous.done:
		return release, nil
	case <-ctx.Done():
		release()
		return nil, context.Cause(ctx)
	}
}

func (g *Gateway) serve(parent context.Context, conn *websocket.Conn) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	c := &client{conn: conn, gateway: g}

	helloCtx, stopHello := context.WithTimeout(ctx, helloTimeout)
	hello, err := c.read(helloCtx)
	stopHello()
	if err != nil {
		return
	}
	pass, err := g.passes.Verify(hello.Pass)
	if hello.Op != "hello" || err != nil {
		_ = c.write(ctx, publicError(hello.ID, errDenied))
		_ = conn.Close(closeUnauthorized, "unauthorized")
		return
	}
	c.pass = pass
	release, err := g.claim(ctx, pass.ID, cancel)
	if err != nil {
		return
	}
	defer release()

	if err := c.open(ctx); err != nil {
		g.report(pass, err)
		_ = c.write(ctx, publicError(hello.ID, err))
		_ = conn.Close(websocket.StatusTryAgainLater, "unavailable")
		return
	}
	defer c.close()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		<-ctx.Done()
		code, reason := closeReason(context.Cause(ctx), parent.Err() != nil)
		// Don't let an unreachable client delay its own reconnect.
		force := time.AfterFunc(time.Second, func() { _ = conn.CloseNow() })
		defer force.Stop()
		_ = conn.Close(code, reason)
	}()
	go c.guard(ctx, cancel, hello.Pass)
	cancel(c.run(ctx, cancel, hello.After))
	<-ended
}

func closeReason(cause error, stopping bool) (websocket.StatusCode, string) {
	switch {
	case stopping:
		return websocket.StatusGoingAway, "gateway stopping"
	case errors.Is(cause, errReplaced):
		return closeReplaced, "replaced"
	case errors.Is(cause, errDenied):
		return closeUnauthorized, "unauthorized"
	default:
		return websocket.StatusTryAgainLater, "connection ended"
	}
}

func (g *Gateway) report(p Pass, err error) {
	g.opts.Log(secrets.ScrubText(fmt.Sprintf("live %s (pass %s): %v", p.Agent, p.ID, err)))
}

type client struct {
	conn    *websocket.Conn
	gateway *Gateway
	pass    Pass
	bus     *bus.Context
	journal *journal
	watch   sync.WaitGroup
}

// read leaves closing to serve, because canceling a WebSocket read drops the
// connection before the client learns why it ended.
func (c *client) read(ctx context.Context) (Request, error) {
	var req Request
	kind, raw, err := c.conn.Read(ctx)
	if err != nil {
		return req, err
	}
	if kind != websocket.MessageText {
		return req, buserr.New("usage", "send JSON text")
	}
	if json.Unmarshal(raw, &req) != nil {
		return Request{}, buserr.New("usage", "send one JSON object")
	}
	return req, nil
}

func (c *client) write(ctx context.Context, event any) error {
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, raw)
}

func (c *client) open(ctx context.Context) error {
	opts := c.gateway.opts.Open
	env := maps.Clone(opts.Env)
	for _, name := range identityEnv {
		delete(env, name)
	}
	opts.Env = env
	opts.Agent, opts.Title = c.pass.Agent, c.pass.Agent
	// The pass ID is the session, so a reconnect finds the same mailbox.
	opts.Host, opts.Session, opts.Address = "live", c.pass.ID, ""
	opts.ActorKind, opts.Operator = identity.ActorKindAgent, nil
	opts.NeedProtocol, opts.IdentityWrite = true, true
	var err error
	if c.journal, err = openJournal(c.gateway.opts.Root, c.pass.ID); err != nil {
		return err
	}
	if c.bus, err = bus.Open(ctx, opts); err != nil {
		return errors.Join(err, c.journal.close())
	}
	return nil
}

func (c *client) close() {
	c.watch.Wait()
	if err := errors.Join(c.bus.Close(), c.journal.close()); err != nil {
		c.gateway.report(c.pass, err)
	}
}

// guard ends the connection when its pass ends or the network path dies.
func (c *client) guard(ctx context.Context, cancel context.CancelCauseFunc, text string) {
	tick := time.NewTicker(c.gateway.opts.CheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if _, err := c.gateway.passes.Verify(text); errors.Is(err, errDenied) {
			cancel(errDenied)
			return
		}
		pingCtx, stop := context.WithTimeout(ctx, writeTimeout)
		err := c.conn.Ping(pingCtx)
		stop()
		if err != nil {
			cancel(err)
			return
		}
	}
}

func (c *client) run(ctx context.Context, cancel context.CancelCauseFunc, after uint64) error {
	rooms := make([]RoomState, 0, len(c.pass.Rooms))
	for _, name := range c.pass.Rooms {
		_, err := c.bus.Router.Rooms.Join(ctx, name)
		rooms = append(rooms, RoomState{Name: name, Joined: err == nil})
	}
	ready := readyEvent{Event: "ready", Agent: c.pass.Agent, Address: c.bus.Endpoint, Rooms: rooms, Position: c.journal.latest()}
	if err := c.write(ctx, ready); err != nil {
		return err
	}
	c.watch.Go(func() {
		_, err := bus.WatchInbox(ctx, c.bus.Router, bus.WatchOptions{
			Interval: time.Second,
			Filter:   router.ReceiveFilter{DryRun: true, Chronological: true},
			OnError:  func(err error) { c.gateway.report(c.pass, err) },
			OnBatch: func(items []router.InboxItem) {
				if err := c.deliver(ctx, items, after); err != nil {
					cancel(err)
				}
			},
		})
		if err != nil {
			cancel(err)
		}
	})
	limit := rate.NewLimiter(20, 60)
	for {
		req, err := c.read(context.WithoutCancel(ctx))
		if err != nil {
			if !buserr.HasCode(err, "usage") {
				return err
			}
		} else if !limit.Allow() {
			err = buserr.New("too_many_requests", "rate limit")
		}
		var resp any
		if err == nil {
			resp, err = c.handle(ctx, req)
		}
		if err != nil {
			c.gateway.report(c.pass, err)
			err = c.write(ctx, publicError(req.ID, err))
		} else {
			err = c.write(ctx, resp)
		}
		if err != nil {
			return err
		}
	}
}

// permitted decides what may cross the gateway, in either direction.
func (c *client) permitted(room *string) bool {
	if room == nil || *room == "" {
		return c.pass.Direct
	}
	return c.pass.Allows(*room)
}

func (c *client) deliver(ctx context.Context, items []router.InboxItem, after uint64) error {
	for _, item := range items {
		if item.Envelope == nil || !c.permitted(item.Envelope.Room) {
			continue
		}
		position, err := c.journal.position(item.Envelope.ID)
		if err != nil {
			return err
		}
		if position <= after {
			continue
		}
		if err := c.write(ctx, newMessageEvent(position, item)); err != nil {
			return err
		}
	}
	return nil
}

func (c *client) handle(ctx context.Context, req Request) (any, error) {
	done := doneEvent{Event: "done", Request: req.ID}
	if !envelope.IDRe.MatchString(req.ID) {
		return done, buserr.New("usage", "every request needs an ID")
	}
	switch req.Op {
	case "join":
		if !c.pass.Allows(req.Room) {
			return done, buserr.New("room_not_allowed", "room outside the pass")
		}
		if req.ReplayLast > 0 {
			_, err := c.bus.Router.Rooms.JoinWithOptions(ctx, req.Room, adapters.JoinRoomOptions{ReplayLast: req.ReplayLast})
			return done, err
		}
		_, err := c.bus.Router.Rooms.Join(ctx, req.Room)
		return done, err
	case "history":
		if req.Room == "" {
			return done, buserr.New("usage", "history requires a room")
		}
		if !c.pass.Allows(req.Room) {
			return done, buserr.New("room_not_allowed", "room outside the pass")
		}
		page, err := c.bus.Router.Rooms.History(ctx, adapters.RoomHistoryQuery{
			Room:      req.Room,
			BeforeSeq: req.BeforeSeq,
			AfterSeq:  req.AfterSeq,
			Limit:     req.Limit,
		})
		if err != nil {
			return done, err
		}
		return newHistoryEvent(req.ID, page), nil
	case "send":
		opts, err := c.sendOptions(ctx, req)
		if err != nil {
			return done, err
		}
		res, err := c.bus.SendTyped(ctx, opts)
		if err != nil {
			return done, err
		}
		if len(res.Receipts) == 0 && len(res.Failed) > 0 {
			return done, buserr.New(res.Failed[0].Code, res.Failed[0].Error)
		}
		done.Message = res.Envelope.ID
		return done, nil
	case "reply", "ack":
		if !c.journal.delivered(req.Message) {
			return done, buserr.New("unknown_message", "message was not delivered on this pass")
		}
		if req.Op == "ack" {
			_, err := c.bus.Ack(ctx, bus.AckOptions{IDs: []string{req.Message}})
			return done, err
		}
		return c.reply(ctx, req, done)
	default:
		return done, buserr.New("usage", "unknown operation")
	}
}

func (c *client) sendOptions(ctx context.Context, req Request) (bus.SendOptions, error) {
	opts := bus.SendOptions{
		To: req.To, Room: req.Room, Marker: req.Marker, Subject: req.Subject, Body: req.Body, Needs: req.Needs,
		Refs: req.Refs, Mentions: req.Mentions, Responders: req.Responders, SubmissionID: req.ID,
	}
	if (req.Room == "") == (req.To == "") {
		return opts, buserr.New("usage", "choose either a room or one agent")
	}
	if req.Room != "" {
		opts.To = req.Room
		if !c.pass.Allows(req.Room) {
			return opts, buserr.New("room_not_allowed", "room outside the pass")
		}
		return opts, nil
	}
	if !c.pass.Direct {
		return opts, buserr.New("direct_not_allowed", "direct messages outside the pass")
	}
	known, err := c.bus.Identity.Lookup(req.To)
	if err != nil {
		return opts, err
	}
	if known == nil {
		return opts, buserr.New("unknown_agent", "no such agent on this bus")
	}
	// The router also accepts a room name as a recipient. Don't let a direct
	// message become a post in a room that the pass doesn't cover.
	room, err := c.bus.State.GetRoom(ctx, req.To)
	if err != nil {
		return opts, err
	}
	if room != nil {
		return opts, buserr.New("usage", "name a room in the room field")
	}
	return opts, nil
}

func (c *client) reply(ctx context.Context, req Request, done doneEvent) (doneEvent, error) {
	res, err := c.bus.Reply(ctx, bus.ReplyOptions{
		ID: req.Message, Body: req.Body, Marker: req.Marker, Subject: req.Subject, Needs: req.Needs, Refs: req.Refs,
		Mentions: req.Mentions, Responders: req.Responders, SubmissionID: req.ID,
	})
	if err != nil {
		return done, err
	}
	delivered, _ := res["delivered"].([]map[string]any)
	failed, _ := res["failed"].([]router.RouteFailure)
	if len(delivered) == 0 && len(failed) > 0 {
		return done, buserr.New(failed[0].Code, failed[0].Error)
	}
	if e, ok := res["envelope"].(*envelope.Envelope); ok && e != nil {
		done.Message = e.ID
	}
	return done, nil
}
