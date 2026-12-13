package adapters

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

type fakeRoomEntry struct {
	room    Room
	members map[string]RoomMember
}

type fakeMsgEntry struct {
	seq      int64
	envelope *envelope.Envelope
}

// FakeHub coordinates shared in-memory delivery and rooms across FakeAdapter peers.
type FakeHub struct {
	mu      sync.Mutex
	inboxes map[string][]fakeMsgEntry
	outbox  map[string][]fakeMsgEntry
	rooms   map[string]*fakeRoomEntry
	subs    map[string]map[uint64]func(InboundMessage)
	nextSub uint64
}

// NewFakeHub constructs an isolated in-memory message hub for tests.
func NewFakeHub() *FakeHub {
	return &FakeHub{
		inboxes: make(map[string][]fakeMsgEntry),
		outbox:  make(map[string][]fakeMsgEntry),
		rooms:   make(map[string]*fakeRoomEntry),
		subs:    make(map[string]map[uint64]func(InboundMessage)),
	}
}

// FakeAdapter implements Adapter + RoomCapable in memory over a shared FakeHub.
type FakeAdapter struct {
	name      string
	agent     string
	hub       *FakeHub
	caps      Capabilities
	admins    []string
	credSpecs []CredentialSpec
}

// FakeOptions parameterizes NewFakeAdapter.
type FakeOptions struct {
	Name         string
	Agent        string
	Hub          *FakeHub
	Capabilities *Capabilities
	Admins       []string
	CredSpecs    []CredentialSpec
}

// NewFakeAdapter constructs a FakeAdapter bound to agent and hub.
func NewFakeAdapter(opts FakeOptions) *FakeAdapter {
	name := opts.Name
	if name == "" {
		name = "fake"
	}
	hub := opts.Hub
	if hub == nil {
		hub = NewFakeHub()
	}
	caps := Capabilities{
		Send:         true,
		Receive:      true,
		Threads:      true,
		Attachments:  true,
		History:      true,
		Rooms:        true,
		PrivateRooms: true,
		Invite:       true,
		Archive:      true,
		Wake:         true,
		MaxSize:      64 * 1024,
	}
	if opts.Capabilities != nil {
		caps = *opts.Capabilities
		if caps.MaxSize <= 0 {
			caps.MaxSize = 64 * 1024
		}
	}
	return &FakeAdapter{
		name:      name,
		agent:     opts.Agent,
		hub:       hub,
		caps:      caps,
		admins:    slices.Clone(opts.Admins),
		credSpecs: slices.Clone(opts.CredSpecs),
	}
}

func (f *FakeAdapter) Name() string               { return f.name }
func (f *FakeAdapter) Type() string               { return "fake" }
func (f *FakeAdapter) Agent() string              { return f.agent }
func (f *FakeAdapter) Principal() string          { return f.agent }
func (f *FakeAdapter) Capabilities() Capabilities { return f.caps }
func (f *FakeAdapter) CredentialSpec() []CredentialSpec {
	return slices.Clone(f.credSpecs)
}

func (f *FakeAdapter) Issue(agent, role string, lookup func(string) string) (*IssueResult, error) {
	creds := map[string]string{}
	for _, spec := range f.credSpecs {
		v := ""
		if lookup != nil {
			v = lookup(spec.Name)
		}
		if v == "" && spec.Required && spec.Scope == "shared" {
			return nil, errors.New("credential_missing", fmt.Sprintf("missing shared credential %s", spec.Name))
		}
		if v != "" {
			creds[spec.Name] = v
		}
	}
	return &IssueResult{Credentials: creds, Config: map[string]any{"type": "fake"}}, nil
}

func (f *FakeAdapter) OnEnroll(_ string, cfg map[string]any) (map[string]any, error) {
	if cfg == nil {
		return map[string]any{"type": "fake"}, nil
	}
	return cfg, nil
}

func (f *FakeAdapter) Revoke(agent string) (*RevokeGuidance, error) {
	return &RevokeGuidance{Rotate: []string{}, Notes: []string{"fake adapter revoked " + agent}}, nil
}

