package adapters

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

const LocalDefaultMaxSize = 16384

// LocalOptions parameterizes NewLocalAdapter.
type LocalOptions struct {
	Name              string
	Agent             string
	Root              string
	MaxSize           int
	Admins            []string
	DeviceKeyFP       string
	RevokedDeviceKeys []string
}

// LocalAdapter implements filesystem-based point-to-point and room messaging compatible with Node v1.4.0.
type LocalAdapter struct {
	name              string
	agent             string
	root              string
	maxSize           int
	admins            []string
	deviceKeyFP       string
	revokedDeviceKeys []string
	mu                sync.Mutex
}

// NewLocalAdapter validates agent + root configuration and creates a LocalAdapter.
func NewLocalAdapter(opts LocalOptions) (*LocalAdapter, error) {
	name := opts.Name
	if name == "" {
		name = "local"
	}
	if !envelope.AgentRe.MatchString(opts.Agent) {
		return nil, errors.New("bad_config", fmt.Sprintf("invalid local agent id %q", opts.Agent))
	}
	if opts.Root == "" {
		return nil, errors.New("bad_config", "local adapter requires root path")
	}
	maxSz := opts.MaxSize
	if maxSz <= 0 {
		maxSz = LocalDefaultMaxSize
	}
	return &LocalAdapter{
		name:              name,
		agent:             opts.Agent,
		root:              opts.Root,
		maxSize:           maxSz,
		admins:            slices.Clone(opts.Admins),
		deviceKeyFP:       strings.ToLower(strings.TrimSpace(opts.DeviceKeyFP)),
		revokedDeviceKeys: slices.Clone(opts.RevokedDeviceKeys),
	}, nil
}

// SetInviteIssuer updates the device key fingerprint and admin flag used when stamping room invites.
func (l *LocalAdapter) SetInviteIssuer(deviceKeyFP string, isAdmin bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if fp := strings.ToLower(strings.TrimSpace(deviceKeyFP)); fp != "" {
		l.deviceKeyFP = fp
	}
	if isAdmin && !slices.Contains(l.admins, l.agent) {
		l.admins = append(l.admins, l.agent)
	}
}

func (l *LocalAdapter) Name() string      { return l.name }
func (l *LocalAdapter) Type() string      { return "local" }
func (l *LocalAdapter) Agent() string     { return l.agent }
func (l *LocalAdapter) Principal() string { return l.agent }
func (l *LocalAdapter) Capabilities() Capabilities {
	return Capabilities{
		Send:         true,
		Receive:      true,
		Threads:      true,
		Attachments:  true,
		History:      true,
		Rooms:        true,
		PrivateRooms: true,
		Invite:       true,
		Archive:      true,
		Wake:         false,
		MaxSize:      l.maxSize,
	}
}
func (l *LocalAdapter) CredentialSpec() []CredentialSpec { return nil }
func (l *LocalAdapter) Issue(_ string, _ string, _ func(string) string) (*IssueResult, error) {
	return &IssueResult{Credentials: map[string]string{}, Config: map[string]any{"type": "local"}}, nil
}
func (l *LocalAdapter) OnEnroll(_ string, cfg map[string]any) (map[string]any, error) {
	return map[string]any{"type": "local"}, nil
}
func (l *LocalAdapter) Revoke(agent string) (*RevokeGuidance, error) {
	return &RevokeGuidance{Rotate: []string{}, Notes: []string{"local filesystem transport: remove registry permissions for " + agent}}, nil
}

func (l *LocalAdapter) boxDir(address, box string) (string, error) {
	if !envelope.AgentRe.MatchString(address) && !envelope.RoomRe.MatchString(address) {
		return "", errors.New("bad_address", fmt.Sprintf("invalid address %q", address))
	}
	if box != "outbox" {
		box = "inbox"
	}
	return filepath.Join(l.root, "agents", address, box), nil
}

