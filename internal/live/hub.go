package live

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

const (
	// outboundQueueCap bounds each multi-device connection's outbound WebSocket frame queue
	// so a slow tab or mobile client never stalls another connected device.
	outboundQueueCap = 128

	maxHubRecentFrames = 512
	viewerPollInterval = 50 * time.Millisecond
)

func newSessionID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

type hubFrame struct {
	position uint64
	raw      []byte
}

type hubSubscriber struct {
	id       string
	after    uint64
	lastSent uint64
	out      chan []byte
	revoked  atomic.Bool
	cancel   context.CancelCauseFunc
}

func (s *hubSubscriber) tryEnqueue(raw []byte) bool {
	select {
	case s.out <- raw:
		return true
	default:
		return false
	}
}

func (s *hubSubscriber) enqueueBlocking(ctx context.Context, raw []byte) error {
	select {
	case s.out <- raw:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// passHub coordinates one shared bus.Context, PositionJournal, and room/inbox watcher
// across multiple concurrent connections for a multi-device pass (viewer or operator).
type passHub struct {
	gateway *Gateway
	pass    Pass
	policy  RolePolicy
	epoch   PassEpoch

	initOnce sync.Once
	initErr  error

	bus     *bus.Context
	journal PositionJournal

	watchCtx    context.Context
	watchCancel context.CancelFunc
	wg          sync.WaitGroup

	mu      sync.Mutex
	rooms   []RoomState
	subs    map[string]*hubSubscriber
	recent  []hubFrame
	seenPos map[uint64]struct{}
	closed  bool
	revoked atomic.Bool
}

func newPassHub(g *Gateway, pass Pass, policy RolePolicy, epoch PassEpoch) *passHub {
	wctx, wcancel := context.WithCancel(context.Background())
	return &passHub{
		gateway:     g,
		pass:        pass,
		policy:      policy,
		epoch:       epoch,
		watchCtx:    wctx,
		watchCancel: wcancel,
		subs:        map[string]*hubSubscriber{},
		seenPos:     map[uint64]struct{}{},
	}
}

func (h *passHub) init(ctx context.Context) error {
	h.initOnce.Do(func() {
		opts := h.gateway.opts.Open
		env := maps.Clone(opts.Env)
		for _, name := range identityEnv {
			delete(env, name)
		}
		opts.Env = env
		h.policy.ConfigureBusOpen(&opts, h.pass)

		var err error
		if h.journal, err = h.gateway.journals.OpenJournal(ctx, h.pass.ID); err != nil {
			h.initErr = err
			return
		}
		if h.bus, err = bus.Open(ctx, opts); err != nil {
			h.initErr = errors.Join(err, h.journal.Close())
			return
		}
		rooms := make([]RoomState, 0, len(h.pass.Rooms))
		for _, name := range h.pass.Rooms {
			joined := false
			if h.policy.JoinRoomsOnConnect() {
				_, jerr := h.bus.Router.Rooms.Join(ctx, name)
				joined = jerr == nil
			}
			rooms = append(rooms, RoomState{Name: name, Joined: joined})
		}
		h.mu.Lock()
		h.rooms = rooms
		h.mu.Unlock()

		h.startWatchers()
	})
	return h.initErr
}

func (h *passHub) roomsSnapshot() []RoomState {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]RoomState, len(h.rooms))
	copy(out, h.rooms)
	return out
}

func (h *passHub) startWatchers() {
	if h.policy.Role() == PassRoleViewer {
		if len(h.pass.Rooms) > 0 {
			h.wg.Go(func() {
				h.watchViewerRooms(h.watchCtx)
			})
		}
		if h.pass.Direct {
			h.wg.Go(func() {
				h.watchInbox(h.watchCtx)
			})
		}
		return
	}
	h.wg.Go(func() {
		h.watchInbox(h.watchCtx)
	})
}

func (h *passHub) watchInbox(ctx context.Context) {
	_, err := bus.WatchInbox(ctx, h.bus.Router, bus.WatchOptions{
		Interval: time.Second,
		Filter:   router.ReceiveFilter{DryRun: true, Chronological: true},
		OnError:  func(err error) { h.gateway.report(h.pass, err) },
		OnBatch: func(items []router.InboxItem) {
			if derr := h.deliver(ctx, items); derr != nil && ctx.Err() == nil {
				h.gateway.report(h.pass, derr)
			}
		},
	})
	if err != nil && ctx.Err() == nil {
		h.gateway.report(h.pass, err)
	}
}

func (h *passHub) watchViewerRooms(ctx context.Context) {
	_, hasLocal := h.bus.Router.Adapters["local"]
	lastSeq := make(map[string]uint64, len(h.pass.Rooms))

	poll := func() {
		for _, room := range h.pass.Rooms {
			if ctx.Err() != nil {
				return
			}
			var items []router.InboxItem
			if hasLocal {
				dir := filepath.Join(h.gateway.opts.Root, "local", "rooms", room, "messages")
				entries, err := state.ReadMailSince(dir, lastSeq[room])
				if err != nil {
					continue
				}
				for _, e := range entries {
					if e.Seq > lastSeq[room] {
						lastSeq[room] = e.Seq
					}
					env, ok := decodeMailEntryEnvelope(e)
					if !ok {
						continue
					}
					items = append(items, h.viewerInboxItem(ctx, env))
				}
			} else {
				page, err := h.bus.Router.Rooms.History(ctx, adapters.RoomHistoryQuery{
					Room:     room,
					AfterSeq: lastSeq[room],
					Limit:    adapters.MaxRoomHistoryLimit,
				})
				if err != nil {
					continue
				}
				for _, row := range page.Rows {
					if row.Seq > lastSeq[room] {
						lastSeq[room] = row.Seq
					}
					if row.Envelope == nil {
						continue
					}
					items = append(items, h.viewerInboxItem(ctx, row.Envelope))
				}
			}
			if len(items) > 0 {
				if err := h.deliver(ctx, items); err != nil && ctx.Err() == nil {
					h.gateway.report(h.pass, err)
				}
			}
		}
	}

	poll()
	interval := viewerPollInterval
	if !hasLocal {
		interval = 250 * time.Millisecond
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			poll()
		}
	}
}