func (f *FakeAdapter) Send(_ context.Context, env *envelope.Envelope, opts SendOptions) (*SendReceipt, error) {
	if err := envelope.Validate(env); err != nil {
		return nil, err
	}
	if env.From != f.agent {
		return nil, errors.New("identity", fmt.Sprintf("adapter is bound to %s, not %s", f.agent, env.From))
	}
	if envelope.BodyBytes(env.Body) > f.caps.MaxSize {
		return nil, errors.New("too_large", "body exceeds adapter max_size")
	}

	targets := opts.Recipients
	if targets == nil {
		targets = []string{env.To}
	}

	f.hub.mu.Lock()
	if env.Room != nil {
		rm, ok := f.hub.rooms[*env.Room]
		if !ok {
			f.hub.mu.Unlock()
			return nil, errors.New("no_room", "no room "+*env.Room)
		}
		if !opts.System {
			if rm.room.State != "open" {
				f.hub.mu.Unlock()
				return nil, errors.New("room_archived", "room "+*env.Room+" is archived")
			}
			if rm.members[f.agent].Status != "member" {
				f.hub.mu.Unlock()
				return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", f.agent, *env.Room))
			}
		}
		for _, t := range targets {
			if env.To != rm.room.Name && t != env.To {
				f.hub.mu.Unlock()
				return nil, errors.New("not_member", "recipient not eligible for room")
			}
			st := rm.members[t].Status
			isInvite := opts.System && env.Marker == "INVITE" && st == "invited"
			if st != "member" && !isInvite {
				f.hub.mu.Unlock()
				return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", t, rm.room.Name))
			}
		}
	}

	outList := f.hub.outbox[f.agent]
	outSeq := int64(len(outList) + 1)
	f.hub.outbox[f.agent] = append(outList, fakeMsgEntry{seq: outSeq, envelope: env.Clone()})

	dupCount := 0
	type delivery struct {
		target string
		msg    InboundMessage
	}
	var notifications []delivery

	for _, t := range targets {
		list := f.hub.inboxes[t]
		already := false
		for _, ex := range list {
			if ex.envelope.ID == env.ID {
				already = true
				break
			}
		}
		if already {
			dupCount++
			continue
		}
		seq := int64(len(list) + 1)
		cp := env.Clone()
		f.hub.inboxes[t] = append(list, fakeMsgEntry{seq: seq, envelope: cp})
		notifications = append(notifications, delivery{
			target: t,
			msg: InboundMessage{
				Adapter:  f.name,
				Cursor:   strconv.FormatInt(seq, 10),
				Envelope: cp,
			},
		})
	}

	subsCopy := make([]func(InboundMessage), 0)
	for _, n := range notifications {
		for _, cb := range f.hub.subs[n.target] {
			nCopy := n.msg
			cbCopy := cb
			subsCopy = append(subsCopy, func(_ InboundMessage) { cbCopy(nCopy) })
		}
	}
	f.hub.mu.Unlock()

	for _, trigger := range subsCopy {
		trigger(InboundMessage{})
	}

	return &SendReceipt{
		Adapter:   f.name,
		ID:        env.ID,
		Ref:       fmt.Sprintf("fake:%s/%s", f.agent, env.ID),
		Duplicate: dupCount == len(targets),
		Delivered: slices.Clone(targets),
	}, nil
}