func (l *LocalAdapter) roomDir(name string) (string, error) {
	if !envelope.RoomRe.MatchString(name) {
		return "", errors.New("bad_room_name", fmt.Sprintf("invalid room name %q", name))
	}
	return filepath.Join(l.root, "rooms", name), nil
}

func (l *LocalAdapter) readRoom(name string) (*Room, error) {
	dir, err := l.roomDir(name)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "room.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New("no_room", "no room "+name)
		}
		return nil, err
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	if rm.Refs == nil {
		rm.Refs = []string{}
	}
	return &rm, nil
}

func (l *LocalAdapter) readMember(room *Room, addr string) (*RoomMember, error) {
	dir, err := l.roomDir(room.Name)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "members", addr+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			if room.Owner == addr {
				return &RoomMember{Address: addr, Status: "member"}, nil
			}
			return nil, nil
		}
		return nil, err
	}
	var m RoomMember
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (l *LocalAdapter) memberStatus(room *Room, addr string) (string, error) {
	m, err := l.readMember(room, addr)
	if err != nil || m == nil {
		return "", err
	}
	return m.Status, nil
}

func (l *LocalAdapter) setMember(name, addr, status, invitedBy string) error {
	dir, err := l.roomDir(name)
	if err != nil {
		return err
	}
	mDir := filepath.Join(dir, "members")
	if err := os.MkdirAll(mDir, 0o700); err != nil {
		return err
	}
	var inv *string
	var issuedBy *IssuerProof
	inviterWasAdmin := false
	if invitedBy != "" {
		inv = &invitedBy
		if status == "invited" {
			issuedBy = &IssuerProof{
				Actor:       invitedBy,
				DeviceKeyFP: l.deviceKeyFP,
			}
			inviterWasAdmin = slices.Contains(l.admins, invitedBy)
		}
	}
	mem := RoomMember{
		Address:         addr,
		Status:          status,
		At:              time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		InvitedBy:       inv,
		IssuedBy:        issuedBy,
		InviterWasAdmin: inviterWasAdmin,
	}
	return writeJSONAtomicPrivate(filepath.Join(mDir, addr+".json"), mem)
}

func writeJSONAtomicPrivate(target string, v any) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := fmt.Sprintf("%s.%d.tmp", target, time.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(target, 0o600)
	return nil
}

