package router

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// RoomConfig mirrors `config.rooms` policy rules.
type RoomConfig struct {
	Adapters         []string
	CreateBy         []string // ["*"] or list of agent IDs / roles
	Admins           []string
	NamePrefix       string
	NamePattern      string
	MaxOpen          int
	PrivateByDefault bool
	ArchiveOnMarkers []string
	MaxIdleHours     float64
	MaxReplayOnJoin  int
}

// RoomManager coordinates room policy enforcement, adapter fan-out, local room state, and control invites.
type RoomManager struct {
	router *Router
}

func (rm *RoomManager) cfg() RoomConfig {
	out := RoomConfig{
		CreateBy:         []string{"*"},
		NamePattern:      `^[a-z0-9][a-z0-9-]{0,79}$`,
		MaxOpen:          20,
		PrivateByDefault: true,
	}
	rawRooms, _ := rm.router.RawConfig["rooms"].(map[string]any)
	if rawRooms == nil {
		return out
	}
	if s, ok := rawRooms["create_by"].(string); ok {
		out.CreateBy = []string{s}
	} else if arr := strSlice(rawRooms["create_by"]); len(arr) > 0 {
		out.CreateBy = arr
	}
	out.Admins = strSlice(rawRooms["admins"])
	out.Adapters = strSlice(rawRooms["adapters"])
	if p, ok := rawRooms["name_prefix"].(string); ok {
		out.NamePrefix = p
	}
	if np, ok := rawRooms["name_pattern"].(string); ok && np != "" {
		out.NamePattern = np
	}
	if mo, ok := numInt(rawRooms["max_open"]); ok && mo > 0 {
		out.MaxOpen = mo
	}
	if pb, ok := rawRooms["private_by_default"].(bool); ok {
		out.PrivateByDefault = pb
	}
	out.ArchiveOnMarkers = strSlice(rawRooms["archive_on_markers"])
	if f, ok := numFloat(rawRooms["max_idle_hours"]); ok && f > 0 {
		out.MaxIdleHours = f
	}
	if mr, ok := numInt(rawRooms["max_replay_on_join"]); ok && mr >= 0 {
		if mr > adapters.MaxRoomHistoryLimit {
			mr = adapters.MaxRoomHistoryLimit
		}
		out.MaxReplayOnJoin = mr
	}
	return out
}

func (rm *RoomManager) isRoomAdmin(agent string, c RoomConfig) bool {
	if agent == "" {
		return false
	}
	return rm.router.matchesAgentOrRoleList(agent, c.Admins)
}

func (rm *RoomManager) isRevokedDeviceKey(fp string) bool {
	norm := strings.ToLower(strings.TrimSpace(fp))
	if norm == "" || rm.router == nil || rm.router.RawConfig == nil {
		return false
	}
	for _, section := range []string{"rooms", "enroll", "registry"} {
		if m, _ := rm.router.RawConfig[section].(map[string]any); m != nil {
			for _, candidate := range strSlice(m["revoked_device_keys"]) {
				if strings.EqualFold(strings.TrimSpace(candidate), norm) {
					return true
				}
			}
		}
	}
	return false
}

type inviteIssuerSetter interface {
	SetInviteIssuer(deviceKeyFP string, isAdmin bool)
}

func (rm *RoomManager) verifyRoomInviteAuthority(ctx context.Context, rc adapters.RoomCapable, roomName, selfAddr string, c RoomConfig) error {
	members, err := rc.Members(ctx, roomName)
	if err != nil {
		return nil
	}
	for _, m := range members {
		if m.Address != selfAddr && m.Address != rm.router.Self {
			continue
		}
		if m.Status != "invited" || m.IssuedBy == nil {
			return nil
		}
		if m.IssuedBy.DeviceKeyFP != "" && rm.isRevokedDeviceKey(m.IssuedBy.DeviceKeyFP) {
			return errors.New("inviter_revoked", fmt.Sprintf("invite to %s was issued by revoked device key for %s", roomName, m.IssuedBy.Actor))
		}
		if m.InviterWasAdmin && !rm.isRoomAdmin(m.IssuedBy.Actor, c) {
			return errors.New("inviter_revoked", fmt.Sprintf("invite to %s is no longer valid: inviter %s was removed from rooms.admins", roomName, m.IssuedBy.Actor))
		}
		return nil
	}
	return nil
}