func (f *FakeAdapter) History(_ context.Context, filter HistoryFilter) ([]InboundMessage, error) {
	addr := filter.Address
	if addr == "" {
		addr = f.agent
	}
	sinceSeq := int64(0)
	if filter.Since != "" {
		if n, err := strconv.ParseInt(filter.Since, 10, 64); err == nil {
			sinceSeq = n
		}
	}
	f.hub.mu.Lock()
	var list []fakeMsgEntry
	if filter.Box == "outbox" {
		list = slices.Clone(f.hub.outbox[addr])
	} else {
		list = slices.Clone(f.hub.inboxes[addr])
	}
	f.hub.mu.Unlock()

	var out []InboundMessage
	for _, item := range list {
		if item.seq <= sinceSeq {
			continue
		}
		if filter.Thread != "" && item.envelope.Thread != filter.Thread {
			continue
		}
		if filter.Room != nil {
			if item.envelope.Room == nil || *item.envelope.Room != *filter.Room {
				continue
			}
		}
		out = append(out, InboundMessage{
			Adapter:  f.name,
			Cursor:   strconv.FormatInt(item.seq, 10),
			Envelope: item.envelope.Clone(),
		})
		if filter.Limit > 0 && len(out) >= filter.Limit {
			break
		}
	}
	return out, nil
}

func (f *FakeAdapter) Subscribe(_ context.Context, filter HistoryFilter, onMsg func(InboundMessage)) (func(), error) {
	addr := filter.Address
	if addr == "" {
		addr = f.agent
	}
	f.hub.mu.Lock()
	f.hub.nextSub++
	id := f.hub.nextSub
	if f.hub.subs[addr] == nil {
		f.hub.subs[addr] = make(map[uint64]func(InboundMessage))
	}
	f.hub.subs[addr][id] = onMsg
	f.hub.mu.Unlock()

	return func() {
		f.hub.mu.Lock()
		delete(f.hub.subs[addr], id)
		f.hub.mu.Unlock()
	}, nil
}

func (f *FakeAdapter) Health(_ context.Context) (map[string]any, error) {
	return map[string]any{"ok": true, "type": "fake"}, nil
}

func (f *FakeAdapter) Close() error { return nil }

func (f *FakeAdapter) CreateRoom(_ context.Context, in CreateRoomInput) (*CreateRoomResult, error) {
	if !f.caps.Rooms || (in.Private && !f.caps.PrivateRooms) {
		return nil, errors.New("rooms_unsupported", "adapter does not support rooms")
	}
	if !envelope.RoomRe.MatchString(in.Name) {
		return nil, errors.New("bad_room_name", "invalid room name "+in.Name)
	}
	refs, err := envelope.ValidateRefs(in.Refs)
	if err != nil {
		return nil, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
	}

	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	if ex, exists := f.hub.rooms[in.Name]; exists {
		if ex.room.Private && ex.members[f.agent].Status != "member" && !slices.Contains(f.admins, f.agent) {
			return nil, errors.New("room_conflict", fmt.Sprintf("room %s already exists", in.Name))
		}
		return &CreateRoomResult{Room: ex.room, Created: false}, nil
	}
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	room := Room{
		ID:        in.Name,
		Name:      in.Name,
		Purpose:   in.Purpose,
		Subject:   in.Subject,
		Private:   in.Private,
		Owner:     f.agent,
		State:     "open",
		CreatedAt: nowISO,
		Address:   "fake:" + in.Name,
		Refs:      refs,
	}
	f.hub.rooms[in.Name] = &fakeRoomEntry{
		room: room,
		members: map[string]RoomMember{
			f.agent: {Address: f.agent, Status: "member", At: nowISO},
		},
	}
	return &CreateRoomResult{Room: room, Created: true}, nil
}

func (f *FakeAdapter) UpdateRoom(_ context.Context, in UpdateRoomInput) (*Room, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[in.Name]
	if !ok {
		return nil, errors.New("no_room", "no room "+in.Name)
	}
	if ent.room.State != "open" {
		return nil, errors.New("room_archived", "room "+in.Name+" is archived")
	}
	if ent.room.Owner != f.agent && !slices.Contains(f.admins, f.agent) {
		return nil, errors.New("forbidden", "only owner or admin may update room")
	}
	if in.Purpose != nil {
		ent.room.Purpose = *in.Purpose
	}
	if in.Subject != nil {
		s := *in.Subject
		ent.room.Subject = &s
	}
	if in.Refs != nil {
		refs, err := envelope.ValidateRefs(in.Refs)
		if err != nil {
			return nil, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
		}
		ent.room.Refs = refs
	}
	cp := ent.room
	return &cp, nil
}

