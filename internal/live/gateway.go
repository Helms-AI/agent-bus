package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/time/rate"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/presence"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	// Path is the one address that agents connect to.
	Path = "/v1/live"

	closeUnauthorized websocket.StatusCode = 4401
	closeReplaced     websocket.StatusCode = 4409

	maxFrameBytes = 256 << 10
	helloTimeout  = 5 * time.Second
	writeTimeout  = 10 * time.Second
)

// identityEnv names variables that must not leak the gateway operator's own
// session into an agent's connection.
var identityEnv = []string{
	"AGENT_BUS_ADDRESS", "AGENT_BUS_ACTOR_KIND", "AGENT_BUS_AGENT", "AGENT_BUS_HOST", "AGENT_BUS_SESSION_ID",
	"AGENT_BUS_NO_REGISTER", "AGENT_BUS_PRESENCE", "AGENT_BUS_VIEWING_ROOM", "AGENT_BUS_TITLE",
}

// PresenceOpener creates optional ephemeral presence publisher/subscriber collaborators for a live session.
type PresenceOpener func(ctx context.Context, b *bus.Context) (presence.PresencePublisher, presence.PresenceSubscriber, func(), error)

// Options configures a Gateway.
type Options struct {
	Root            string // Agent Bus state root that holds passes and journals.
	Open            bus.OpenOptions
	Passes          PassRepository // Optional pass repository (defaults to local FilePassStore).
	Journals        JournalOpener  // Optional position journal opener (defaults to local FileJournalOpener).
	Presence        PresenceOpener // Optional presence backend opener (defaults to NATS or local FileDirectory fallback).
	Origins         []string       // Browser origins that may connect, besides the gateway's own.
	BehindProxy     bool           // True when gateway runs behind a TLS-terminating reverse proxy.
	TrustProxyCIDRs []string       // Trusted proxy CIDRs for Rule 2 proxy-subject channel binding.
	ProxyUserHeader string         // HTTP header carrying the proxy-authenticated user (e.g. X-Forwarded-User).
	MaxConnections  int
	CheckEvery      time.Duration // How often a live connection's pass is checked again as a safety net.
	HandshakeRate   rate.Limit    // Per-IP unauthenticated handshake rate limit (default 5/s).
	HandshakeBurst  int           // Per-IP unauthenticated handshake burst (default 15).
	Log             func(string)
}

// Gateway accepts WebSocket connections for live passes and speaks only the live protocol.
type Gateway struct {
	opts        Options
	repo        PassRepository
	journals    JournalOpener
	passes      *PassStore // Non-nil when using default local FilePassStore.
	proxyBinder *ProxyChannelBinder
	ipLimit     *ipRateLimiter
	slots       chan struct{}

	mu          sync.Mutex
	active      map[string]*session
	hubs        map[string]*passHub
	watchCancel context.CancelFunc
}

type session struct {
	epoch   PassEpoch
	revoked atomic.Bool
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
	var localPasses *PassStore
	repo := opts.Passes
	if repo == nil {
		localPasses = NewPassStore(opts.Root, opts.Open.Now)
		repo = localPasses.Repository()
	}
	journals := opts.Journals
	if journals == nil {
		journals = NewFileJournalOpener(opts.Root)
	}
	binder, err := NewProxyChannelBinder(opts.TrustProxyCIDRs, opts.ProxyUserHeader)
	if err != nil {
		opts.Log(secrets.ScrubText(fmt.Sprintf("live proxy binder disabled (failing closed for proxy-bound passes): %v", err)))
		binder = nil
	}
	return &Gateway{
		opts:        opts,
		repo:        repo,
		journals:    journals,
		passes:      localPasses,
		proxyBinder: binder,
		ipLimit:     newIPRateLimiter(opts.HandshakeRate, opts.HandshakeBurst, maxTrackedIPs),
		slots:       make(chan struct{}, opts.MaxConnections),
		active:      map[string]*session{},
		hubs:        map[string]*passHub{},
	}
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
	// Pre-hello per-IP rate limit runs BEFORE acquiring g.slots or upgrading the socket.
	if !g.ipLimit.allow(r.RemoteAddr) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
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
	remoteAddr := r.RemoteAddr
	headers := r.Header.Clone()
	hasTLS := r.TLS != nil
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: g.opts.Origins})
	if err != nil {
		return // Accept has already answered the request.
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxFrameBytes)
	g.serve(r.Context(), conn, remoteAddr, headers, hasTLS)
}