func (l *LocalAdapter) Send(_ context.Context, env *envelope.Envelope, opts SendOptions) (*SendReceipt, error) {
	if err := envelope.Validate(env); err != nil {
		return nil, err
	}
	if env.From != l.agent {
		return nil, errors.New("identity", fmt.Sprintf("adapter is bound to %s, not %s", l.agent, env.From))
	}
	if envelope.BodyBytes(env.Body) > l.maxSize {
		return nil, errors.New("too_large", fmt.Sprintf("body exceeds adapter max_size %d", l.maxSize))
	}
	targets := opts.Recipients
	if targets == nil {
		targets = []string{env.To}
	}

	if env.Room != nil {
		room, err := l.readRoom(*env.Room)
		if err != nil {
			return nil, err
		}
		if !opts.System {
			if room.State != "open" {
				return nil, errors.New("room_archived", fmt.Sprintf("room %s is archived", *env.Room))
			}
			st, _ := l.memberStatus(room, l.agent)
			if st != "member" {
				return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", l.agent, *env.Room))
			}
		}
		for _, t := range targets {
			st, _ := l.memberStatus(room, t)
			isInvite := opts.System && env.Marker == "INVITE" && st == "invited"
			if (env.To != room.Name && t != env.To) || (st != "member" && !isInvite) {
				return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", t, room.Name))
			}
		}
	}

	for _, t := range targets {
		if _, err := l.boxDir(t, "inbox"); err != nil {
			return nil, err
		}
	}

	record := map[string]any{
		"v": 1,
		"transport": map[string]any{
			"adapter": l.name,
			"sender":  l.agent,
			"uid":     os.Getuid(),
			"sent_at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		},
		"envelope": env,
	}

	if outDir, err := l.boxDir(l.agent, "outbox"); err == nil {
		_, _ = state.AppendMail(outDir, record, env.ID)
	}
	if env.Room != nil && (env.To == *env.Room || env.To == "room:"+*env.Room) {
		if rDir, err := l.roomDir(*env.Room); err == nil {
			_, _ = state.AppendMail(filepath.Join(rDir, "messages"), record, env.ID)
		}
	}
	fresh := 0
	for _, t := range targets {
		inDir, err := l.boxDir(t, "inbox")
		if err != nil {
			return nil, err
		}
		appended, err := state.AppendMail(inDir, record, env.ID)
		if err != nil {
			return nil, err
		}
		if appended {
			fresh++
		}
	}

	return &SendReceipt{
		Adapter:   l.name,
		ID:        env.ID,
		Ref:       fmt.Sprintf("local:%s/%s", l.agent, env.ID),
		Duplicate: fresh == 0,
		Delivered: slices.Clone(targets),
	}, nil
}

func (l *LocalAdapter) History(_ context.Context, filter HistoryFilter) ([]InboundMessage, error) {
	addr := filter.Address
	if addr == "" {
		addr = l.agent
	}
	dir, err := l.boxDir(addr, filter.Box)
	if err != nil {
		return nil, err
	}
	afterSeq := uint64(0)
	if filter.Since != "" {
		if n, perr := strconv.ParseUint(filter.Since, 10, 64); perr == nil {
			afterSeq = n
		}
	}
	entries, err := state.ReadMailSince(dir, afterSeq)
	if err != nil {
		return nil, err
	}
	var out []InboundMessage
	for _, e := range entries {
		envRaw, ok := e.Data["envelope"]
		if !ok {
			continue
		}
		b, err := json.Marshal(envRaw)
		if err != nil {
			continue
		}
		var env envelope.Envelope
		if err := json.Unmarshal(b, &env); err != nil {
			continue
		}
		if env.Refs == nil {
			env.Refs = []string{}
		}
		if env.Via == nil {
			env.Via = []string{}
		}
		if filter.Thread != "" && env.Thread != filter.Thread {
			continue
		}
		if filter.Room != nil {
			if env.Room == nil || *env.Room != *filter.Room {
				continue
			}
		}
		out = append(out, InboundMessage{
			Adapter:  l.name,
			Cursor:   strconv.FormatUint(e.Seq, 10),
			Envelope: &env,
		})
		if filter.Limit > 0 && len(out) >= filter.Limit {
			break
		}
	}
	return out, nil
}

func (l *LocalAdapter) Subscribe(ctx context.Context, filter HistoryFilter, onMsg func(InboundMessage)) (func(), error) {
	stopCh := make(chan struct{})
	var once sync.Once
	cursor := filter.Since
	go func() {
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				f := filter
				f.Since = cursor
				msgs, err := l.History(ctx, f)
				if err != nil || len(msgs) == 0 {
					continue
				}
				for _, m := range msgs {
					cursor = m.Cursor
					if onMsg != nil {
						onMsg(m)
					}
				}
			}
		}
	}()
	return func() {
		once.Do(func() { close(stopCh) })
	}, nil
}

func (l *LocalAdapter) Health(_ context.Context) (map[string]any, error) {
	if err := os.MkdirAll(l.root, 0o700); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, err
	}
	return map[string]any{"ok": true, "type": "local", "root": l.root}, nil
}

func (l *LocalAdapter) Close() error { return nil }

