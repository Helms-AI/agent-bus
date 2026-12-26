package authority

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/storage"
)

const (
	cleanupEvery = time.Hour
	logTimeout   = 10 * time.Second
)

// askLog sends one JetStream request. Without its own deadline, a login that lacks the permission would wait forever.
func (a *Authority) askLog(ctx context.Context, verb string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	var req []byte
	if body != nil {
		req, _ = json.Marshal(body)
	}
	msg, err := a.js.Conn.RequestWithContext(ctx, "$JS.API.STREAM."+verb+"."+a.paths.Stream, req)
	if err != nil {
		return errors.Wrap("nats_unavailable", "event log request "+verb+" got no answer. Check that this login may use it", err)
	}
	if err := json.Unmarshal(msg.Data, out); err != nil {
		return errors.Wrap("bad_response", "decode the event log answer to "+verb, err)
	}
	return nil
}

func (a *Authority) logf(format string, args ...any) {
	if a.opts.Logf != nil {
		a.opts.Logf(format, args...)
	}
}

// cleanRoomsLoop archives closed rooms until ctx ends. A failure never stops the authority: the room stays, and the next run tries again.
func (a *Authority) cleanRoomsLoop(ctx context.Context) {
	tick := time.NewTicker(cleanupEvery)
	defer tick.Stop()
	for {
		if err := a.CleanRooms(ctx, time.Now()); err != nil && ctx.Err() == nil {
			a.logf("WARNING: room clean-up: %s", secrets.ScrubText(err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// CleanRooms saves each closed room whose time is up, checks the copy, and then removes the messages from the log.
func (a *Authority) CleanRooms(ctx context.Context, now time.Time) error {
	a.mu.RLock()
	var due []string
	for name, ent := range a.rooms {
		rule, _, ok := a.opts.RoomArchive.For(name)
		if !ok || ent.room.State != "archived" || ent.room.ArchivedAt == nil {
			continue
		}
		closed, err := time.Parse(time.RFC3339, *ent.room.ArchivedAt)
		if err == nil && now.Sub(closed) >= rule.Keep {
			due = append(due, name)
		}
	}
	a.mu.RUnlock()
	if len(due) == 0 {
		return nil
	}
	log, err := a.logAllowsRemoval(ctx)
	if err != nil {
		return err
	}
	slices.Sort(due)
	var failed []string
	for _, name := range due {
		n, err := a.cleanRoom(ctx, name, log)
		if err != nil {
			failed = append(failed, name+": "+err.Error())
		} else if n > 0 {
			a.logf("archived room %s and removed %d messages from the live log", name, n)
		}
	}
	if len(failed) > 0 {
		return errors.New("archive_failed", strings.Join(failed, "; "))
	}
	return nil
}

// logAllowsRemoval returns the identity of the event log when messages can leave it.
func (a *Authority) logAllowsRemoval(ctx context.Context) (string, error) {
	var info struct {
		Created time.Time `json:"created"`
		Config  *struct {
			DenyDelete bool `json:"deny_delete"`
		} `json:"config"`
	}
	if err := a.askLog(ctx, "INFO", nil, &info); err != nil {
		return "", err
	}
	if info.Config == nil || info.Created.IsZero() {
		return "", errors.New("bad_response", "the event log did not report its settings")
	}
	if info.Config.DenyDelete {
		return "", errors.New("log_permanent", "the event log "+a.paths.Stream+" never allows removal. Use a new namespace with removable_log: true")
	}
	return storage.LogID(a.paths.Stream, info.Created), nil
}

func (a *Authority) cleanRoom(ctx context.Context, name, log string) (int, error) {
	_, store, ok := a.opts.RoomArchive.For(name)
	if !ok {
		return 0, nil
	}
	rec := roomarchive.Record{Namespace: a.paths.Namespace, Log: log}
	a.mu.RLock()
	ent := a.rooms[name]
	rec.Room = ent.room
	for _, m := range ent.members {
		rec.Members = append(rec.Members, m)
	}
	for _, rows := range a.outboxes {
		for _, r := range rows {
			if inRoom(r, name) {
				rec.Messages = append(rec.Messages, roomarchive.Message{Seq: r.seq, Envelope: r.envelope.Clone()})
			}
		}
	}
	var repeats []uint64
	for _, m := range rec.Messages {
		repeats = append(repeats, a.repeats[m.Envelope.ID]...)
	}
	a.mu.RUnlock()
	if len(rec.Messages) == 0 {
		return 0, nil
	}
	slices.SortFunc(rec.Members, func(x, y adapters.RoomMember) int { return strings.Compare(x.Address, y.Address) })
	slices.SortFunc(rec.Messages, func(x, y roomarchive.Message) int {
		if x.Seq < y.Seq {
			return -1
		}
		return 1
	})
	if err := roomarchive.Keep(ctx, store, rec); err != nil {
		return 0, err
	}
	removed := make(map[uint64]struct{}, len(rec.Messages))
	defer func() { a.forget(name, removed) }()
	// Repeats go first. If one outlived its original, the next start would show it as a new message.
	for _, seq := range repeats {
		if err := a.removeFromLog(ctx, seq); err != nil {
			return 0, err
		}
	}
	a.mu.Lock()
	for _, m := range rec.Messages {
		delete(a.repeats, m.Envelope.ID)
	}
	a.mu.Unlock()
	for _, m := range rec.Messages {
		if err := a.removeFromLog(ctx, m.Seq); err != nil {
			return len(removed), err
		}
		removed[m.Seq] = struct{}{}
	}
	return len(removed), nil
}

// inRoom leaves out a direct message that only mentions the room: it belongs to its two people, not to the room.
func inRoom(r storedRow, name string) bool {
	e := r.envelope
	return e != nil && e.Room != nil && *e.Room == name && (e.To == name || e.To == "room:"+name)
}

func (a *Authority) removeFromLog(ctx context.Context, seq uint64) error {
	var res struct {
		Success bool `json:"success"`
		Error   *struct {
			Description string `json:"description"`
		} `json:"error"`
	}
	if err := a.askLog(ctx, "MSG.DELETE", map[string]uint64{"seq": seq}, &res); err != nil {
		return err
	}
	if !res.Success {
		why := "no reason given"
		if res.Error != nil {
			why = res.Error.Description
		}
		return errors.New("nats_unavailable", fmt.Sprintf("remove %s seq %d: %s", a.paths.Stream, seq, why))
	}
	return nil
}

// forget drops removed messages from memory. Message IDs stay known until a restart, so a late repeat is still recognized.
func (a *Authority) forget(name string, removed map[uint64]struct{}) {
	if len(removed) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, boxes := range []map[string][]storedRow{a.inboxes, a.outboxes} {
		for who, rows := range boxes {
			// A new slice, because a reader may still hold the old one.
			kept := make([]storedRow, 0, len(rows))
			for _, r := range rows {
				if _, gone := removed[r.seq]; !gone || !inRoom(r, name) {
					kept = append(kept, r)
				}
			}
			if len(kept) != len(rows) {
				boxes[who] = kept
			}
		}
	}
	if rows := a.roomLogs[name]; len(rows) > 0 {
		kept := make([]storedRow, 0, len(rows))
		var maxRemoved uint64
		for _, r := range rows {
			if _, gone := removed[r.seq]; gone {
				if r.seq > maxRemoved {
					maxRemoved = r.seq
				}
				continue
			}
			kept = append(kept, r)
		}
		a.roomLogs[name] = kept
		if maxRemoved > a.roomArchivedBefore[name] {
			a.roomArchivedBefore[name] = maxRemoved
		}
	}
}