func (rm *RoomManager) roomAdapters(c RoomConfig) []adapters.Adapter {
	names := c.Adapters
	if len(names) == 0 {
		names = rm.router.Routes
	}
	var out []adapters.Adapter
	for _, n := range names {
		if ad := rm.router.Adapters[n]; ad != nil {
			out = append(out, ad)
		}
	}
	return out
}

// Create creates or joins an idempotent room across configured room adapters after policy/prefix/quota checks.
func (rm *RoomManager) Create(ctx context.Context, in adapters.CreateRoomInput, privateOverride *bool) (*adapters.CreateRoomResult, error) {
	c := rm.cfg()
	if !rm.router.matchesAgentOrRoleList(rm.router.Self, c.CreateBy) {
		return nil, errors.New("forbidden", fmt.Sprintf("%s is not allowed to create rooms", rm.router.Self))
	}

	cleanRefs, err := envelope.ValidateRefs(in.Refs)
	if err != nil {
		return nil, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
	}
	in.Refs = cleanRefs

	scanFields := map[string]any{"purpose": in.Purpose, "refs": cleanRefs}
	if in.Subject != nil {
		scanFields["subject"] = *in.Subject
	}
	if hits := secrets.ScanFields(scanFields); len(hits) > 0 {
		rm.router.emit("room.secret_blocked", "router", map[string]any{"rule": hits[0].Rule, "field": hits[0].Field, "action": "create"})
		return nil, errors.New("secret_detected", fmt.Sprintf("refused: the room %s looks like it contains a secret (%s). Nothing was created.", hits[0].Field, hits[0].Rule))
	}

	name := strings.ToLower(strings.TrimSpace(in.Name))
	if name == "" && in.Subject != nil {
		base := slugRoom(*in.Subject)
		if c.NamePrefix != "" {
			pref := strings.TrimSuffix(strings.ToLower(c.NamePrefix), "-")
			name = pref + "-" + base
		} else {
			name = base
		}
	}
	if c.NamePrefix != "" {
		pref := strings.TrimSuffix(strings.ToLower(c.NamePrefix), "-")
		if !strings.HasPrefix(name, pref+"-") && name != pref {
			return nil, errors.New("bad_room_name", fmt.Sprintf("room name %q must start with prefix %q", name, c.NamePrefix))
		}
	}
	pat, err := regexp.Compile(c.NamePattern)
	if err != nil || !pat.MatchString(name) {
		return nil, errors.New("bad_room_name", fmt.Sprintf("room name %q fails pattern %s", name, c.NamePattern))
	}
	in.Name = name

	if privateOverride != nil {
		in.Private = *privateOverride
	} else {
		in.Private = c.PrivateByDefault
	}
	if in.ReplayOnJoin != nil {
		clamped := adapters.ClampReplayOnJoin(*in.ReplayOnJoin, c.MaxReplayOnJoin)
		in.ReplayOnJoin = &clamped
	} else if !in.Private && c.MaxReplayOnJoin > 0 && c.MaxReplayOnJoin < adapters.DefaultPublicReplayOnJoin {
		clamped := c.MaxReplayOnJoin
		in.ReplayOnJoin = &clamped
	}

	ads := rm.roomAdapters(c)
	var capAds []adapters.RoomCapable
	for _, ad := range ads {
		caps := ad.Capabilities()
		if !caps.Rooms || (in.Private && !caps.PrivateRooms) {
			return nil, errors.New("rooms_unsupported", fmt.Sprintf("adapter %s does not support this room mode", ad.Name()))
		}
		rc, ok := ad.(adapters.RoomCapable)
		if !ok {
			return nil, errors.New("rooms_unsupported", fmt.Sprintf("adapter %s lacks RoomCapable", ad.Name()))
		}
		capAds = append(capAds, rc)
	}
	if len(capAds) == 0 {
		return nil, errors.New("rooms_unsupported", "no room-capable adapters configured")
	}

	existingVisible := false
	for _, rc := range capAds {
		if r, err := rc.VisibleRoom(ctx, name); err == nil && r != nil {
			existingVisible = true
			break
		}
	}
	if !existingVisible {
		openRooms, _ := rm.ListRooms(ctx, ListRoomsOptions{State: "open"})
		if c.MaxOpen > 0 && len(openRooms) >= c.MaxOpen {
			return nil, errors.New("too_many_rooms", fmt.Sprintf("open room limit (%d) reached", c.MaxOpen))
		}
	}

	var firstRes *adapters.CreateRoomResult
	adapterMeta := map[string]any{}
	anyCreated := false
	for i, rc := range capAds {
		res, err := rc.CreateRoom(ctx, in)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			firstRes = res
		}
		if res.Created {
			anyCreated = true
		}
		adapterMeta[ads[i].Name()] = map[string]any{"address": res.Room.Address}
	}

	roomDoc := map[string]any{
		"name":       name,
		"purpose":    firstRes.Room.Purpose,
		"subject":    firstRes.Room.Subject,
		"private":    firstRes.Room.Private,
		"owner":      firstRes.Room.Owner,
		"state":      firstRes.Room.State,
		"created_at": firstRes.Room.CreatedAt,
		"refs":       firstRes.Room.Refs,
		"adapters":   adapterMeta,
	}
	_ = rm.router.State.PutRoom(ctx, roomDoc)
	_ = rm.router.State.TouchRoom(ctx, name, rm.router.Now().UTC().Format("2006-01-02T15:04:05.000Z"))

	firstRes.Created = anyCreated
	return firstRes, nil
}