func (f *FakeAdapter) Invite(_ context.Context, roomName string, addresses []string) ([]InviteOutcome, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[roomName]
	if !ok {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if ent.room.State != "open" {
		return nil, errors.New("room_archived", "room "+roomName+" is archived")
	}
	if ent.members[f.agent].Status != "member" {
		return nil, errors.New("not_member", f.agent+" is not a member of "+roomName)
	}
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	out := make([]InviteOutcome, 0, len(addresses))
	for _, addr := range addresses {
		if st := ent.members[addr].Status; st == "member" {
			out = append(out, InviteOutcome{Address: addr, Status: "already_member"})
			continue
		}
		invBy := f.agent
		ent.members[addr] = RoomMember{Address: addr, Status: "invited", At: nowISO, InvitedBy: &invBy}
		out = append(out, InviteOutcome{Address: addr, Status: "invited"})
	}
	return out, nil
}

func (f *FakeAdapter) Join(_ context.Context, roomName string) (*Room, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[roomName]
	if !ok {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if ent.room.State != "open" {
		return nil, errors.New("room_archived", "room "+roomName+" is archived")
	}
	st := ent.members[f.agent].Status
	if st != "member" {
		if st != "invited" && ent.room.Private {
			return nil, errors.New("not_invited", roomName+" is private")
		}
		ent.members[f.agent] = RoomMember{Address: f.agent, Status: "member", At: time.Now().UTC().Format("2006-01-02T15:04:05.000Z")}
	}
	cp := ent.room
	return &cp, nil
}

func (f *FakeAdapter) Leave(_ context.Context, roomName string) (*Room, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[roomName]
	if !ok {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	st := ent.members[f.agent].Status
	if ent.room.Private && st != "member" {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if st == "member" {
		ent.members[f.agent] = RoomMember{Address: f.agent, Status: "left", At: time.Now().UTC().Format("2006-01-02T15:04:05.000Z")}
	}
	cp := ent.room
	return &cp, nil
}

func (f *FakeAdapter) ArchiveRoom(_ context.Context, roomName string) (*Room, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[roomName]
	if !ok {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if ent.room.Owner != f.agent && !slices.Contains(f.admins, f.agent) {
		return nil, errors.New("forbidden", "only owner or admin may archive room")
	}
	if ent.room.State == "open" {
		nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		ent.room.State = "archived"
		ent.room.ArchivedAt = &nowISO
	}
	cp := ent.room
	return &cp, nil
}

func (f *FakeAdapter) Members(_ context.Context, roomName string) ([]RoomMember, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[roomName]
	if !ok {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	st := ent.members[f.agent].Status
	if ent.room.Private && st != "member" && st != "invited" && !slices.Contains(f.admins, f.agent) {
		return nil, errors.New("not_member", f.agent+" is not a member of "+roomName)
	}
	out := make([]RoomMember, 0, len(ent.members))
	for _, m := range ent.members {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

func (f *FakeAdapter) VisibleRoom(_ context.Context, roomName string) (*Room, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	ent, ok := f.hub.rooms[roomName]
	if !ok {
		return nil, nil
	}
	st := ent.members[f.agent].Status
	if ent.room.Private && st != "member" && st != "invited" && !slices.Contains(f.admins, f.agent) {
		return nil, nil
	}
	cp := ent.room
	return &cp, nil
}

func (f *FakeAdapter) ListRooms(_ context.Context, stateFilter ...string) ([]Room, error) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	want := ""
	if len(stateFilter) > 0 {
		want = stateFilter[0]
	}
	var out []Room
	for _, ent := range f.hub.rooms {
		if want != "" && ent.room.State != want {
			continue
		}
		st := ent.members[f.agent].Status
		if ent.room.Private && st != "member" && st != "invited" && !slices.Contains(f.admins, f.agent) {
			continue
		}
		out = append(out, ent.room)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
