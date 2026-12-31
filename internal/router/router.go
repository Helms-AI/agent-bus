package router

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/interceptors"
	"github.com/Helms-AI/agent-bus/internal/markers"
	"github.com/Helms-AI/agent-bus/internal/plainenglish"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/spi"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// SendRequest specifies an outbound message to validate, stamp, sign, deliver, and optionally record.
type SendRequest struct {
	From                 string
	To                   string
	Direct               bool // The original envelope already selected a private mailbox.
	Room                 *string
	Thread               string
	Marker               string
	Subject              string
	Body                 string
	Refs                 []string
	Mentions, Responders []string
	MentionAddresses     []string // typed mentions: exact mailbox addresses only
	ReplyTo              *string
	Needs                string
	TTL                  *float64
	ProtocolFields       map[string]any
	SubmissionID         string
	Record               *bool
	System               bool
	Enroll               bool
	EnrollAuto           bool
	MachineFields        *envelope.MachineLineFields
}

// SendResult captures the committed envelope, per-route receipts, failed routes, quiet notices, and optional record status.
type SendResult struct {
	Envelope *envelope.Envelope      `json:"envelope"`
	Receipts []*adapters.SendReceipt `json:"receipts"`
	Failed   []RouteFailure          `json:"failed,omitempty"`
	Recorded map[string]any          `json:"recorded,omitempty"`
	Notices  []string                `json:"notices,omitempty"`
}