func (h *passHub) viewerInboxItem(ctx context.Context, env *envelope.Envelope) router.InboxItem {
	item := router.InboxItem{
		Envelope: env,
		Kind:     "agent",
	}
	if h.bus != nil && h.bus.Directory != nil {
		if identity.VerifyDirectoryEnvelope(ctx, h.bus.Directory, env) {
			item.SignatureVerified = true
			if env.SessionAuth != nil && identity.IsOperatorSession(ctx, h.bus.Directory, env.SessionAuth.ID) {
				item.Kind = "person"
			}
		}
	}
	return item
}

func decodeMailEntryEnvelope(e state.MailEntry) (*envelope.Envelope, bool) {
	envRaw, ok := e.Data["envelope"]
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(envRaw)
	if err != nil {
		return nil, false
	}
	var env envelope.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, false
	}
	if env.Refs == nil {
		env.Refs = []string{}
	}
	if env.Via == nil {
		env.Via = []string{}
	}
	return &env, true
}

func (h *passHub) permitted(room *string) bool {
	if room == nil || *room == "" {
		return h.pass.Direct
	}
	return h.pass.Allows(*room)
}

func (h *passHub) deliver(ctx context.Context, items []router.InboxItem) error {
	eligible := make([]router.InboxItem, 0, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.Envelope == nil || !h.permitted(item.Envelope.Room) {
			continue
		}
		eligible = append(eligible, item)
		ids = append(ids, item.Envelope.ID)
	}
	if len(eligible) == 0 {
		return nil
	}
	// Group-commit all new positions before emitting any WebSocket frames.
	positions, err := h.journal.RecordBatch(ctx, ids)
	if err != nil {
		return err
	}

	frames := make([]hubFrame, 0, len(eligible))
	for _, item := range eligible {
		pos := positions[item.Envelope.ID]
		raw, err := json.Marshal(newMessageEvent(pos, item))
		if err != nil {
			return err
		}
		frames = append(frames, hubFrame{position: pos, raw: raw})
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, f := range frames {
		if _, dup := h.seenPos[f.position]; !dup {
			h.seenPos[f.position] = struct{}{}
			h.recent = append(h.recent, f)
			if len(h.recent) > maxHubRecentFrames {
				evicted := h.recent[0].position
				h.recent = h.recent[1:]
				delete(h.seenPos, evicted)
			}
		}
		for _, sub := range h.subs {
			if f.position <= sub.lastSent {
				continue
			}
			// Non-blocking enqueue into bounded per-connection channel (cap = 128):
			// a slow tab must never block fan-out to other tabs/devices.
			if sub.tryEnqueue(f.raw) {
				sub.lastSent = f.position
			}
		}
	}
	return nil
}

func (h *passHub) addSubscriber(sub *hubSubscriber, readyRaw []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = sub.tryEnqueue(readyRaw)
	sub.lastSent = sub.after
	for _, f := range h.recent {
		if f.position <= sub.lastSent {
			continue
		}
		if sub.tryEnqueue(f.raw) {
			sub.lastSent = f.position
		}
	}
	h.subs[sub.id] = sub
}

func (h *passHub) removeSubscriber(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, id)
	return len(h.subs)
}

func (h *passHub) revokeAll(cause error) {
	h.revoked.Store(true)
	h.mu.Lock()
	subs := make([]*hubSubscriber, 0, len(h.subs))
	for _, sub := range h.subs {
		subs = append(subs, sub)
	}
	h.mu.Unlock()
	for _, sub := range subs {
		sub.revoked.Store(true)
		sub.cancel(cause)
	}
}

func (h *passHub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.mu.Unlock()

	h.watchCancel()
	h.wg.Wait()
	var errs []error
	if h.bus != nil {
		errs = append(errs, h.bus.Close())
	}
	if h.journal != nil {
		errs = append(errs, h.journal.Close())
	}
	if err := errors.Join(errs...); err != nil {
		h.gateway.report(h.pass, err)
	}
}

// readLocalRoomHistory reads bounded room history directly from local room storage
// for an authorized viewer pass without requiring room.members membership.
func readLocalRoomHistory(root string, q adapters.RoomHistoryQuery) (*adapters.RoomHistoryPage, error) {
	roomDir := filepath.Join(root, "local", "rooms", q.Room)
	if _, err := os.Stat(filepath.Join(roomDir, "room.json")); err != nil {
		return nil, buserr.New("no_room", "no room "+q.Room)
	}
	entries, err := state.ReadMailSince(filepath.Join(roomDir, "messages"), 0)
	if err != nil {
		return nil, err
	}
	rows := make([]adapters.HistoryRow, 0, len(entries))
	for _, e := range entries {
		env, ok := decodeMailEntryEnvelope(e)
		if !ok {
			continue
		}
		rows = append(rows, adapters.HistoryRow{
			Seq:      e.Seq,
			Cursor:   strconv.FormatUint(e.Seq, 10),
			Envelope: env,
		})
	}
	page := adapters.SliceRoomHistory(q.Room, rows, q, 0)
	return &page, nil
}