func (l *LocalAdapter) CreateRoom(_ context.Context, in CreateRoomInput) (*CreateRoomResult, error) {
	dir, err := l.roomDir(in.Name)
	if err != nil {
		return nil, err
	}
	cleanRefs, err := envelope.ValidateRefs(in.Refs)
	if err != nil {
		return nil, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
	}
	if err := os.MkdirAll(filepath.Join(dir, ".tmp"), 0o700); err != nil {
		return nil, err
	}
	effectiveReplay := DefaultReplayOnJoin(in.Private, 0)
	if in.ReplayOnJoin != nil {
		effectiveReplay = ClampReplayOnJoin(*in.ReplayOnJoin, 0)
	}
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	room := Room{
		ID:           in.Name,
		Name:         in.Name,
		Purpose:      in.Purpose,
		Subject:      in.Subject,
		Private:      in.Private,
		Owner:        l.agent,
		State:        "open",
		CreatedAt:    nowISO,
		Address:      "local:" + in.Name,
		Refs:         cleanRefs,
		ReplayOnJoin: effectiveReplay,
	}
	raw, _ := json.MarshalIndent(room, "", "  ")
	raw = append(raw, '\n')

	var tokBytes [8]byte
	_, _ = rand.Read(tokBytes[:])
	tmp := filepath.Join(dir, ".tmp", hex.EncodeToString(tokBytes[:]))
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return nil, err
	}
	target := filepath.Join(dir, "room.json")
	created := true
	errLink := os.Link(tmp, target)
	_ = os.Remove(tmp)
	if errLink != nil {
		if !os.IsExist(errLink) {
			return nil, errLink
		}
		created = false
	}
	if created {
		_ = l.setMember(in.Name, l.agent, "member", "")
		return &CreateRoomResult{Room: room, Created: true}, nil
	}
	existing, err := l.readRoom(in.Name)
	if err != nil {
		return nil, err
	}
	if existing.Private {
		st, _ := l.memberStatus(existing, l.agent)
		if st != "member" && !slices.Contains(l.admins, l.agent) {
			return nil, errors.New("room_conflict", fmt.Sprintf("room %s already exists", in.Name))
		}
	}
	return &CreateRoomResult{Room: *existing, Created: false}, nil
}

func (l *LocalAdapter) UpdateRoom(_ context.Context, in UpdateRoomInput) (*Room, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rm, err := l.readRoom(in.Name)
	if err != nil {
		return nil, err
	}
	if rm.State != "open" {
		return nil, errors.New("room_archived", fmt.Sprintf("room %s is archived", in.Name))
	}
	if rm.Owner != l.agent && !slices.Contains(l.admins, l.agent) {
		return nil, errors.New("forbidden", fmt.Sprintf("only the owner or an admin may update %s", in.Name))
	}
	if in.Purpose != nil {
		rm.Purpose = *in.Purpose
	}
	if in.Subject != nil {
		s := *in.Subject
		rm.Subject = &s
	}
	if in.Refs != nil {
		refs, err := envelope.ValidateRefs(in.Refs)
		if err != nil {
			return nil, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
		}
		rm.Refs = refs
	}
	if in.ReplayOnJoin != nil {
		rm.ReplayOnJoin = ClampReplayOnJoin(*in.ReplayOnJoin, 0)
	}
	dir, _ := l.roomDir(in.Name)
	if err := writeJSONAtomicPrivate(filepath.Join(dir, "room.json"), rm); err != nil {
		return nil, err
	}
	return rm, nil
}

func (l *LocalAdapter) Invite(_ context.Context, roomName string, addresses []string) ([]InviteOutcome, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rm, err := l.readRoom(roomName)
	if err != nil {
		return nil, err
	}
	if rm.State != "open" {
		return nil, errors.New("room_archived", "room "+roomName+" is archived")
	}
	st, _ := l.memberStatus(rm, l.agent)
	if st != "member" {
		return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", l.agent, roomName))
	}
	out := make([]InviteOutcome, 0, len(addresses))
	for _, addr := range addresses {
		mst, _ := l.memberStatus(rm, addr)
		if mst == "member" {
			out = append(out, InviteOutcome{Address: addr, Status: "already_member"})
			continue
		}
		if err := l.setMember(roomName, addr, "invited", l.agent); err != nil {
			return nil, err
		}
		out = append(out, InviteOutcome{Address: addr, Status: "invited"})
	}
	return out, nil
}