func (g *Gateway) handleRevocation(ev RevocationEvent) {
	g.mu.Lock()
	sess := g.active[ev.PassID]
	hub := g.hubs[ev.PassID]
	g.mu.Unlock()
	if sess != nil {
		if ev.Reason == "revoked" || ev.Reason == "expired" || ev.Epoch > sess.epoch {
			sess.revoked.Store(true)
			sess.replace(errDenied)
		}
	}
	if hub != nil {
		if ev.Reason == "revoked" || ev.Reason == "expired" || ev.Epoch > hub.epoch {
			hub.revokeAll(errDenied)
		}
	}
}

func (g *Gateway) ensureWatcherLocked() {
	if g.watchCancel != nil {
		return
	}
	watchCtx, cancel := context.WithCancel(context.Background())
	ch, err := g.repo.Watch(watchCtx)
	if err != nil {
		cancel()
		g.opts.Log(secrets.ScrubText(fmt.Sprintf("live pass watch unavailable (falling back to ticker): %v", err)))
		return
	}
	g.watchCancel = cancel
	go func() {
		for ev := range ch {
			g.handleRevocation(ev)
		}
	}()
}

// claim makes this connection the only one for its pass. An agent that
// reconnects before its old connection times out takes over at once.
func (g *Gateway) claim(ctx context.Context, passID string, epoch PassEpoch, cancel context.CancelCauseFunc) (mine *session, release func(), err error) {
	mine = &session{epoch: epoch, replace: cancel, done: make(chan struct{})}
	g.mu.Lock()
	previous := g.active[passID]
	g.active[passID] = mine
	g.ensureWatcherLocked()
	g.mu.Unlock()
	release = func() {
		g.mu.Lock()
		if g.active[passID] == mine {
			delete(g.active, passID)
		}
		if len(g.active) == 0 && len(g.hubs) == 0 && g.watchCancel != nil {
			g.watchCancel()
			g.watchCancel = nil
		}
		g.mu.Unlock()
		close(mine.done)
	}
	if previous == nil {
		return mine, release, nil
	}
	previous.replace(errReplaced)
	select {
	case <-previous.done:
		return mine, release, nil
	case <-ctx.Done():
		release()
		return nil, nil, context.Cause(ctx)
	}
}

func (g *Gateway) joinHub(ctx context.Context, pass Pass, policy RolePolicy, epoch PassEpoch, sessionID string, after uint64, cancel context.CancelCauseFunc) (*passHub, *hubSubscriber, func(), error) {
	g.mu.Lock()
	hub := g.hubs[pass.ID]
	if hub != nil && hub.epoch != epoch {
		old := hub
		delete(g.hubs, pass.ID)
		old.revokeAll(errDenied)
		hub = nil
	}
	if hub == nil {
		hub = newPassHub(g, pass, policy, epoch)
		g.hubs[pass.ID] = hub
		g.ensureWatcherLocked()
	}
	g.mu.Unlock()

	if err := hub.init(ctx); err != nil {
		g.mu.Lock()
		if g.hubs[pass.ID] == hub && hub.removeSubscriber(sessionID) == 0 {
			delete(g.hubs, pass.ID)
			if len(g.active) == 0 && len(g.hubs) == 0 && g.watchCancel != nil {
				g.watchCancel()
				g.watchCancel = nil
			}
		}
		g.mu.Unlock()
		return nil, nil, nil, err
	}

	ready := readyEvent{
		Event:     "ready",
		Agent:     pass.Agent,
		Address:   hub.bus.Endpoint,
		Role:      policy.Role(),
		SessionID: sessionID,
		Rooms:     hub.roomsSnapshot(),
		Position:  hub.journal.Latest(),
	}
	readyRaw, err := json.Marshal(ready)
	if err != nil {
		return nil, nil, nil, err
	}

	sub := &hubSubscriber{
		id:     sessionID,
		after:  after,
		out:    make(chan []byte, outboundQueueCap),
		cancel: cancel,
	}
	hub.addSubscriber(sub, readyRaw)

	release := func() {
		var closeHub *passHub
		g.mu.Lock()
		remaining := hub.removeSubscriber(sessionID)
		if remaining == 0 && g.hubs[pass.ID] == hub {
			delete(g.hubs, pass.ID)
			closeHub = hub
		}
		if len(g.active) == 0 && len(g.hubs) == 0 && g.watchCancel != nil {
			g.watchCancel()
			g.watchCancel = nil
		}
		g.mu.Unlock()
		if closeHub != nil {
			closeHub.close()
		}
	}
	return hub, sub, release, nil
}