func (rm *RoomManager) lookupRoomMeta(ctx context.Context, roomName string, ads []adapters.Adapter) (stateStr, subject, purpose string, refs []string) {
	for _, ad := range ads {
		if rc, ok := ad.(adapters.RoomCapable); ok && ad.Capabilities().Rooms {
			if r, err := rc.VisibleRoom(ctx, roomName); err == nil && r != nil {
				stateStr = r.State
				if r.Subject != nil {
					subject = *r.Subject
				}
				purpose = r.Purpose
				refs = slices.Clone(r.Refs)
				return stateStr, subject, purpose, refs
			}
		}
	}
	if cached, _ := rm.router.State.GetRoom(ctx, roomName); cached != nil {
		stateStr, _ = cached["state"].(string)
		subject, _ = cached["subject"].(string)
		purpose, _ = cached["purpose"].(string)
		refs = strSlice(cached["refs"])
	}
	return stateStr, subject, purpose, refs
}

// Invite invites targets on room adapters that support invite, and delivers INVITE notice envelopes when possible.
func (rm *RoomManager) Invite(ctx context.Context, roomName string, targets []string) ([]map[string]any, error) {
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	out := make([]map[string]any, 0, len(targets))

	_, roomSubject, roomPurpose, roomRefs := rm.lookupRoomMeta(ctx, roomName, ads)
	inviteThread := roomName
	if roomSubject != "" {
		inviteThread = roomSubject
	}
	inviteRefs := make([]string, 0, 1+len(roomRefs))
	inviteRefs = append(inviteRefs, "room:"+roomName)
	for _, rf := range roomRefs {
		if rf == "" || slices.Contains(inviteRefs, rf) {
			continue
		}
		if len(inviteRefs) >= envelope.MaxRefsCount {
			break
		}
		inviteRefs = append(inviteRefs, rf)
	}
	inviteBody := fmt.Sprintf("%s invites you to room %s", rm.router.Self, roomName)
	if roomPurpose != "" {
		inviteBody += ": " + roomPurpose
	}

	for _, rawT := range targets {
		t := rm.router.resolveTarget(rawT)
		if rm.router.Identity != nil {
			d, lErr := rm.router.Identity.Lookup(t)
			if lErr != nil {
				return nil, lErr
			}
			if d != nil {
				if d.Legacy && d.Principal != "" {
					t = d.Principal
				} else if d.Mailbox != "" {
					t = d.Mailbox
				}
			}
		}
		perAdapter := map[string]any{}
		invited := false
		unsupportedAll := true
		for _, ad := range ads {
			if !ad.Capabilities().Invite {
				perAdapter[ad.Name()] = "unsupported"
				continue
			}
			unsupportedAll = false
			rc, ok := ad.(adapters.RoomCapable)
			if !ok {
				perAdapter[ad.Name()] = "unsupported"
				continue
			}
			if setter, ok := ad.(inviteIssuerSetter); ok {
				fp := ""
				if rm.router.Identity != nil {
					fp = rm.router.Identity.Device
				}
				setter.SetInviteIssuer(fp, rm.isRoomAdmin(rm.router.Self, c))
			}
			res, err := rc.Invite(ctx, roomName, []string{t})
			if err != nil {
				return nil, err
			}
			if len(res) > 0 {
				perAdapter[ad.Name()] = res[0].Status
				if res[0].Status == "invited" || res[0].Status == "already_member" {
					invited = true
				}
			}
		}
		status := "invited"
		if unsupportedAll {
			status = "unsupported"
		}
		inviteSent := false
		if invited && !unsupportedAll {
			rmCopy := roomName
			env, err := envelope.CreateEnvelope(envelope.CreateInput{
				Room:    &rmCopy,
				Thread:  inviteThread,
				From:    rm.router.Self,
				To:      t,
				Marker:  "INVITE",
				Subject: roomName,
				Body:    inviteBody,
				Refs:    inviteRefs,
			})
			if err == nil {
				if rm.router.Protocol != nil {
					if prep, pErr := rm.router.Protocol.Prepare(ctx, env); pErr == nil {
						env = prep
					}
				}
				if rm.router.Identity != nil {
					if signed, sErr := rm.router.Identity.SignEnvelope(env); sErr == nil {
						env = signed
					}
				}
				for _, ad := range ads {
					if ad.Capabilities().Invite {
						if _, sErr := ad.Send(ctx, env, adapters.SendOptions{Recipients: []string{t}, System: true}); sErr == nil {
							inviteSent = true
						}
					}
				}
			}
		}
		out = append(out, map[string]any{
			"address":     t,
			"status":      status,
			"adapters":    perAdapter,
			"invite_sent": inviteSent,
		})
	}
	return out, nil
}