func (l *LocalAdapter) Join(ctx context.Context, roomName string) (*Room, error) {
	res, err := l.JoinWithOptions(ctx, roomName, JoinRoomOptions{})
	if err != nil {
		return nil, err
	}
	rm := res.Room
	return &rm, nil
}

func (l *LocalAdapter) JoinWithOptions(_ context.Context, roomName string, opts JoinRoomOptions) (*JoinRoomResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rm, err := l.readRoom(roomName)
	if err != nil {
		return nil, err
	}
	if rm.State != "open" {
		return nil, errors.New("room_archived", "room "+roomName+" is archived")
	}
	mem, err := l.readMember(rm, l.agent)
	if err != nil {
		return nil, err
	}
	st := ""
	if mem != nil {
		st = mem.Status
	}
	if st != "member" && st != "invited" && rm.Private {
		return nil, errors.New("not_invited", fmt.Sprintf("%s is private: ask a member to invite %s", roomName, l.agent))
	}
	if st == "invited" && mem != nil && mem.IssuedBy != nil {
		if fp := strings.ToLower(strings.TrimSpace(mem.IssuedBy.DeviceKeyFP)); fp != "" {
			for _, rev := range l.revokedDeviceKeys {
				if strings.EqualFold(strings.TrimSpace(rev), fp) {
					return nil, errors.New("inviter_revoked", fmt.Sprintf("invite for %s to %s is no longer valid: inviter %s device key was revoked", l.agent, roomName, mem.IssuedBy.Actor))
				}
			}
		}
		if mem.InviterWasAdmin && !slices.Contains(l.admins, mem.IssuedBy.Actor) {
			return nil, errors.New("inviter_revoked", fmt.Sprintf("invite for %s to %s is no longer valid: inviter %s was removed from rooms.admins", l.agent, roomName, mem.IssuedBy.Actor))
		}
	}
	allowedReplay := EffectiveReplayOnJoin(*rm, 0)
	if opts.ReplayLast > 0 && rm.Private && allowedReplay == 0 {
		return nil, errors.New("not_allowed", "pre-join replay is disabled on private room "+roomName)
	}
	if st != "member" {
		if err := l.setMember(roomName, l.agent, "member", ""); err != nil {
			return nil, err
		}
	}
	res := &JoinRoomResult{Room: *rm}
	if opts.ReplayLast > 0 && allowedReplay > 0 {
		n := min(opts.ReplayLast, allowedReplay, MaxRoomHistoryLimit)
		rows, err := l.readRoomLog(roomName)
		if err != nil {
			return nil, err
		}
		page := SliceRoomHistory(roomName, rows, RoomHistoryQuery{Room: roomName, Limit: n}, 0)
		res.Replayed = page.Rows
	}
	return res, nil
}

func (l *LocalAdapter) RoomHistory(_ context.Context, q RoomHistoryQuery) (*RoomHistoryPage, error) {
	if strings.TrimSpace(q.Room) == "" {
		return nil, errors.New("bad_room_name", "room name is required")
	}
	rm, err := l.readRoom(q.Room)
	if err != nil {
		return nil, err
	}
	st, _ := l.memberStatus(rm, l.agent)
	if st != "member" && !slices.Contains(l.admins, l.agent) {
		if rm.Private {
			return nil, errors.New("no_room", "no room "+q.Room)
		}
		return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", l.agent, q.Room))
	}
	rows, err := l.readRoomLog(q.Room)
	if err != nil {
		return nil, err
	}
	page := SliceRoomHistory(q.Room, rows, q, 0)
	return &page, nil
}