func (g *Gateway) serve(parent context.Context, conn *websocket.Conn, remoteAddr string, headers http.Header, hasTLS bool) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	c := &client{conn: conn, gateway: g, sessionID: newSessionID()}

	helloCtx, stopHello := context.WithTimeout(ctx, helloTimeout)
	hello, err := c.read(helloCtx)
	stopHello()
	if err != nil {
		return
	}
	pass, epoch, err := g.repo.Verify(ctx, hello.Pass)
	if hello.Op != "hello" || err != nil {
		_ = c.write(ctx, publicError(hello.ID, errDenied))
		_ = conn.Close(closeUnauthorized, "unauthorized")
		return
	}
	policy := PolicyForRole(pass.EffectiveRole())
	if err := g.proxyBinder.Verify(pass, remoteAddr, headers); err != nil {
		_ = c.write(ctx, publicError(hello.ID, errDenied))
		_ = conn.Close(closeUnauthorized, "unauthorized")
		return
	}
	if policy.RequiresTransportSecurity() && !hasTLS && !g.opts.BehindProxy && !isLoopbackAddr(remoteAddr) {
		_ = c.write(ctx, publicError(hello.ID, errDenied))
		_ = conn.Close(closeUnauthorized, "unauthorized")
		return
	}
	c.pass = pass
	c.policy = policy
	c.passEpoch = epoch
	c.passText = hello.Pass

	if policy.MultiSession() {
		g.serveMulti(ctx, parent, cancel, c, hello)
		return
	}

	sess, release, err := g.claim(ctx, pass.ID, epoch, cancel)
	if err != nil {
		return
	}
	c.session = sess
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

func (g *Gateway) serveMulti(ctx context.Context, parent context.Context, cancel context.CancelCauseFunc, c *client, hello Request) {
	hub, sub, release, err := g.joinHub(ctx, c.pass, c.policy, c.passEpoch, c.sessionID, hello.After, cancel)
	if err != nil {
		g.report(c.pass, err)
		_ = c.write(ctx, publicError(hello.ID, err))
		_ = c.conn.Close(websocket.StatusTryAgainLater, "unavailable")
		return
	}
	defer release()
	c.bus = hub.bus
	c.journal = hub.journal
	c.hub = hub
	c.sub = sub

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		<-ctx.Done()
		code, reason := closeReason(context.Cause(ctx), parent.Err() != nil)
		force := time.AfterFunc(time.Second, func() { _ = c.conn.CloseNow() })
		defer force.Stop()
		_ = c.conn.Close(code, reason)
	}()

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-ctx.Done():
				return
			case raw, ok := <-sub.out:
				if !ok {
					return
				}
				wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
				werr := c.conn.Write(wctx, websocket.MessageText, raw)
				wcancel()
				if werr != nil {
					cancel(werr)
					return
				}
			}
		}
	}()

	go c.guard(ctx, cancel, hello.Pass)
	cancel(c.runMultiLoop(ctx))
	<-writerDone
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
	conn          *websocket.Conn
	gateway       *Gateway
	pass          Pass
	policy        RolePolicy
	passEpoch     PassEpoch
	passText      string
	sessionID     string
	session       *session
	hub           *passHub
	sub           *hubSubscriber
	bus           *bus.Context
	journal       PositionJournal
	presencePub   presence.PresencePublisher
	presenceSub   presence.PresenceSubscriber
	presenceClose func()
	watch         sync.WaitGroup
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
	c.policy.ConfigureBusOpen(&opts, c.pass)
	var err error
	if c.journal, err = c.gateway.journals.OpenJournal(ctx, c.pass.ID); err != nil {
		return err
	}
	if c.bus, err = bus.Open(ctx, opts); err != nil {
		return errors.Join(err, c.journal.Close())
	}
	opener := c.gateway.opts.Presence
	if opener == nil {
		opener = defaultPresenceOpener
	}
	if pub, sub, rel, pErr := opener(ctx, c.bus); pErr == nil {
		c.presencePub, c.presenceSub, c.presenceClose = pub, sub, rel
	} else {
		c.gateway.report(c.pass, pErr)
	}
	return nil
}