// RouteFailure captures a single route delivery failure inside a multi-route send.
type RouteFailure struct {
	Adapter string `json:"adapter"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// ReceiveFilter selects inbox/room/thread messages and triage behavior.
type ReceiveFilter struct {
	After          map[string]string // Per-route read-only checkpoint, independent of handled floors.
	WatchLimit     int               // Bound a single subscribed room page before admission.
	ExactID        string            // Read-only parent lookup. The selected row still passes admission.
	Thread         string
	Room           *string
	Markers        []string
	Needs          []string
	InfoOnly       bool
	MentionedOnly  bool
	IncludeHandled bool
	Chronological  bool
	Latest         bool // Read-only tail in transport order, after admission and filtering.
	Limit          int
	DryRun         bool
}

// RejectedItem exposes filtered/rejected inbox metadata without exposing blocked payloads.
type RejectedItem struct {
	ID      string `json:"id"`
	Cursor  string `json:"cursor"`
	Adapter string `json:"adapter"`
	Reason  string `json:"reason"`
}

// ReceiveResult is returned by Router.Receive / NextAnnouncements.
type ReceiveResult struct {
	Messages []InboxItem    `json:"messages"`
	Rejected []RejectedItem `json:"rejected"`
	Errors   []RouteFailure `json:"errors,omitempty"`
	// WatchAfter holds ephemeral JetStream positions for the same dry-run
	// filter. They never change mailbox floors or a harness's inbox cursor.
	WatchAfter    map[string]string `json:"-"`
	WatchOverflow bool              `json:"-"`
}

// Options wires the Router Facade and its collaborators.
type Options struct {
	RawConfig map[string]any
	Adapters  map[string]adapters.Adapter
	Routes    []string
	Self      string
	State     state.Store
	Sink      state.RecordSinkSPI
	Identity  *identity.Session
	Protocol  *protocol.Runtime
	Events    *events.BusEventBus
	Version   string
	Env       map[string]string
	Now       func() time.Time
}

// Router is the GoF Facade coordinating delivery, inbound triage, rooms, notifications, and security pipelines.
type Router struct {
	RawConfig        map[string]any
	Adapters         map[string]adapters.Adapter
	Routes           []string
	Self             string
	State            state.Store
	Sink             state.RecordSinkSPI
	Identity         *identity.Session
	Protocol         *protocol.Runtime
	Events           *events.BusEventBus
	Version          string
	Env              map[string]string
	Now              func() time.Time
	Rooms            *RoomManager
	Notifications    *NotificationCoordinator
	OutboundPipeline *interceptors.Pipeline
	InboundPipeline  *interceptors.Pipeline
}

// New constructs a configured Router facade and initializes its collaborator coordinators.
func New(opts Options) *Router {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	evBus := opts.Events
	if evBus == nil {
		evBus = events.NewBus()
	}
	routes := slices.Clone(opts.Routes)
	if len(routes) == 0 && len(opts.Adapters) > 0 {
		for k := range opts.Adapters {
			routes = append(routes, k)
		}
	}
	r := &Router{
		RawConfig: opts.RawConfig,
		Adapters:  opts.Adapters,
		Routes:    routes,
		Self:      opts.Self,
		State:     opts.State,
		Sink:      opts.Sink,
		Identity:  opts.Identity,
		Protocol:  opts.Protocol,
		Events:    evBus,
		Version:   opts.Version,
		Env:       opts.Env,
		Now:       nowFn,
	}
	if r.RawConfig == nil {
		r.RawConfig = map[string]any{}
	}
	r.Rooms = &RoomManager{router: r}
	r.Notifications = &NotificationCoordinator{router: r}
	r.OutboundPipeline = r.buildOutboundPipeline()
	r.InboundPipeline = r.buildInboundPipeline()
	return r
}

func (r *Router) emit(eventType, source string, data map[string]any) {
	if r.Events == nil {
		return
	}
	var actor *string
	if r.Self != "" {
		a := r.Self
		actor = &a
	}
	_, _ = r.Events.Emit(events.CreateInput{
		Type:   eventType,
		Source: source,
		Actor:  actor,
		TS:     r.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Data:   data,
	})
}

func (r *Router) resolveTarget(target string) string {
	reg, _ := r.RawConfig["registry"].(map[string]any)
	if reg != nil {
		if roles, _ := reg["roles"].(map[string]any); roles != nil {
			if mapped, ok := roles[target].(string); ok && mapped != "" {
				return mapped
			}
		}
	}
	return target
}

func (r *Router) principalOf(agent string) string {
	if agent == "" {
		return ""
	}
	if r.Identity != nil {
		if owner := r.Identity.OwnerOf(agent); owner != "" {
			return owner
		}
		if agent == r.Self && r.Identity.Address != "" && r.Identity.Address != agent {
			if owner := r.Identity.OwnerOf(r.Identity.Address); owner != "" {
				return owner
			}
		}
	}
	return agent
}

func (r *Router) addressedToMe(env *envelope.Envelope) bool {
	if env == nil {
		return false
	}
	if env.IsBroadcast() {
		return true
	}
	if env.To == r.Self {
		return true
	}
	// A private message with room context was addressed to a canonical
	// mailbox at send time. Never expand its address via a local role.
	if env.Room != nil {
		return false
	}
	resolved := r.resolveTarget(env.To)
	if resolved != env.To {
		if resolved == r.Self {
			return true
		}
		if p := r.principalOf(r.Self); p != "" && p != r.Self && resolved == p {
			return true
		}
	}
	if r.Identity != nil && r.Identity.Mailbox != "" {
		if found, err := r.Identity.Lookup(env.To); err == nil && found != nil && found.Mailbox == r.Identity.Mailbox {
			return true
		}
	}
	return false
}

func (r *Router) matchesAgentOrRoleList(agent string, list []string) bool {
	if agent == "" || len(list) == 0 {
		return false
	}
	principal := r.principalOf(agent)
	for _, entry := range list {
		if entry == "*" || entry == agent || r.resolveTarget(entry) == agent {
			return true
		}
		if principal != "" && principal != agent && (entry == principal || r.resolveTarget(entry) == principal) {
			return true
		}
	}
	return false
}

// IsApprover reports whether Self is authorized in `registry.approvers`.
func (r *Router) IsApprover() bool {
	return r.IsApproverFor(r.Self)
}

// IsApproverFor reports whether agent is listed in `registry.approvers`.
func (r *Router) IsApproverFor(agent string) bool {
	reg, _ := r.RawConfig["registry"].(map[string]any)
	if reg == nil {
		return false
	}
	return r.matchesAgentOrRoleList(agent, strSlice(reg["approvers"]))
}

func (r *Router) maySend(agent, marker string) bool {
	reg, _ := r.RawConfig["registry"].(map[string]any)
	if reg == nil {
		return true
	}
	agents, _ := reg["agents"].(map[string]any)
	if len(agents) == 0 {
		return true
	}
	entry, ok := agents[agent].(map[string]any)
	if !ok {
		if principal := r.principalOf(agent); principal != "" && principal != agent {
			entry, ok = agents[principal].(map[string]any)
		}
	}
	if !ok {
		return false
	}
	ms := entry["may_send"]
	if ms == "*" {
		return true
	}
	if arr := strSlice(ms); len(arr) > 0 {
		return slices.Contains(arr, "*") || slices.Contains(arr, marker)
	}
	return ms == nil
}

func (r *Router) hoursFor(agent string) *HoursSpec {
	reg, _ := r.RawConfig["registry"].(map[string]any)
	if reg == nil {
		return nil
	}
	agents, _ := reg["agents"].(map[string]any)
	entry, _ := agents[agent].(map[string]any)
	if entry == nil {
		if principal := r.principalOf(agent); principal != "" && principal != agent {
			entry, _ = agents[principal].(map[string]any)
		}
	}
	if entry == nil {
		return nil
	}
	hm, _ := entry["hours"].(map[string]any)
	if hm == nil {
		return nil
	}
	spec := &HoursSpec{}
	spec.TZ, _ = hm["tz"].(string)
	spec.Start, _ = hm["start"].(string)
	spec.End, _ = hm["end"].(string)
	if daysRaw, ok := hm["days"].([]any); ok {
		for _, d := range daysRaw {
			if n, ok := numInt(d); ok {
				spec.Days = append(spec.Days, n)
			}
		}
	} else if daysInt, ok := hm["days"].([]int); ok {
		spec.Days = slices.Clone(daysInt)
	}
	return spec
}

func (r *Router) plainLanguagePolicy() plainenglish.Policy {
	if r == nil || r.RawConfig == nil {
		return plainenglish.DefaultPolicy()
	}
	m, _ := r.RawConfig["plain_language"].(map[string]any)
	return plainenglish.PolicyFromMap(m)
}

func (r *Router) isOperatorSender() bool {
	return r != nil && r.Identity != nil && r.Identity.ActorKind == identity.ActorKindOperator
}

func (r *Router) buildOutboundPipeline() *interceptors.Pipeline {
	return interceptors.NewPipeline("router-outbound", interceptors.RouterOutboundSlots, map[string]interceptors.Handler{
		"core_validate": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			env := st["envelope"].(*envelope.Envelope)
			allowed := strSlice(r.RawConfig["markers"])
			var opts []envelope.Option
			if len(allowed) > 0 {
				opts = append(opts, envelope.WithAllowedMarkers(allowed))
			}
			if lim, _ := r.RawConfig["limits"].(map[string]any); lim != nil {
				if mb, ok := numInt(lim["max_body_bytes"]); ok && mb > 0 {
					opts = append(opts, envelope.WithMaxBody(mb))
				}
			}
			if err := envelope.Validate(env, opts...); err != nil {
				return nil, err
			}
			return next()
		},
		"core_secret_scan": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			env := st["envelope"].(*envelope.Envelope)
			dlpConsumer := spi.NewPolicyGuardConsumer(spi.NewContainer(spi.ContainerOptions{Env: r.Env, Caller: "agent-bus/router"}))
			if err := dlpConsumer.AdmitMessage(ctx, spi.MessageFields{Subject: env.Subject, Body: env.Body, Refs: env.Refs}); err != nil {
				event := "message.secret_blocked"
				if errors.HasCode(err, "dlp_unavailable") {
					event = "message.scan_unavailable"
				}
				rule := ""
				if be, ok := errors.AsBusError(err); ok {
					if detail, ok := be.Details.(spi.AdmissionFailure); ok {
						rule = detail.Rule
					}
				}
				r.emit(event, "router", map[string]any{"rule": rule, "id": env.ID})
				return nil, err
			}
			req, _ := st["req"].(SendRequest)
			if plainenglish.ShouldEnforce(env.Marker, req.System, req.Enroll, r.isOperatorSender()) {
				pol := r.plainLanguagePolicy()
				if plRes := plainenglish.CheckWithSPI(ctx, r.Env, env.Subject, env.Body, pol); !plRes.OK {
					switch pol.Mode {
					case plainenglish.ModeEnforce:
						r.emit("message.plain_language_blocked", "router", map[string]any{
							"standard":   plRes.Standard,
							"id":         env.ID,
							"violations": len(plRes.Violations),
						})
						return nil, errors.New("plain_language_violation", plRes.FormatError())
					case plainenglish.ModeWarn:
						r.emit("message.plain_language_warning", "router", map[string]any{
							"standard":   plRes.Standard,
							"id":         env.ID,
							"violations": len(plRes.Violations),
						})
						st["plain_language_warning"] = plRes.FormatError()
					}
				}
			}
			return next()
		},
		"core_protocol": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			if r.Protocol != nil {
				env := st["envelope"].(*envelope.Envelope)
				prepared, err := r.Protocol.Prepare(ctx, env)
				if err != nil {
					return nil, err
				}
				st["envelope"] = prepared
			}
			return next()
		},
	})
}

func (r *Router) buildInboundPipeline() *interceptors.Pipeline {
	return interceptors.NewPipeline("router-inbound", interceptors.RouterInboundSlots, map[string]interceptors.Handler{
		"core_validate": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			msg := st["message"].(InboxItem)
			if msg.Envelope == nil || envelope.Validate(msg.Envelope) != nil {
				return map[string]any{"rejected": true, "reason": "invalid_envelope"}, nil
			}
			if hits := secrets.ScanFields(map[string]any{"subject": msg.Envelope.Subject, "body": msg.Envelope.Body, "refs": msg.Envelope.Refs}); len(hits) > 0 {
				return map[string]any{"rejected": true, "reason": "secret_detected"}, nil
			}
			if !r.addressedToMe(msg.Envelope) {
				return map[string]any{"rejected": true, "reason": "not_for_me"}, nil
			}
			principal, _ := st["principal"].(string)
			if grant, scoped := r.signedRoomGrant(msg.Envelope.From, principal); scoped {
				if !grant.allows(msg.Envelope) {
					return map[string]any{"rejected": true, "reason": "not_allowed"}, nil
				}
				st["chatGrant"] = grant
				return next()
			}
			intake := (msg.Envelope.Marker == "ENROLL-REQUEST" && r.IsApprover())
			if !intake && msg.Envelope.Marker == "ENROLL-GRANT" && r.State != nil {
				if pend, err := r.State.HasEnrollPending(ctx, r.Self); err == nil && pend {
					intake = true
				}
			}
			if !intake && !markers.Contains(markers.ControlMarkers, msg.Envelope.Marker) && !markers.Contains(markers.EnrollMarkers, msg.Envelope.Marker) {
				if !r.maySend(msg.Envelope.From, msg.Envelope.Marker) {
					return map[string]any{"rejected": true, "reason": "not_allowed"}, nil
				}
			} else if !intake && msg.Envelope.Marker == "ENROLL-GRANT" && !r.IsApproverFor(msg.Envelope.From) {
				return map[string]any{"rejected": true, "reason": "not_approver"}, nil
			}
			return next()
		},
		"core_auth": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			msg := st["message"].(InboxItem)
			a, err := envelope.ParseAttention(msg.Envelope)
			if err != nil {
				return map[string]any{"rejected": true, "reason": "bad_metadata"}, nil
			}
			if len(a.Mentions) > 0 && msg.Envelope.SessionAuth == nil {
				return map[string]any{"rejected": true, "reason": "bad_signature"}, nil
			}
			if len(a.Mentions) > 0 && r.Identity == nil {
				// A reader without a session cannot verify signed attention.
				// Keep the post unread for the authenticated mailbox owner.
				return map[string]any{"rejected": true, "reason": "verification_unavailable"}, nil
			}
			if grant, scoped := st["chatGrant"].(signedRoomGrant); scoped {
				room, _ := st["room"].(*inboxRoom)
				if reason := r.verifyRoomChat(ctx, msg, grant, room); reason != "" {
					return map[string]any{"rejected": true, "reason": reason}, nil
				}
			} else if r.Identity != nil && msg.Envelope.SessionAuth != nil {
				if !r.Identity.VerifyEnvelope(msg.Envelope) {
					return map[string]any{"rejected": true, "reason": "bad_signature"}, nil
				}
			}
			return next()
		},
		"core_protocol": func(ctx context.Context, st map[string]any, next interceptors.Next) (map[string]any, error) {
			msg := st["message"].(InboxItem)
			if r.Protocol != nil {
				if _, err := r.Protocol.Accept(ctx, msg.Envelope); err != nil {
					code := "protocol_rule"
					if be, ok := errors.AsBusError(err); ok {
						code = be.Code
					}
					return map[string]any{"rejected": true, "reason": code}, nil
				}
			}
			return next()
		},
	})
}

// Send validates, prepares, signs, fan-outs to all configured routes with WAL outbox recovery,
// and optionally enqueues to RecordSink.
func (r *Router) Send(ctx context.Context, req SendRequest) (*SendResult, error) {
	sender := req.From
	if sender == "" {
		sender = r.Self
	}
	if sender != r.Self {
		return nil, errors.New("identity", fmt.Sprintf("router is bound to %s, not %s", r.Self, sender))
	}
	to := req.To
	if !req.Direct {
		to = r.resolveTarget(req.To)
	}
	if !req.Enroll && !(req.System && markers.Contains(markers.ControlMarkers, req.Marker)) && !r.maySend(sender, req.Marker) {
		return nil, errors.New("not_allowed", fmt.Sprintf("%s may not send %s", sender, req.Marker))
	}
	if req.Enroll && !req.EnrollAuto && req.Marker == "ENROLL-GRANT" && !r.IsApproverFor(sender) {
		return nil, errors.New("not_approver", fmt.Sprintf("%s is not an approver", sender))
	}

	subject := req.Subject
	body := req.Body
	if req.MachineFields != nil {
		var err error
		body, err = envelope.WithMachineLine(body, sender, req.Marker, req.MachineFields)
		if err != nil {
			return nil, err
		}
	}
	if plainenglish.ShouldEnforce(req.Marker, req.System, req.Enroll, r.isOperatorSender()) && r.plainLanguagePolicy().Mode != plainenglish.ModeOff {
		subject = plainenglish.FormatSubject(subject)
		body = plainenglish.FormatBody(body)
	}

	var roomPtr *string
	if req.Room != nil && *req.Room != "" {
		rm := *req.Room
		roomPtr = &rm
	} else if !req.Direct && envelope.RoomRe.MatchString(to) && r.Adapters != nil {
		// Check if recipient matches an active room name
		if rm, _ := r.State.GetRoom(ctx, to); rm != nil {
			roomPtr = &to
		}
	}
	privateContext := roomPtr != nil && to != *roomPtr
	if !req.Direct && r.Identity != nil && (roomPtr == nil || privateContext) {
		target, lErr := r.Identity.Lookup(to)
		if lErr != nil {
			return nil, lErr
		}
		if target != nil {
			if target.Legacy && target.Principal != "" {
				to = target.Principal
			} else if target.Mailbox != "" {
				to = target.Mailbox
			}
		}
	}

	// A direct recipient sharing a name with the context room cannot be
	// represented on the wire without changing the audience. Fail closed.
	if roomPtr != nil && to == *roomPtr && (req.Direct || privateContext) {
		return nil, errors.New("ambiguous_address", "private recipient matches the context room")
	}

	var env *envelope.Envelope
	var err error
	var verPtr *string
	if r.Version != "" {
		vp := r.Version
		verPtr = &vp
	}
	var protoRef *envelope.ProtocolRef
	if r.Protocol != nil && req.ProtocolFields != nil {
		pr, pErr := r.Protocol.PrecheckRef(ctx)
		if pErr != nil {
			return nil, pErr
		}
		protoRef = pr
	}
	env, err = envelope.CreateEnvelope(envelope.CreateInput{
		From:           sender,
		To:             to,
		Room:           roomPtr,
		Thread:         req.Thread,
		Marker:         req.Marker,
		Subject:        subject,
		Body:           body,
		Refs:           req.Refs,
		ReplyTo:        req.ReplyTo,
		Needs:          req.Needs,
		TS:             r.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		TTL:            req.TTL,
		V:              verPtr,
		Protocol:       protoRef,
		ProtocolFields: req.ProtocolFields,
	})
	if err != nil {
		return nil, err
	}

	// Determine target fan-out recipients for room broadcasts
	recipients := []string{to}
	if env.Room != nil {
		members, mErr := r.Rooms.Members(ctx, *env.Room)
		if mErr != nil {
			return nil, mErr
		}
		if !req.System {
			isMem := false
			for _, m := range members {
				if m.Address == sender && m.Status == "member" {
					isMem = true
					break
				}
			}
			if !isMem {
				return nil, errors.New("not_member", fmt.Sprintf("%s is not a member of %s", sender, *env.Room))
			}
		}
		if to == *env.Room {
			recipients = []string{}
			for _, m := range members {
				if m.Status == "member" && m.Address != sender {
					recipients = append(recipients, m.Address)
				}
			}
		}
	}

	var original *envelope.Envelope
	var signature string
	if req.SubmissionID != "" && r.State != nil {
		stored, err := r.State.Outbox(r.Self).Get(ctx, req.SubmissionID)
		if err != nil {
			return nil, err
		}
		original = decodeStoredOutboxEnvelope(stored)
		if original != nil && (!sameValue(env.Room, original.Room) || !sameValue(env.ReplyTo, original.ReplyTo)) {
			return nil, errors.New("submission_conflict", "room or reply target changed")
		}
		signature, _ = stored["signature"].(string)
	}
	if err := r.prepareAttention(ctx, req, env, recipients, original); err != nil {
		return nil, err
	}

	pipeState := map[string]any{"envelope": env, "req": req}
	pipeOut, err := r.OutboundPipeline.Execute(ctx, pipeState, func(ctx context.Context, st map[string]any) (map[string]any, error) {
		return map[string]any{"ok": true, "envelope": st["envelope"]}, nil
	})
	if err != nil {
		return nil, err
	}
	if vetoed, _ := pipeOut["veto"].(bool); vetoed {
		reason, _ := pipeOut["reason"].(string)
		return nil, errors.New("policy_denied", fmt.Sprintf("send vetoed: %s", reason))
	}
	if upEnv, ok := pipeOut["envelope"].(*envelope.Envelope); ok && upEnv != nil {
		env = upEnv
	}

	if r.Identity != nil {
		signed, sErr := r.Identity.SignEnvelope(env)
		if sErr != nil {
			return nil, sErr
		}
		env = signed
	}

	routeNames := r.effectiveRoutes()
	for _, rn := range routeNames {
		if paused, err := r.State.IsPaused(ctx, rn); err != nil {
			return nil, err
		} else if paused {
			return nil, errors.New("paused", fmt.Sprintf("route %s is paused", rn))
		}
	}

	subKey := req.SubmissionID
	if subKey == "" {
		subKey = env.ID
	}
	inputDigest := newIntent(req, env).forRecord(original, signature)

	var receipts []*adapters.SendReceipt
	var failures []RouteFailure
	freshRoutes := map[string]*adapters.SendReceipt{}
	envMap := map[string]any{
		"id":         env.ID,
		"from":       env.From,
		"to":         env.To,
		"marker":     env.Marker,
		"recipients": slices.Clone(recipients),
		"envelope":   env,
	}
	pureReplay := false

	if r.State != nil {
		ob := r.State.Outbox(r.Self)
		rec, obErr := ob.Submit(ctx, subKey, inputDigest, envMap, routeNames, func(route string, stored map[string]any) (map[string]any, error) {
			ad := r.Adapters[route]
			if ad == nil {
				return nil, errors.New("bad_config", "missing adapter "+route)
			}
			// On idempotent retry after restart, reuse original committed envelope if present
			sendEnv := env
			if pe := decodeStoredOutboxEnvelope(stored); pe != nil {
				sendEnv = pe
				if payload, ok := stored["envelope"].(map[string]any); ok {
					if saved := strSlice(payload["recipients"]); saved != nil {
						recipients = saved
					}
				}
			}
			rcp, sErr := ad.Send(ctx, sendEnv, adapters.SendOptions{Recipients: recipients, System: req.System})
			if sErr != nil {
				code := errors.Classify(sErr).Code
				if be, ok := errors.AsBusError(sErr); ok {
					code = be.Code
				}
				failures = append(failures, RouteFailure{Adapter: route, Code: code, Error: sErr.Error()})
				return nil, sErr
			}
			freshRoutes[route] = rcp
			return map[string]any{
				"ok":         true,
				"id":         rcp.ID,
				"ref":        rcp.Ref,
				"recipients": slices.Clone(recipients),
				"delivered":  slices.Clone(rcp.Delivered),
			}, nil
		})
		if obErr != nil {
			if errors.HasCode(obErr, "submission_conflict") {
				return nil, obErr
			}
			if len(freshRoutes) == 0 && len(failures) == 1 && errors.HasCode(obErr, "network") {
				// Still record authorized ticket locally for outage retry!
				_ = r.maybeRecord(ctx, env, req.Record)
				return nil, obErr
			}
			if len(failures) == 0 {
				return nil, obErr
			}
		}
		if rec != nil {
			if pe := decodeStoredOutboxEnvelope(rec); pe != nil {
				env = pe
			}
			for _, rn := range routeNames {
				if rcp, ok := freshRoutes[rn]; ok {
					receipts = append(receipts, rcp)
				} else if dup := decodeStoredOutboxReceipt(rn, rec); dup != nil {
					receipts = append(receipts, dup)
				}
			}
			if obErr == nil && len(freshRoutes) == 0 && len(failures) == 0 && len(receipts) > 0 {
				pureReplay = true
			}
		}
	} else {
		for _, rn := range routeNames {
			ad := r.Adapters[rn]
			if ad == nil {
				continue
			}
			rcp, sErr := ad.Send(ctx, env, adapters.SendOptions{Recipients: recipients, System: req.System})
			if sErr != nil {
				failures = append(failures, RouteFailure{Adapter: rn, Code: errors.Classify(sErr).Code, Error: sErr.Error()})
				continue
			}
			receipts = append(receipts, rcp)
		}
	}

	var recorded map[string]any
	var notices []string
	if warn, ok := pipeState["plain_language_warning"].(string); ok && warn != "" {
		notices = append(notices, warn)
	}
	if !pureReplay {
		recorded = r.maybeRecord(ctx, env, req.Record)
		if r.State != nil && env.Room != nil {
			_ = r.State.TouchRoom(ctx, *env.Room, r.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		if len(receipts) > 0 && r.Notifications != nil {
			seenNotice := map[string]struct{}{}
			for _, recip := range recipients {
				if recip == "" || recip == r.Self {
					continue
				}
				if _, dup := seenNotice[recip]; dup {
					continue
				}
				seenNotice[recip] = struct{}{}
				if note := r.Notifications.QuietNotice(ctx, recip, env); note != "" {
					notices = append(notices, note)
				}
			}
		}
		r.emit("message.sent", "router", map[string]any{"id": env.ID, "to": env.To, "marker": env.Marker})
	}

	return &SendResult{
		Envelope: env,
		Receipts: receipts,
		Failed:   failures,
		Recorded: recorded,
		Notices:  notices,
	}, nil
}

func decodeStoredOutboxReceipt(route string, rec map[string]any) *adapters.SendReceipt {
	if rec == nil {
		return nil
	}
	dests, _ := rec["destinations"].(map[string]any)
	if dests == nil {
		return nil
	}
	d, _ := dests[route].(map[string]any)
	if d == nil {
		return nil
	}
	if okVal, _ := d["ok"].(bool); !okVal {
		return nil
	}
	delivered := strSlice(d["delivered"])
	if delivered == nil {
		delivered = []string{}
	}
	id, _ := d["id"].(string)
	ref, _ := d["ref"].(string)
	return &adapters.SendReceipt{
		Adapter:   route,
		ID:        id,
		Ref:       ref,
		Duplicate: true,
		Delivered: delivered,
	}
}

func decodeStoredOutboxEnvelope(stored map[string]any) *envelope.Envelope {
	if stored == nil {
		return nil
	}
	raw := stored["envelope"]
	if raw == nil {
		return nil
	}
	if pe, ok := raw.(*envelope.Envelope); ok {
		return pe
	}
	if envObj, ok := raw.(map[string]any); ok {
		if inner, has := envObj["envelope"]; has && inner != nil {
			if pe, ok := inner.(*envelope.Envelope); ok {
				return pe
			}
			if b, err := json.Marshal(inner); err == nil {
				var e envelope.Envelope
				if json.Unmarshal(b, &e) == nil && e.ID != "" {
					return &e
				}
			}
		}
		if b, err := json.Marshal(envObj); err == nil {
			var e envelope.Envelope
			if json.Unmarshal(b, &e) == nil && e.ID != "" {
				return &e
			}
		}
	}
	return nil
}

// RetrySubmission retries only failed/outstanding routes on a prior WAL outbox entry.
func (r *Router) RetrySubmission(ctx context.Context, subKey string) (*SendResult, error) {
	ob := r.State.Outbox(r.Self)
	stored, err := ob.Get(ctx, subKey)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, errors.New("not_found", fmt.Sprintf("submission %s not found", subKey))
	}
	envObj, _ := stored["envelope"].(map[string]any)
	env := decodeStoredOutboxEnvelope(stored)
	if env == nil {
		return nil, errors.New("not_found", "stored envelope unavailable for retry")
	}
	routes := strSlice(stored["routes"])
	if len(routes) == 0 {
		routes = r.effectiveRoutes()
	}
	recipients := strSlice(envObj["recipients"])
	if recipients == nil {
		recipients = []string{env.To}
	}

	var receipts []*adapters.SendReceipt
	var failures []RouteFailure
	freshRoutes := map[string]*adapters.SendReceipt{}
	intent, err := storedIntent(stored, env)
	if err != nil {
		return nil, err
	}
	rec, obErr := ob.Submit(ctx, subKey, intent, envObj, routes, func(route string, _ map[string]any) (map[string]any, error) {
		if paused, err := r.State.IsPaused(ctx, route); err != nil {
			return nil, err
		} else if paused {
			return nil, errors.New("paused", "route "+route+" is paused")
		}
		ad := r.Adapters[route]
		if ad == nil {
			return nil, errors.New("bad_config", "missing adapter "+route)
		}
		rcp, sErr := ad.Send(ctx, env, adapters.SendOptions{Recipients: recipients})
		if sErr != nil {
			failures = append(failures, RouteFailure{Adapter: route, Code: errors.Classify(sErr).Code, Error: sErr.Error()})
			return nil, sErr
		}
		freshRoutes[route] = rcp
		return map[string]any{
			"ok":         true,
			"id":         rcp.ID,
			"ref":        rcp.Ref,
			"recipients": slices.Clone(recipients),
			"delivered":  slices.Clone(rcp.Delivered),
		}, nil
	})
	if obErr != nil && len(failures) == 0 {
		return nil, obErr
	}
	if rec == nil {
		rec = stored
	}
	for _, rn := range routes {
		if rcp, ok := freshRoutes[rn]; ok {
			receipts = append(receipts, rcp)
		} else if dup := decodeStoredOutboxReceipt(rn, rec); dup != nil {
			receipts = append(receipts, dup)
		}
	}
	return &SendResult{Envelope: env, Receipts: receipts, Failed: failures}, nil
}

func (r *Router) maybeRecord(ctx context.Context, env *envelope.Envelope, force *bool) map[string]any {
	if r.Sink == nil || markers.Contains(markers.NeverRecordMarkers, env.Marker) {
		return nil
	}
	recordMarkers := strSlice(r.RawConfig["markers"]) // fallback default record markers
	if recCfg, _ := r.RawConfig["record"].(map[string]any); recCfg != nil {
		if rm := strSlice(recCfg["markers"]); len(rm) > 0 {
			recordMarkers = rm
		}
	}
	if len(recordMarkers) == 0 {
		recordMarkers = markers.DefaultRecordMarkers
	}
	should := false
	if force != nil {
		should = *force
	} else {
		should = slices.Contains(recordMarkers, env.Marker)
	}
	if !should {
		return nil
	}
	res, _ := r.Sink.Write(ctx, env)
	return res
}

func (r *Router) effectiveRoutes() []string {
	if len(r.Routes) > 0 {
		return r.Routes
	}
	out := make([]string, 0, len(r.Adapters))
	for k := range r.Adapters {
		out = append(out, k)
	}
	return out
}

// Receive reads inbound messages across configured routes, validates/authenticates via InboundPipeline,
// caches permanent rejections, deduplicates handled IDs, and orders via Priority or Chronological strategy.
func (r *Router) Receive(ctx context.Context, filter ReceiveFilter) (*ReceiveResult, error) {
	if filter.WatchLimit != 0 && (filter.WatchLimit < 1 || filter.WatchLimit > adapters.MaxRoomHistoryLimit || !filter.DryRun || filter.Room == nil || filter.After["nats"] == "" || !slices.Equal(r.effectiveRoutes(), []string{"nats"})) {
		return nil, errors.New("usage", "invalid subscribed inbox limit")
	}
	if filter.Latest && (!filter.DryRun || filter.Limit <= 0) {
		return nil, errors.New("usage", "latest inbox requires peek and a positive limit")
	}
	if filter.ExactID != "" && !filter.DryRun {
		return nil, errors.New("usage", "exact inbox lookup must be read-only")
	}
	strat := InboxStrategy(PriorityInboxStrategy{})
	if filter.Chronological || filter.Latest {
		strat = ChronologicalInboxStrategy{}
	}

	out := &ReceiveResult{
		Messages: []InboxItem{},
		Rejected: []RejectedItem{},
	}
	seenIDs := map[string]struct{}{}

	routes := r.effectiveRoutes()
	if filter.Latest && len(routes) > 1 {
		// Pick a stable copy of a replicated ID before comparing route tails.
		// This peek must not reorder configured routes for other operations.
		routes = slices.Clone(routes)
		slices.Sort(routes)
	}
	for _, adName := range routes {
		ad := r.Adapters[adName]
		if ad == nil {
			continue
		}
		paused, pauseErr := r.State.IsPaused(ctx, adName)
		// A subscribed room has one route. A blocked read must never look
		// like a successful empty page to its cursor owner.
		if filter.WatchLimit > 0 && (pauseErr != nil || paused) {
			return nil, errors.New("unavailable", "room transport paused or unavailable")
		}
		if pauseErr != nil {
			out.Errors = append(out.Errors, RouteFailure{Adapter: adName, Code: errors.Classify(pauseErr).Code, Error: pauseErr.Error()})
			continue
		}
		if paused {
			continue
		}
		var since string
		if after := filter.After[adName]; filter.DryRun && after != "" {
			since = after
		} else if !filter.IncludeHandled {
			since, _ = r.State.Floor(ctx, r.Self, adName)
		}

		watchLimit := 0
		if filter.WatchLimit != 0 {
			watchLimit = filter.WatchLimit + 1
		}
		hist, err := ad.History(ctx, adapters.HistoryFilter{
			Address: r.Self,
			Box:     "inbox",
			Limit:   watchLimit,
			Thread:  filter.Thread,
			Room:    filter.Room,
			Since:   since,
		})
		if err != nil {
			code := errors.Classify(err).Code
			if be, ok := errors.AsBusError(err); ok {
				code = be.Code
			}
			out.Errors = append(out.Errors, RouteFailure{Adapter: adName, Code: code, Error: err.Error()})
			continue
		}

		if watchLimit > 0 && len(hist) >= watchLimit {
			out.WatchOverflow = true
			return out, nil
		}
		canAdvanceFloor := !filter.DryRun && !filter.IncludeHandled && filter.Thread == "" && filter.Room == nil
		// Only a complete, ordered read is safe to skip on the next wake.
		// Retry the page if a held item or admission failure could later clear.
		canResume := filter.DryRun && filter.ExactID == "" && filter.Limit <= 0 && ad.Type() == "nats"
		deferFloor := false
		maxSafeCursor := since
		checkedRooms := make(map[string]*inboxRoom)
		handledAt := func(i int) (string, error) {
			if hist[i].Envelope == nil {
				return "", nil
			}
			return r.State.HandledHow(ctx, r.Self, hist[i].Envelope.ID)
		}
		if filter.DryRun && filter.ExactID == "" {
			handledAt = state.PrefetchDispositions(ctx, r.State, len(hist), handledAt)
		}
		for index, rawMsg := range hist {
			// Exact replies and dispositions need one admitted parent. Do not
			// perform per-row directory, room and handled-state reads for peers.
			if filter.ExactID != "" && (rawMsg.Envelope == nil || rawMsg.Envelope.ID != filter.ExactID) {
				continue
			}
			// A single disposition read distinguishes a cached rejection,
			// a handled message and a pending message.
			how, err := handledAt(index)
			if err != nil {
				canResume = false
				deferFloor = true
				out.Errors = append(out.Errors, RouteFailure{Adapter: adName, Code: errors.Classify(err).Code, Error: err.Error()})
				continue
			}
			if strings.HasPrefix(how, "rejected:") {
				if filter.IncludeHandled {
					out.Rejected = append(out.Rejected, RejectedItem{
						ID:      rawMsg.Envelope.ID,
						Cursor:  rawMsg.Cursor,
						Adapter: adName,
						Reason:  strings.TrimPrefix(how, "rejected:"),
					})
				}
				if !deferFloor {
					maxSafeCursor = rawMsg.Cursor
				}
				continue
			}

			// Share only successful membership reads within this adapter's
			// batch. A later wake or a failed read must check again.
			var room *inboxRoom
			if rawMsg.Envelope != nil && rawMsg.Envelope.Room != nil {
				name := *rawMsg.Envelope.Room
				room = checkedRooms[name]
				if rc, ok := ad.(adapters.RoomCapable); room == nil && ok && ad.Capabilities().Rooms {
					if members, mErr := rc.Members(ctx, name); mErr == nil {
						room = &inboxRoom{members: members}
						checkedRooms[name] = room
					} else if meta := errors.Classify(mErr); meta.Retryable {
						canResume = false
						out.Errors = append(out.Errors, RouteFailure{Adapter: adName, Code: meta.Code, Error: mErr.Error()})
						deferFloor = true
						continue
					}
				}
			}

			kind := rawMsg.Kind
			var principal string
			if kind == "" {
				kind = "agent"
			}
			// Cryptographically derive kind="person" from verified operator directory sessions
			// (never from untrusted envelope payload fields).
			if r.Identity != nil && rawMsg.Envelope != nil && (kind != "person" || ad.Type() == "nats") {
				var sender *identity.SessionData
				if rawMsg.Envelope.SessionAuth != nil && rawMsg.Envelope.SessionAuth.ID != "" {
					sender, _ = r.Identity.Lookup(rawMsg.Envelope.SessionAuth.ID)
				}
				if sender == nil && rawMsg.Envelope.From != "" {
					sender, _ = r.Identity.Lookup(rawMsg.Envelope.From)
				}
				if sender != nil {
					principal = sender.Principal
					if sender.ActorKind == identity.ActorKindOperator {
						kind = "person"
					}
				}
			}
			item := InboxItem{
				Adapter:  adName,
				Cursor:   rawMsg.Cursor,
				Kind:     kind,
				Envelope: rawMsg.Envelope,
			}

			res, pErr := r.InboundPipeline.Execute(ctx, map[string]any{"message": item, "room": room, "principal": principal}, func(_ context.Context, _ map[string]any) (map[string]any, error) {
				return map[string]any{"accepted": true}, nil
			})
			if pErr != nil {
				canResume = false
				reason := errors.Classify(pErr).Code
				out.Rejected = append(out.Rejected, RejectedItem{ID: rawMsg.Envelope.ID, Cursor: rawMsg.Cursor, Adapter: adName, Reason: reason})
				deferFloor = true
				continue
			}
			if rej, _ := res["rejected"].(bool); rej {
				canResume = false
				reason, _ := res["reason"].(string)
				if reason == "no_room" || reason == "not_member" || reason == "unknown_sender" || reason == "verification_unavailable" {
					deferFloor = true
				} else if !filter.DryRun && rawMsg.Envelope != nil {
					_, _ = r.State.MarkHandled(ctx, r.Self, rawMsg.Envelope.ID, "rejected:"+reason)
					_, _ = r.State.Rejection(ctx, r.Self, adName, rawMsg.Cursor, reason)
				}
				if filter.IncludeHandled || !strings.HasPrefix(reason, "not_") {
					out.Rejected = append(out.Rejected, RejectedItem{ID: rawMsg.Envelope.ID, Cursor: rawMsg.Cursor, Adapter: adName, Reason: reason})
				}
				if !deferFloor {
					maxSafeCursor = rawMsg.Cursor
				}
				continue
			}

			item.Handled = how != ""
			if item.Handled && !filter.IncludeHandled {
				if !deferFloor {
					maxSafeCursor = rawMsg.Cursor
				}
				continue
			}
			// Any unhandled message halts contiguous floor advancement so out-of-order handling never skips it.
			if !item.Handled {
				deferFloor = true
			}
			item.Held = r.Notifications.isHeldByQuietHours(item)
			if item.Held {
				canResume = false
			}
			item.SignatureVerified = r.Identity != nil && item.Envelope.SessionAuth != nil
			attention := item.Attention()
			if r.Identity != nil && !r.Identity.IsViewer() {
				item.Mentioned = slices.Contains(attention.Mentions, r.Self)
				item.ReplyRequested = slices.Contains(attention.Responders, r.Self)
			}
			if filter.MentionedOnly && !item.Mentioned {
				continue
			}
			if !strat.Matches(item, InboxFilter{Markers: filter.Markers, Needs: filter.Needs, InfoOnly: filter.InfoOnly}) {
				continue
			}
			if _, dup := seenIDs[item.Envelope.ID]; dup {
				continue
			}
			seenIDs[item.Envelope.ID] = struct{}{}
			out.Messages = append(out.Messages, item)
			if !deferFloor && item.Handled {
				maxSafeCursor = rawMsg.Cursor
			}
		}
		if canAdvanceFloor && maxSafeCursor != "" && maxSafeCursor != since {
			_ = r.State.AdvanceFloor(ctx, r.Self, adName, since, maxSafeCursor)
		}
		if canResume && len(hist) != 0 {
			if out.WatchAfter == nil {
				out.WatchAfter = make(map[string]string)
			}
			out.WatchAfter[adName] = hist[len(hist)-1].Cursor
		}
	}

	if filter.Latest {
		out.Messages = latestPage(out.Messages, filter.Limit)
		return out, nil
	}
	out.Messages = strat.Order(out.Messages)
	if filter.Limit > 0 && len(out.Messages) > filter.Limit {
		out.Messages = out.Messages[:filter.Limit]
	}
	return out, nil
}

// MarkHandled records message IDs as processed so subsequent unread polls skip them,
// and advances each touched adapter's floor strictly across the contiguous handled/rejected prefix.
func (r *Router) MarkHandled(ctx context.Context, items []InboxItem, how ...string) error {
	h := "ack"
	if len(how) > 0 && how[0] != "" {
		h = how[0]
	}
	touched := map[string]struct{}{}
	for _, it := range items {
		if it.Envelope == nil {
			continue
		}
		if _, err := r.State.MarkHandled(ctx, r.Self, it.Envelope.ID, h); err != nil {
			return err
		}
		if it.Adapter != "" {
			touched[it.Adapter] = struct{}{}
		}
	}
	for adName := range touched {
		ad := r.Adapters[adName]
		if ad == nil {
			continue
		}
		if paused, err := r.State.IsPaused(ctx, adName); err != nil || paused {
			continue
		}
		baseline, _ := r.State.Floor(ctx, r.Self, adName)
		hist, err := ad.History(ctx, adapters.HistoryFilter{
			Address: r.Self,
			Box:     "inbox",
			Since:   baseline,
		})
		if err != nil {
			continue
		}
		nextFloor := baseline
		for _, rawMsg := range hist {
			handled := false
			if rawMsg.Envelope != nil {
				handled, _ = r.State.IsHandled(ctx, r.Self, rawMsg.Envelope.ID)
			}
			rej, _ := r.State.Rejection(ctx, r.Self, adName, rawMsg.Cursor)
			if !handled && rej == nil {
				break
			}
			if rawMsg.Cursor != "" {
				nextFloor = rawMsg.Cursor
			}
		}
		if nextFloor != "" && nextFloor != baseline {
			_ = r.State.AdvanceFloor(ctx, r.Self, adName, baseline, nextFloor)
		}
	}
	return nil
}

// NextAnnouncements delegates to NotificationCoordinator.
func (r *Router) NextAnnouncements(ctx context.Context, filter ReceiveFilter) (*ReceiveResult, error) {
	return r.Notifications.NextAnnouncements(ctx, filter)
}

// SendReceipts delegates to NotificationCoordinator.
func (r *Router) SendReceipts(ctx context.Context, items []InboxItem) (map[string]any, error) {
	return r.Notifications.SendReceipts(ctx, items)
}

// Timeouts delegates to NotificationCoordinator.
func (r *Router) Timeouts(ctx context.Context, post bool) (*TimeoutsResult, error) {
	return r.Notifications.Timeouts(ctx, post)
}