func (l *LocalAdapter) readRoomLog(roomName string) ([]HistoryRow, error) {
	dir, err := l.roomDir(roomName)
	if err != nil {
		return nil, err
	}
	entries, err := state.ReadMailSince(filepath.Join(dir, "messages"), 0)
	if err != nil {
		return nil, err
	}
	rows := make([]HistoryRow, 0, len(entries))
	for _, e := range entries {
		envRaw, ok := e.Data["envelope"]
		if !ok {
			continue
		}
		b, err := json.Marshal(envRaw)
		if err != nil {
			continue
		}
		var env envelope.Envelope
		if err := json.Unmarshal(b, &env); err != nil {
			continue
		}
		if env.Refs == nil {
			env.Refs = []string{}
		}
		if env.Via == nil {
			env.Via = []string{}
		}
		rows = append(rows, HistoryRow{
			Seq:      e.Seq,
			Cursor:   strconv.FormatUint(e.Seq, 10),
			Envelope: &env,
		})
	}
	return rows, nil
}

func (l *LocalAdapter) Leave(_ context.Context, roomName string) (*Room, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rm, err := l.readRoom(roomName)
	if err != nil {
		return nil, err
	}
	st, _ := l.memberStatus(rm, l.agent)
	if rm.Private && st != "member" {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if st == "member" {
		_ = l.setMember(roomName, l.agent, "left", "")
	}
	return rm, nil
}

func (l *LocalAdapter) ArchiveRoom(_ context.Context, roomName string) (*Room, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rm, err := l.readRoom(roomName)
	if err != nil {
		return nil, err
	}
	if rm.Owner != l.agent && !slices.Contains(l.admins, l.agent) {
		return nil, errors.New("forbidden", fmt.Sprintf("only the owner or an admin may archive %s", roomName))
	}
	if rm.State == "open" {
		nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		rm.State = "archived"
		rm.ArchivedAt = &nowISO
		dir, _ := l.roomDir(roomName)
		if err := writeJSONAtomicPrivate(filepath.Join(dir, "room.json"), rm); err != nil {
			return nil, err
		}
	}
	return rm, nil
}

func (l *LocalAdapter) Members(_ context.Context, roomName string) ([]RoomMember, error) {
	rm, err := l.readRoom(roomName)
	if err != nil {
		return nil, err
	}
	st, _ := l.memberStatus(rm, l.agent)
	if rm.Private && st != "member" && st != "invited" && !slices.Contains(l.admins, l.agent) {
		return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", l.agent, roomName))
	}
	dir, _ := l.roomDir(roomName)
	mDir := filepath.Join(dir, "members")
	entries, err := os.ReadDir(mDir)
	seen := map[string]RoomMember{}
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, rErr := os.ReadFile(filepath.Join(mDir, e.Name()))
			if rErr != nil {
				continue
			}
			var m RoomMember
			if json.Unmarshal(raw, &m) == nil {
				seen[m.Address] = m
			}
		}
	}
	if _, ok := seen[rm.Owner]; !ok {
		seen[rm.Owner] = RoomMember{Address: rm.Owner, Status: "member", At: rm.CreatedAt}
	}
	out := make([]RoomMember, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

func (l *LocalAdapter) VisibleRoom(_ context.Context, roomName string) (*Room, error) {
	rm, err := l.readRoom(roomName)
	if err != nil {
		if errors.HasCode(err, "no_room") {
			return nil, nil
		}
		return nil, err
	}
	st, _ := l.memberStatus(rm, l.agent)
	if rm.Private && st != "member" && st != "invited" && !slices.Contains(l.admins, l.agent) {
		return nil, nil
	}
	return rm, nil
}

func (l *LocalAdapter) ListRooms(_ context.Context, stateFilter ...string) ([]Room, error) {
	roomsRoot := filepath.Join(l.root, "rooms")
	entries, err := os.ReadDir(roomsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return []Room{}, nil
		}
		return nil, err
	}
	want := ""
	if len(stateFilter) > 0 {
		want = stateFilter[0]
	}
	var out []Room
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rm, err := l.VisibleRoom(context.Background(), e.Name())
		if err != nil || rm == nil {
			continue
		}
		if want != "" && rm.State != want {
			continue
		}
		out = append(out, *rm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