func defaultPresenceOpener(ctx context.Context, b *bus.Context) (presence.PresencePublisher, presence.PresenceSubscriber, func(), error) {
	if b == nil {
		return nil, nil, nil, nil
	}
	if _, cc, ok := bus.FindNatsAdapterConfig(b.Config); ok && b.Pool != nil {
		js, rel, err := b.Pool.Acquire(ctx, cc, b.Env)
		if err != nil {
			return nil, nil, nil, err
		}
		pub := presence.NewNatsPublisher(presence.NatsPublisherOptions{
			Conn:      js.Conn,
			Namespace: cc.Namespace,
			Session:   b.Identity,
			Now:       b.Now,
		})
		sub := presence.NewNatsSubscriber(presence.NatsSubscriberOptions{
			Conn:      js.Conn,
			Namespace: cc.Namespace,
			Directory: b.Directory,
			Now:       b.Now,
		})
		return pub, sub, rel, nil
	}
	local := presence.NewLocalPresenceAdapter(presence.LocalPresenceOptions{
		Session:   b.Identity,
		Directory: b.Directory,
		Now:       b.Now,
	})
	return local, local, nil, nil
}

func (c *client) close() {
	c.watch.Wait()
	if c.presenceClose != nil {
		c.presenceClose()
	}
	if err := errors.Join(c.bus.Close(), c.journal.Close()); err != nil {
		c.gateway.report(c.pass, err)
	}
}

// admit enforces a pre-commit revocation and epoch check immediately before
// any mutating bus operation (Join / Send / Reply / Ack).
func (c *client) admit(ctx context.Context) error {
	if ctx.Err() != nil {
		return errDenied
	}
	if c.session != nil && c.session.revoked.Load() {
		return errDenied
	}
	if c.sub != nil && c.sub.revoked.Load() {
		return errDenied
	}
	if c.hub != nil && c.hub.revoked.Load() {
		return errDenied
	}
	_, epoch, err := c.gateway.repo.Verify(ctx, c.passText)
	if err != nil {
		if errors.Is(err, errDenied) {
			if c.session != nil {
				c.session.revoked.Store(true)
				c.session.replace(errDenied)
			}
			if c.hub != nil {
				c.hub.revokeAll(errDenied)
			}
		}
		return err
	}
	if epoch != c.passEpoch {
		if c.session != nil {
			c.session.revoked.Store(true)
			c.session.replace(errDenied)
		}
		if c.hub != nil {
			c.hub.revokeAll(errDenied)
		}
		return errDenied
	}
	return nil
}

// guard ends the connection when its pass ends or the network path dies.
// Retained as a fail-closed safety net alongside reactive PassRepository.Watch().
func (c *client) guard(ctx context.Context, cancel context.CancelCauseFunc, text string) {
	tick := time.NewTicker(c.gateway.opts.CheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		_, epoch, err := c.gateway.repo.Verify(ctx, text)
		if errors.Is(err, errDenied) || (err == nil && epoch != c.passEpoch) {
			if c.session != nil {
				c.session.revoked.Store(true)
			}
			if c.sub != nil {
				c.sub.revoked.Store(true)
			}
			cancel(errDenied)
			return
		}
		pingCtx, stop := context.WithTimeout(ctx, writeTimeout)
		err = c.conn.Ping(pingCtx)
		stop()
		if err != nil {
			cancel(err)
			return
		}
	}
}