// Join joins a room on all room-capable adapters.
func (rm *RoomManager) Join(ctx context.Context, roomName string) (*adapters.Room, error) {
	res, err := rm.JoinWithOptions(ctx, roomName, adapters.JoinRoomOptions{})
	if err != nil {
		return nil, err
	}
	r := res.Room
	return &r, nil
}

// JoinWithOptions joins a room on all room-capable adapters and optionally replays up to ReplayLast
// pre-join messages when permitted by room policy.
func (rm *RoomManager) JoinWithOptions(ctx context.Context, roomName string, opts adapters.JoinRoomOptions) (*adapters.JoinRoomResult, error) {
	c := rm.cfg()
	if opts.ReplayLast < 0 {
		return nil, errors.New("bad_limit", "replay_last must be non-negative")
	}
	if opts.ReplayLast > adapters.MaxRoomHistoryLimit {
		opts.ReplayLast = adapters.MaxRoomHistoryLimit
	}
	if c.MaxReplayOnJoin > 0 && opts.ReplayLast > c.MaxReplayOnJoin {
		opts.ReplayLast = c.MaxReplayOnJoin
	}
	ads := rm.roomAdapters(c)
	var last *adapters.Room
	var replayed []adapters.HistoryRow
	for _, ad := range ads {
		if rc, ok := ad.(adapters.RoomCapable); ok && ad.Capabilities().Rooms {
			if err := rm.verifyRoomInviteAuthority(ctx, rc, roomName, ad.Agent(), c); err != nil {
				return nil, err
			}
			if opts.ReplayLast > 0 {
				if hc, ok := ad.(adapters.RoomHistoryCapable); ok {
					res, err := hc.JoinWithOptions(ctx, roomName, opts)
					if err != nil {
						return nil, err
					}
					r := res.Room
					last = &r
					if len(replayed) == 0 && len(res.Replayed) > 0 {
						replayed = res.Replayed
					}
					continue
				}
			}
			res, err := rc.Join(ctx, roomName)
			if err != nil {
				return nil, err
			}
			last = res
		}
	}
	if last == nil {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if rm.router.State != nil {
		patch := map[string]any{
			"name":       last.Name,
			"purpose":    last.Purpose,
			"subject":    last.Subject,
			"private":    last.Private,
			"owner":      last.Owner,
			"state":      last.State,
			"created_at": last.CreatedAt,
			"refs":       last.Refs,
		}
		if last.ReplayOnJoin > 0 {
			patch["replay_on_join"] = last.ReplayOnJoin
		}
		_, _ = rm.router.State.MergeRoom(ctx, last.Name, patch)
	}
	return &adapters.JoinRoomResult{Room: *last, Replayed: replayed}, nil
}

// History returns one bounded, chronologically ordered cursor page of a room's canonical log.
func (rm *RoomManager) History(ctx context.Context, q adapters.RoomHistoryQuery) (*adapters.RoomHistoryPage, error) {
	if strings.TrimSpace(q.Room) == "" {
		return nil, errors.New("bad_room_name", "room name is required")
	}
	if q.Limit < 0 {
		return nil, errors.New("bad_limit", "limit must be positive")
	}
	q.Limit = adapters.ClampRoomHistoryLimit(q.Limit)
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	for _, ad := range ads {
		if hc, ok := ad.(adapters.RoomHistoryCapable); ok && ad.Capabilities().Rooms {
			return hc.RoomHistory(ctx, q)
		}
	}
	return nil, errors.New("rooms_unsupported", "no room-history-capable adapters configured")
}

// ArchivedHistory returns one bounded, chronologically ordered cursor page of a closed room's
// archived messages via the authority without requiring storage credentials on the client.
func (rm *RoomManager) ArchivedHistory(ctx context.Context, q adapters.ArchivedRoomHistoryQuery) (*adapters.RoomHistoryPage, error) {
	if strings.TrimSpace(q.Room) == "" {
		return nil, errors.New("bad_room_name", "room name is required")
	}
	if q.Limit < 0 {
		return nil, errors.New("bad_limit", "limit must be positive")
	}
	q.Limit = adapters.ClampRoomHistoryLimit(q.Limit)
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	for _, ad := range ads {
		if ahc, ok := ad.(adapters.ArchivedRoomHistoryCapable); ok && ad.Capabilities().Rooms {
			return ahc.ArchivedRoomHistory(ctx, q)
		}
	}
	return nil, errors.New("archive_not_configured", "no archived-room-history-capable adapters configured")
}

// Leave leaves a room on all room-capable adapters.
func (rm *RoomManager) Leave(ctx context.Context, roomName string) (*adapters.Room, error) {
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	var last *adapters.Room
	for _, ad := range ads {
		if rc, ok := ad.(adapters.RoomCapable); ok && ad.Capabilities().Rooms {
			res, err := rc.Leave(ctx, roomName)
			if err != nil {
				return nil, err
			}
			last = res
		}
	}
	if last == nil {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	if last.Private && rm.router.State != nil {
		_ = rm.router.State.DeleteRoom(ctx, roomName)
	}
	return last, nil
}

// Archive archives a room if caller is owner or configured admin and all room adapters support Archive,
// then delivers a ROOM-ARCHIVED control notice to joined members on transition from open to archived.
func (rm *RoomManager) Archive(ctx context.Context, roomName string) (map[string]any, error) {
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	var capAds []adapters.RoomCapable
	for _, ad := range ads {
		if !ad.Capabilities().Archive {
			return nil, errors.New("archive_unsupported", fmt.Sprintf("adapter %s does not support archiving rooms", ad.Name()))
		}
		if rc, ok := ad.(adapters.RoomCapable); ok && ad.Capabilities().Rooms {
			capAds = append(capAds, rc)
		}
	}
	if len(capAds) == 0 {
		return nil, errors.New("rooms_unsupported", "no room-capable adapters configured")
	}
	prevState, roomSubject, _, _ := rm.lookupRoomMeta(ctx, roomName, ads)
	wasArchived := prevState == "archived"

	var archived *adapters.Room
	for _, rc := range capAds {
		r, err := rc.ArchiveRoom(ctx, roomName)
		if err != nil {
			return nil, err
		}
		archived = r
	}
	nowISO := rm.router.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	patch := map[string]any{
		"name":        roomName,
		"state":       "archived",
		"archived_at": nowISO,
		"archived_by": rm.router.Self,
	}
	if archived != nil {
		refs := archived.Refs
		if refs == nil {
			refs = []string{}
		}
		patch["purpose"] = archived.Purpose
		patch["subject"] = archived.Subject
		patch["private"] = archived.Private
		patch["owner"] = archived.Owner
		patch["created_at"] = archived.CreatedAt
		patch["refs"] = refs
		if archived.ArchivedAt != nil && *archived.ArchivedAt != "" {
			patch["archived_at"] = *archived.ArchivedAt
		}
	}
	merged, err := rm.router.State.MergeRoom(ctx, roomName, patch)
	if err != nil {
		return nil, err
	}
	if !wasArchived {
		rmCopy := roomName
		noticeThread := roomName
		if roomSubject != "" {
			noticeThread = roomSubject
		}
		_, _ = rm.router.Send(ctx, SendRequest{
			To:      roomName,
			Room:    &rmCopy,
			Thread:  noticeThread,
			Marker:  "ROOM-ARCHIVED",
			Subject: roomName,
			Body:    fmt.Sprintf("%s archived the room", rm.router.Self),
			Needs:   "none",
			System:  true,
		})
		rm.router.emit("room.archived", "router", map[string]any{
			"room":        roomName,
			"archived_by": rm.router.Self,
			"archived_at": nowISO,
		})
	}
	return merged, nil
}

// Update updates purpose, subject, or refs on room adapters and local room cache.
func (rm *RoomManager) Update(ctx context.Context, in adapters.UpdateRoomInput) (*adapters.Room, error) {
	if in.Refs != nil {
		cleanRefs, err := envelope.ValidateRefs(in.Refs)
		if err != nil {
			return nil, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
		}
		in.Refs = cleanRefs
	}
	scanFields := map[string]any{}
	if in.Purpose != nil {
		scanFields["purpose"] = *in.Purpose
	}
	if in.Subject != nil {
		scanFields["subject"] = *in.Subject
	}
	if in.Refs != nil {
		scanFields["refs"] = in.Refs
	}
	if len(scanFields) > 0 {
		if hits := secrets.ScanFields(scanFields); len(hits) > 0 {
			rm.router.emit("room.secret_blocked", "router", map[string]any{"rule": hits[0].Rule, "field": hits[0].Field, "action": "update"})
			return nil, errors.New("secret_detected", fmt.Sprintf("refused: the room %s looks like it contains a secret (%s). Nothing was updated.", hits[0].Field, hits[0].Rule))
		}
	}
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	var capAds []adapters.RoomCapable
	for _, ad := range ads {
		if rc, ok := ad.(adapters.RoomCapable); ok && ad.Capabilities().Rooms {
			capAds = append(capAds, rc)
		}
	}
	if len(capAds) == 0 {
		return nil, errors.New("rooms_unsupported", "no room-capable adapters configured")
	}
	var updated *adapters.Room
	for _, rc := range capAds {
		r, err := rc.UpdateRoom(ctx, in)
		if err != nil {
			return nil, err
		}
		updated = r
	}
	if updated != nil {
		refs := updated.Refs
		if refs == nil {
			refs = []string{}
		}
		patch := map[string]any{
			"name":       updated.Name,
			"purpose":    updated.Purpose,
			"subject":    updated.Subject,
			"private":    updated.Private,
			"owner":      updated.Owner,
			"state":      updated.State,
			"created_at": updated.CreatedAt,
			"refs":       refs,
		}
		_, _ = rm.router.State.MergeRoom(ctx, in.Name, patch)
	}
	return updated, nil
}

// RoomViewer describes a read-only human operator actively observing a room.
// Viewers are projected from signed operator directory leases and are never room delivery recipients.
type RoomViewer struct {
	Address    string `json:"address"`
	Alias      string `json:"alias"`
	Handle     string `json:"handle,omitempty"`
	Name       string `json:"name,omitempty"`
	Email      string `json:"email,omitempty"`
	Host       string `json:"host"`
	Presence   string `json:"presence"`
	LeaseUntil string `json:"lease_until,omitempty"`
}

func (rm *RoomManager) visibleRoomFromAdapters(ctx context.Context, roomName string) (*adapters.Room, map[string]any, bool, error) {
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	hasCap := false
	var first *adapters.Room
	adapterMeta := map[string]any{}
	for _, ad := range ads {
		rc, ok := ad.(adapters.RoomCapable)
		if !ok || !ad.Capabilities().Rooms {
			continue
		}
		hasCap = true
		r, err := rc.VisibleRoom(ctx, roomName)
		if err != nil {
			return nil, nil, true, err
		}
		if r != nil {
			if first == nil {
				cp := *r
				first = &cp
			}
			if r.Address != "" {
				adapterMeta[ad.Name()] = map[string]any{"address": r.Address}
			}
		}
	}
	return first, adapterMeta, hasCap, nil
}

func (rm *RoomManager) viewersUnchecked(ctx context.Context, roomName string) ([]RoomViewer, error) {
	out := []RoomViewer{}
	if rm.router == nil || rm.router.Identity == nil || strings.TrimSpace(roomName) == "" {
		return out, nil
	}
	sessions, err := rm.router.Identity.VisibleSessions(ctx)
	if err != nil {
		return out, err
	}
	for _, s := range sessions {
		if !s.LeaseActive || s.ActorKind != identity.ActorKindOperator {
			continue
		}
		if s.ViewingRoom != roomName {
			continue
		}
		v := RoomViewer{
			Address:    s.Address,
			Alias:      s.Alias,
			Host:       s.Host,
			Presence:   s.Presence,
			LeaseUntil: s.LeaseUntil,
		}
		if v.Presence == "" {
			v.Presence = identity.PresenceViewing
		}
		if s.Operator != nil {
			v.Handle = s.Operator.Handle
			v.Name = s.Operator.Name
			v.Email = s.Operator.Email
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

// Viewers returns active read-only human operator sessions currently viewing roomName.
// Viewers are never added to room membership or message fan-out recipients.
// Enforces room visibility ACLs when room-capable adapters are configured.
func (rm *RoomManager) Viewers(ctx context.Context, roomName string) ([]RoomViewer, error) {
	if strings.TrimSpace(roomName) == "" {
		return []RoomViewer{}, nil
	}
	if rm.router != nil {
		vis, _, hasCap, err := rm.visibleRoomFromAdapters(ctx, roomName)
		if err != nil {
			return nil, err
		}
		if hasCap && vis == nil {
			return nil, errors.New("no_room", "no room "+roomName)
		}
	}
	return rm.viewersUnchecked(ctx, roomName)
}

// Members returns room members aggregated across room adapters.
func (rm *RoomManager) Members(ctx context.Context, roomName string) ([]adapters.RoomMember, error) {
	c := rm.cfg()
	for _, ad := range rm.roomAdapters(c) {
		if rc, ok := ad.(adapters.RoomCapable); ok && ad.Capabilities().Rooms {
			return rc.Members(ctx, roomName)
		}
	}
	return nil, errors.New("no_room", "no room "+roomName)
}

func roomMapFromAdapter(r *adapters.Room, adapterMeta map[string]any, cached map[string]any) map[string]any {
	refs := r.Refs
	if refs == nil {
		refs = []string{}
	}
	out := map[string]any{
		"name":       r.Name,
		"purpose":    r.Purpose,
		"subject":    r.Subject,
		"private":    r.Private,
		"owner":      r.Owner,
		"state":      r.State,
		"created_at": r.CreatedAt,
		"refs":       refs,
	}
	if r.ArchivedAt != nil && *r.ArchivedAt != "" {
		out["archived_at"] = *r.ArchivedAt
	} else if cached != nil {
		if aa, ok := cached["archived_at"]; ok && r.State == "archived" {
			out["archived_at"] = aa
		}
	}
	if cached != nil && r.State == "archived" {
		if ab, ok := cached["archived_by"]; ok {
			out["archived_by"] = ab
		}
	}
	if len(adapterMeta) > 0 {
		out["adapters"] = adapterMeta
	} else if cached != nil {
		if am, ok := cached["adapters"]; ok {
			out["adapters"] = am
		}
	}
	return out
}

// ShowRoom returns visible room details if caller has access, enriched with live read-only operator viewers.
func (rm *RoomManager) ShowRoom(ctx context.Context, roomName string) (map[string]any, error) {
	var out map[string]any
	vis, adapterMeta, hasCap, err := rm.visibleRoomFromAdapters(ctx, roomName)
	if err != nil {
		return nil, err
	}
	if hasCap {
		if vis == nil {
			return nil, errors.New("no_room", "no room "+roomName)
		}
		var cached map[string]any
		if rm.router.State != nil {
			cached, _ = rm.router.State.GetRoom(ctx, roomName)
		}
		out = roomMapFromAdapter(vis, adapterMeta, cached)
	} else if rm.router.State != nil {
		if cached, _ := rm.router.State.GetRoom(ctx, roomName); cached != nil {
			out = make(map[string]any, len(cached)+1)
			for k, v := range cached {
				out[k] = v
			}
		}
	}
	if out == nil {
		return nil, errors.New("no_room", "no room "+roomName)
	}
	viewers, _ := rm.viewersUnchecked(ctx, roomName)
	if viewers == nil {
		viewers = []RoomViewer{}
	}
	out["viewers"] = viewers
	return out, nil
}

// ListRoomsOptions filters listed rooms by state or idle threshold.
type ListRoomsOptions struct {
	State string
	Idle  bool
}

// ListRooms lists rooms visible to this caller, computing `idle` relative to `rooms.max_idle_hours`.
func (rm *RoomManager) ListRooms(ctx context.Context, opts ListRoomsOptions) ([]map[string]any, error) {
	c := rm.cfg()
	ads := rm.roomAdapters(c)
	var rows []map[string]any
	hasCap := false
	seen := map[string]map[string]any{}
	adapterMetas := map[string]map[string]any{}
	for _, ad := range ads {
		rc, ok := ad.(adapters.RoomCapable)
		if !ok || !ad.Capabilities().Rooms {
			continue
		}
		hasCap = true
		var list []adapters.Room
		var err error
		if opts.State != "" {
			list, err = rc.ListRooms(ctx, opts.State)
		} else {
			list, err = rc.ListRooms(ctx)
		}
		if err != nil {
			return nil, err
		}
		for _, r := range list {
			if adapterMetas[r.Name] == nil {
				adapterMetas[r.Name] = map[string]any{}
			}
			if r.Address != "" {
				adapterMetas[r.Name][ad.Name()] = map[string]any{"address": r.Address}
			}
			if _, exists := seen[r.Name]; !exists {
				rCopy := r
				var cached map[string]any
				if rm.router.State != nil {
					cached, _ = rm.router.State.GetRoom(ctx, r.Name)
				}
				seen[r.Name] = roomMapFromAdapter(&rCopy, adapterMetas[r.Name], cached)
			} else if len(adapterMetas[r.Name]) > 0 {
				seen[r.Name]["adapters"] = adapterMetas[r.Name]
			}
		}
	}
	if hasCap {
		rows = make([]map[string]any, 0, len(seen))
		for _, m := range seen {
			rows = append(rows, m)
		}
	} else if rm.router.State != nil {
		var err error
		rows, err = rm.router.State.ListRooms(ctx, opts.State)
		if err != nil {
			return nil, err
		}
	}
	now := rm.router.Now()
	var out []map[string]any
	for _, r := range rows {
		name, _ := r["name"].(string)
		idle := false
		if c.MaxIdleHours > 0 {
			lastTS := ""
			if rm.router.State != nil {
				lastTS, _ = rm.router.State.LastActivity(ctx, name)
			}
			if lastTS == "" {
				lastTS, _ = r["created_at"].(string)
			}
			if t, err := time.Parse(time.RFC3339Nano, lastTS); err == nil {
				if now.Sub(t).Hours() >= c.MaxIdleHours {
					idle = true
				}
			}
		}
		if opts.Idle && !idle {
			continue
		}
		r["idle"] = idle
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]["name"]) < fmt.Sprint(out[j]["name"]) })
	if out == nil {
		out = []map[string]any{}
	}
	return out, nil
}

func slugRoom(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-")
	}
	if out == "" {
		return "room"
	}
	return out
}

func strSlice(v any) []string {
	switch tv := v.(type) {
	case []string:
		return slices.Clone(tv)
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func numInt(v any) (int, bool) {
	switch tv := v.(type) {
	case json.Number:
		// Trusted config files preserve numbers, including quiet-hour weekdays.
		n, err := strconv.Atoi(tv.String())
		return n, err == nil
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	default:
		return 0, false
	}
}

func numFloat(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	default:
		return 0, false
	}
}

// Suppress unused import warning when state is referenced by caller methods.
var _ = state.RoomKeyRe