func (c *client) runMultiLoop(ctx context.Context) error {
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
		var outEvent any
		if err != nil {
			c.gateway.report(c.pass, err)
			outEvent = publicError(req.ID, err)
		} else {
			outEvent = resp
		}
		raw, merr := json.Marshal(outEvent)
		if merr != nil {
			return merr
		}
		if err := c.sub.enqueueBlocking(ctx, raw); err != nil {
			return err
		}
	}
}

func (c *client) run(ctx context.Context, cancel context.CancelCauseFunc, after uint64) error {
	rooms := make([]RoomState, 0, len(c.pass.Rooms))
	for _, name := range c.pass.Rooms {
		_, err := c.bus.Router.Rooms.Join(ctx, name)
		rooms = append(rooms, RoomState{Name: name, Joined: err == nil})
	}
	ready := readyEvent{
		Event:     "ready",
		Agent:     c.pass.Agent,
		Address:   c.bus.Endpoint,
		Role:      c.policy.Role(),
		SessionID: c.sessionID,
		Rooms:     rooms,
		Position:  c.journal.Latest(),
	}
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
	if c.presenceSub != nil && len(c.pass.Rooms) > 0 {
		c.watch.Go(func() {
			err := c.presenceSub.Subscribe(ctx, c.pass.Rooms, func(ev presence.PresenceEvent) {
				// Filter strictly by pass.Allows(room) so unauthorized rooms never cross the gateway.
				if !c.pass.Allows(ev.Room) {
					return
				}
				if wErr := c.write(ctx, newPresenceEvent(ev)); wErr != nil {
					cancel(wErr)
				}
			})
			if err != nil && ctx.Err() == nil {
				c.gateway.report(c.pass, err)
			}
		})
	}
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
	eligible := make([]router.InboxItem, 0, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.Envelope == nil || !c.permitted(item.Envelope.Room) {
			continue
		}
		eligible = append(eligible, item)
		ids = append(ids, item.Envelope.ID)
	}
	if len(eligible) == 0 {
		return nil
	}
	// Group-commit all new positions before emitting any WebSocket frames.
	positions, err := c.journal.RecordBatch(ctx, ids)
	if err != nil {
		return err
	}
	for _, item := range eligible {
		position := positions[item.Envelope.ID]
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
	case "join", "history", "presence", "send", "reply", "ack":
		if !c.policy.AllowOp(req.Op) {
			return done, buserr.New("not_allowed", "this pass role does not allow "+req.Op)
		}
	default:
		return done, buserr.New("usage", "unknown operation")
	}
	switch req.Op {
	case "join":
		if !c.pass.Allows(req.Room) {
			return done, buserr.New("room_not_allowed", "room outside the pass")
		}
		if err := c.admit(ctx); err != nil {
			return done, err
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
		q := adapters.RoomHistoryQuery{
			Room:      req.Room,
			BeforeSeq: req.BeforeSeq,
			AfterSeq:  req.AfterSeq,
			Limit:     req.Limit,
		}
		page, err := c.bus.Router.Rooms.History(ctx, q)
		if err != nil && c.policy.Role() == PassRoleViewer {
			if _, hasLocal := c.bus.Router.Adapters["local"]; hasLocal && (buserr.HasCode(err, "not_member") || buserr.HasCode(err, "no_room")) {
				page, err = readLocalRoomHistory(c.gateway.opts.Root, q)
			}
		}
		if err != nil {
			return done, err
		}
		return newHistoryEvent(req.ID, page), nil
	case "presence":
		if req.Room == "" {
			return done, buserr.New("usage", "presence requires a room")
		}
		state, err := presence.ParseState(req.State)
		if err != nil {
			return done, err
		}
		if !c.pass.Allows(req.Room) {
			return done, buserr.New("room_not_allowed", "room outside the pass")
		}
		if err := c.admit(ctx); err != nil {
			return done, err
		}
		if c.presencePub != nil {
			if err := c.presencePub.Publish(ctx, req.Room, state); err != nil {
				return done, err
			}
		}
		return done, nil
	case "send":
		opts, err := c.sendOptions(ctx, req)
		if err != nil {
			return done, err
		}
		if err := c.admit(ctx); err != nil {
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
		if !c.journal.Delivered(req.Message) {
			return done, buserr.New("unknown_message", "message was not delivered on this pass")
		}
		if err := c.admit(ctx); err != nil {
			return done, err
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
