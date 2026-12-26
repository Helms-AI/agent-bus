// Package authority implements the NATS JetStream Messaging Authority:
// event-journal replay over $JS.API.STREAM.MSG.GET, replay-nonce verification
// via ABNONCE_<ns>, Curve xkv1 sealed RPC request/reply, room ACLs,
// protocol barriers, and graceful in-flight RPC drain.
package authority

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/markers"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/plainenglish"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/spi"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

const PageSize = 200

// Options configures a NATS Messaging Authority instance.
type Options struct {
	Client          natsutil.ClientConfig
	Env             map[string]string
	Provision       bool
	Admins          []string
	Directory       identity.Directory
	Registry        map[string]any
	ProtocolRuntime *protocol.Runtime
	WireCodec       string
	MaxPayloadBytes int
	PlainLanguage   *plainenglish.Policy
	OnReady         func()
	// RoomArchive moves closed rooms out of the live log. Nil keeps every room.
	RoomArchive *roomarchive.Policy
	// MaxReplayOnJoin optionally caps pre-join replay below adapters.MaxRoomHistoryLimit (100).
	MaxReplayOnJoin int
	Logf            func(format string, args ...any)
}

type storedRow struct {
	seq      uint64
	cursor   string
	envelope *envelope.Envelope
}

type roomEntry struct {
	room    adapters.Room
	members map[string]adapters.RoomMember
}

// Authority maintains canonical NATS state replayed from ABUS_<ns> and serves RPC requests.
type Authority struct {
	opts      Options
	paths     natsutil.NamespaceSubjects
	js        *natsutil.JSClient
	curve     nkeys.KeyPair
	curvePub  string
	admins    map[string]struct{}
	dir       identity.Directory
	registry  map[string]any
	protoRT   *protocol.Runtime
	plainLang plainenglish.Policy
	nonces    map[string]int64

	publishMu   sync.Mutex
	mu          sync.RWMutex
	lastSeq     uint64
	inboxes            map[string][]storedRow
	outboxes           map[string][]storedRow
	roomLogs           map[string][]storedRow
	roomArchivedBefore map[string]uint64
	seenIDs            map[string]struct{}
	repeats            map[string][]uint64 // log positions of repeated posts, by message ID
	rooms              map[string]*roomEntry
	bindings           map[string]string
	lastProtoID        string

	draining atomic.Bool
	inFlight sync.WaitGroup
}

// New constructs an initialized Authority over js. Call Setup and Serve to start serving RPCs.
func New(js *natsutil.JSClient, opts Options) (*Authority, error) {
	ns := opts.Client.Namespace
	if ns == "" {
		ns = natsutil.DefaultNamespace
	}
	paths, err := natsutil.Subjects(ns)
	if err != nil {
		return nil, err
	}
	curveKP, err := crypto.NewCurveKeyPair()
	if err != nil {
		return nil, err
	}
	curvePub, err := curveKP.PublicKey()
	if err != nil {
		curveKP.Wipe()
		return nil, err
	}
	admins := make(map[string]struct{}, len(opts.Admins))
	for _, a := range opts.Admins {
		admins[a] = struct{}{}
	}
	plPolicy := plainenglish.DefaultPolicy()
	if opts.PlainLanguage != nil {
		plPolicy = *opts.PlainLanguage
	}
	return &Authority{
		opts:      opts,
		paths:     paths,
		js:        js,
		curve:     curveKP,
		curvePub:  curvePub,
		admins:    admins,
		dir:       opts.Directory,
		registry:  opts.Registry,
		protoRT:   opts.ProtocolRuntime,
		plainLang: plPolicy,
		nonces:    make(map[string]int64),
		inboxes:            make(map[string][]storedRow),
		outboxes:           make(map[string][]storedRow),
		roomLogs:           make(map[string][]storedRow),
		roomArchivedBefore: make(map[string]uint64),
		seenIDs:            make(map[string]struct{}),
		repeats:   make(map[string][]uint64),
		rooms:     make(map[string]*roomEntry),
		bindings:  make(map[string]string),
	}, nil
}

// Paths returns the canonical namespace subjects handled by this authority.
func (a *Authority) Paths() natsutil.NamespaceSubjects { return a.paths }

// Close wipes ephemeral Curve key material. Does not close external js unless managed by Serve.
func (a *Authority) Close() {
	if a.curve != nil {
		a.curve.Wipe()
	}
}

// Setup ensures streams (if provision=true) and replays the canonical ABUS_<ns> log via direct STREAM.MSG.GET.
func (a *Authority) Setup(ctx context.Context, provision bool) error {
	if provision {
		if _, _, err := a.js.ProvisionNamespaceStreams(ctx, a.paths.Namespace); err != nil {
			return err
		}
	}
	return a.replayStream(ctx)
}

func (a *Authority) replayStream(ctx context.Context) error {
	infoMsg, err := a.js.Conn.RequestWithContext(ctx, "$JS.API.STREAM.INFO."+a.paths.Stream, nil)
	if err != nil {
		return errors.Wrap("nats_unavailable", "query event stream info "+a.paths.Stream, err)
	}
	var info struct {
		Error *struct {
			Description string `json:"description"`
		} `json:"error"`
		State struct {
			FirstSeq uint64 `json:"first_seq"`
			LastSeq  uint64 `json:"last_seq"`
		} `json:"state"`
	}
	if err := json.Unmarshal(infoMsg.Data, &info); err != nil {
		return errors.Wrap("bad_response", "decode event stream info", err)
	}
	if info.Error != nil {
		return errors.New("nats_unavailable", info.Error.Description)
	}
	if info.State.LastSeq == 0 {
		return nil
	}

	a.mu.RLock()
	start := a.lastSeq + 1
	a.mu.RUnlock()
	if info.State.FirstSeq > start {
		start = info.State.FirstSeq
	}

	getSubj := "$JS.API.STREAM.MSG.GET." + a.paths.Stream
	for seq := start; seq <= info.State.LastSeq; seq++ {
		req, _ := json.Marshal(map[string]uint64{"seq": seq})
		msg, err := a.js.Conn.RequestWithContext(ctx, getSubj, req)
		if err != nil {
			return errors.Wrap("nats_unavailable", fmt.Sprintf("read %s seq %d", a.paths.Stream, seq), err)
		}
		var resp struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
			Message *struct {
				Seq  uint64 `json:"seq"`
				Data string `json:"data"`
			} `json:"message"`
		}
		if err := json.Unmarshal(msg.Data, &resp); err != nil || resp.Message == nil {
			continue
		}
		rawBytes, err := base64.StdEncoding.DecodeString(resp.Message.Data)
		if err != nil {
			continue
		}
		a.mu.Lock()
		if resp.Message.Seq > a.lastSeq {
			a.applyEventLocked(resp.Message.Seq, rawBytes)
			a.lastSeq = resp.Message.Seq
		}
		a.mu.Unlock()
	}
	return nil
}

func (a *Authority) activePublishCodec(ctx context.Context) wire.Codec {
	if a.protoRT != nil {
		switch strings.ToLower(strings.TrimSpace(a.protoRT.ActiveWireCodec(ctx))) {
		case wire.CodecProtobufV2:
			return wire.CodecTypes[wire.CodecProtobufV2]
		case wire.CodecJSONV1:
			return wire.CodecTypes[wire.CodecJSONV1]
		}
	}
	switch strings.ToLower(strings.TrimSpace(a.opts.WireCodec)) {
	case wire.CodecJSONV1:
		return wire.CodecTypes[wire.CodecJSONV1]
	default:
		return wire.CodecTypes[wire.CodecProtobufV2]
	}
}

func (a *Authority) publishEvent(ctx context.Context, ev *agentbusv2.BackboneEvent) (uint64, error) {
	return a.publishTypedEvent(ctx, ev)
}

func (a *Authority) publishTypedEvent(ctx context.Context, ev *agentbusv2.BackboneEvent) (uint64, error) {
	if ev == nil || ev.Body == nil {
		return 0, errors.New("bad_event", "backbone event cannot be nil")
	}
	a.publishMu.Lock()
	defer a.publishMu.Unlock()

	codec := a.activePublishCodec(ctx)
	ev.V = codec.WireVersion()
	raw, err := codec.MarshalBackboneEvent(ev)
	if err != nil {
		return 0, err
	}
	msg := &nats.Msg{
		Subject: a.paths.Events,
		Data:    raw,
		Header: nats.Header{
			wire.HeaderContentType: []string{codec.ContentType()},
		},
	}
	ack, err := a.js.JS.PublishMsg(msg, nats.Context(ctx))
	if err != nil {
		return 0, errors.Wrap("nats_unavailable", "publish JetStream event", err)
	}
	a.mu.Lock()
	if ack.Sequence > a.lastSeq {
		a.applyTypedEventLocked(ack.Sequence, ev)
		a.lastSeq = ack.Sequence
	}
	a.mu.Unlock()
	return ack.Sequence, nil
}

func (a *Authority) applyEventLocked(seq uint64, raw []byte) {
	codec := wire.Detect("", raw)
	ev, err := codec.UnmarshalBackboneEvent(raw)
	if err != nil || ev == nil {
		return
	}
	a.applyTypedEventLocked(seq, ev)
}

func (a *Authority) applyTypedEventLocked(seq uint64, ev *agentbusv2.BackboneEvent) {
	if ev == nil || ev.Body == nil {
		return
	}
	cursor := natsutil.CursorFor(seq)

	switch b := ev.Body.(type) {
	case *agentbusv2.BackboneEvent_CreateRoom:
		if b.CreateRoom == nil || b.CreateRoom.Room == nil {
			return
		}
		rm := wire.RoomFromProto(b.CreateRoom.Room)
		if rm.Name == "" {
			return
		}
		if rm.ID == "" {
			rm.ID = rm.Name
		}
		if rm.Address == "" {
			rm.Address = fmt.Sprintf("nats:%s/%s", a.paths.Namespace, rm.Name)
		}
		if rm.Refs == nil {
			rm.Refs = []string{}
		}
		a.rooms[rm.Name] = &roomEntry{
			room: rm,
			members: map[string]adapters.RoomMember{
				rm.Owner: {Address: rm.Owner, Status: "member", At: rm.CreatedAt},
			},
		}

	case *agentbusv2.BackboneEvent_UpdateRoom:
		if b.UpdateRoom == nil || b.UpdateRoom.Changes == nil {
			return
		}
		ent := a.rooms[b.UpdateRoom.Name]
		if ent == nil {
			return
		}
		ch := b.UpdateRoom.Changes
		if ch.Purpose != nil {
			ent.room.Purpose = *ch.Purpose
		}
		if ch.ClearSubject {
			ent.room.Subject = nil
		} else if ch.Subject != nil {
			ss := *ch.Subject
			ent.room.Subject = &ss
		}
		if ch.ReplaceRefs || len(ch.Refs) > 0 {
			refs := []string{}
			if len(ch.Refs) > 0 {
				refs = slices.Clone(ch.Refs)
			}
			ent.room.Refs = refs
		}
		if ch.ReplayOnJoin != nil {
			ent.room.ReplayOnJoin = adapters.ClampReplayOnJoin(int(*ch.ReplayOnJoin), a.opts.MaxReplayOnJoin)
		}

	case *agentbusv2.BackboneEvent_Members:
		if b.Members == nil {
			return
		}
		ent := a.rooms[b.Members.Name]
		if ent == nil {
			return
		}
		for _, ch := range b.Members.Changes {
			if ch == nil || ch.Address == "" || ch.Status == "" {
				continue
			}
			ent.members[ch.Address] = adapters.RoomMember{Address: ch.Address, Status: ch.Status}
		}

	case *agentbusv2.BackboneEvent_ArchiveRoom:
		if b.ArchiveRoom == nil {
			return
		}
		if ent := a.rooms[b.ArchiveRoom.Name]; ent != nil {
			ent.room.State = "archived"
			if b.ArchiveRoom.At != "" {
				at := b.ArchiveRoom.At
				ent.room.ArchivedAt = &at
			}
		}

	case *agentbusv2.BackboneEvent_Binding:
		if b.Binding == nil {
			return
		}
		if b.Binding.Endpoint != "" && b.Binding.Principal != "" {
			a.bindings[b.Binding.Endpoint] = b.Binding.Principal
		}

	case *agentbusv2.BackboneEvent_ProtocolBarrier:
		if b.ProtocolBarrier != nil && b.ProtocolBarrier.Ref != nil && b.ProtocolBarrier.Ref.Revision != "" {
			a.lastProtoID = b.ProtocolBarrier.Ref.Revision
		}

	case *agentbusv2.BackboneEvent_Post:
		if b.Post == nil || b.Post.Envelope == nil {
			return
		}
		env := wire.EnvelopeFromProto(b.Post.Envelope)
		if env == nil || env.ID == "" {
			return
		}
		if env.Refs == nil {
			env.Refs = []string{}
		}
		if env.Via == nil {
			env.Via = []string{}
		}
		if _, dup := a.seenIDs[env.ID]; dup {
			a.repeats[env.ID] = append(a.repeats[env.ID], seq)
			return
		}
		a.seenIDs[env.ID] = struct{}{}
		row := storedRow{seq: seq, cursor: cursor, envelope: env}
		a.outboxes[env.From] = append(a.outboxes[env.From], row)
		if env.Room != nil && inRoom(row, *env.Room) {
			a.roomLogs[*env.Room] = append(a.roomLogs[*env.Room], row)
		}
		for _, ts := range b.Post.Targets {
			if ts != "" {
				a.inboxes[ts] = append(a.inboxes[ts], storedRow{seq: seq, cursor: cursor, envelope: env.Clone()})
			}
		}
	}
}

func (a *Authority) checkReplayNonce(ctx context.Context, actor, op, nonce string) error {
	if nonce == "" {
		return nil
	}
	msgID := fmt.Sprintf("%s-%s-%s", a.paths.Namespace, op, nonce)
	subj := fmt.Sprintf("%s.nonces.%s", a.paths.Namespace, crypto.SHA256Hex([]byte(actor + "\x00" + msgID))[:24])
	ack, err := a.js.JS.Publish(subj, nil, nats.MsgId(msgID), nats.Context(ctx))
	if err == nil {
		if ack.Duplicate {
			return errors.New("operation_replayed", "duplicate NATS RPC nonce")
		}
		return nil
	}
	// Fallback local memory window if nonce stream missing in stripped test fixture
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UnixMilli()
	if exp, ok := a.nonces[msgID]; ok && exp > now {
		return errors.New("operation_replayed", "duplicate NATS RPC nonce")
	}
	a.nonces[msgID] = now + 90_000
	return nil
}

// Serve runs the RPC subscription loop until ctx cancels, then drains all in-flight RPCs gracefully.
func (a *Authority) Serve(ctx context.Context) error {
	defer a.Close()
	if err := a.Setup(ctx, a.opts.Provision); err != nil {
		return err
	}

	sub, err := a.js.Conn.Subscribe(a.paths.RPC+"*", func(msg *nats.Msg) {
		if a.draining.Load() {
			return
		}
		a.inFlight.Add(1)
		go func(m *nats.Msg) {
			defer a.inFlight.Done()
			a.handleRPCMsg(ctx, m)
		}(msg)
	})
	if err != nil {
		return errors.Wrap("nats_unavailable", "subscribe authority RPC "+a.paths.RPC+"*", err)
	}
	_ = a.js.Conn.Flush()
	if a.opts.OnReady != nil {
		a.opts.OnReady()
	}

	cleaned := make(chan struct{})
	go func() {
		defer close(cleaned)
		if a.opts.RoomArchive != nil {
			a.cleanRoomsLoop(ctx)
		}
	}()

	<-ctx.Done()
	_ = sub.Unsubscribe()
	<-cleaned
	return a.Drain(5 * time.Second)
}

// Drain stops accepting new RPCs and waits up to timeout for active RPCs (including protocol barriers) to finish.
func (a *Authority) Drain(timeout time.Duration) error {
	a.draining.Store(true)
	done := make(chan struct{})
	go func() {
		a.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return errors.New("timeout", "authority drain timed out waiting for in-flight RPCs")
	}
}

func (a *Authority) handleRPCMsg(ctx context.Context, msg *nats.Msg) {
	if msg.Reply == "" {
		return
	}
	ctx = withAdmissionDeadline(ctx, time.Now().Add(admissionBudget(msg.Header)))
	reqCodec := wire.Detect(msg.Header.Get(wire.HeaderContentType), msg.Data)
	respCodec := wire.Negotiate(msg.Header.Get(wire.HeaderAccept), reqCodec.Name())

	actorTok := strings.TrimPrefix(msg.Subject, a.paths.RPC)
	actor, okTok := natsutil.TokenAgent(actorTok)
	if !okTok {
		a.sendErrorReply(msg.Reply, "", respCodec, "bad_address", "invalid actor token")
		return
	}

	if reqCodec.Name() == wire.CodecProtobufV2 {
		a.handleProtoRPC(ctx, msg, actor, reqCodec, respCodec)
		return
	}
	a.handleJSONRPC(ctx, msg, actor, reqCodec, respCodec)
}

func (a *Authority) handleProtoRPC(ctx context.Context, msg *nats.Msg, actor string, reqCodec, respCodec wire.Codec) {
	pbReq, err := reqCodec.UnmarshalRPCRequest(msg.Data)
	if err != nil {
		a.sendErrorReply(msg.Reply, "", respCodec, "usage", "malformed NATS RPC protobuf")
		return
	}
	op := resolveProtoRPCOp(pbReq)

	endpoint := actor
	if pbReq.ResponseKey != "" {
		if err := crypto.ValidateCurvePublicKey(pbReq.ResponseKey); err != nil {
			a.sendErrorReply(msg.Reply, "", respCodec, "bad_response_key", "Invalid NATS session response key")
			return
		}
		if a.dir != nil && pbReq.Proof != nil {
			proofMap, pErr := sessionProofToMap(pbReq.Proof)
			if pErr != nil {
				a.sendErrorReply(msg.Reply, pbReq.ResponseKey, respCodec, "identity", "NATS session proof verification failed")
				return
			}
			verifyInput := canonicalInputFromProtoRequest(pbReq)
			ok, err := identity.VerifyBusOperation(ctx, a.dir, a.registry, actor, pbReq.Endpoint, op, map[string]any{
				"input":        verifyInput,
				"reply":        msg.Reply,
				"response_key": pbReq.ResponseKey,
			}, proofMap)
			if err != nil || !ok {
				a.sendErrorReply(msg.Reply, pbReq.ResponseKey, respCodec, "identity", "NATS session proof verification failed")
				return
			}
		}
		if pbReq.Endpoint != "" {
			endpoint = pbReq.Endpoint
		}
	}

	if isMutatingRPCOp(op) {
		if err := a.checkReplayNonce(ctx, actor, op, pbReq.Nonce); err != nil {
			be, _ := errors.AsBusError(err)
			a.sendErrorReply(msg.Reply, pbReq.ResponseKey, respCodec, be.Code, be.Message)
			return
		}
	}

	if err := a.ensurePrincipalBinding(ctx, actor, endpoint); err != nil {
		code, msgText := classifyRPCError(err)
		a.sendErrorReply(msg.Reply, pbReq.ResponseKey, respCodec, code, msgText)
		return
	}

	resp, err := a.dispatchProto(ctx, endpoint, op, pbReq)
	if err != nil {
		code, msgText := classifyRPCError(err)
		a.sendErrorReply(msg.Reply, pbReq.ResponseKey, respCodec, code, msgText)
		return
	}
	a.sendTypedReply(msg.Reply, pbReq.ResponseKey, respCodec, resp)
}

func (a *Authority) handleJSONRPC(ctx context.Context, msg *nats.Msg, actor string, reqCodec, respCodec wire.Codec) {
	var req struct {
		V           int            `json:"v"`
		Op          string         `json:"op"`
		Input       map[string]any `json:"input"`
		Nonce       string         `json:"nonce"`
		Endpoint    string         `json:"endpoint"`
		ResponseKey string         `json:"response_key"`
		Proof       map[string]any `json:"proof"`
	}
	if err := json.Unmarshal(msg.Data, &req); err != nil {
		a.sendErrorReply(msg.Reply, "", respCodec, "usage", "malformed NATS RPC JSON")
		return
	}

	// A passive reader has no session lease. Like history, bind it solely
	// to the broker-authorized subject, never a caller-supplied endpoint.
	if req.Op == "room_seen" {
		if req.Endpoint != "" || req.ResponseKey != "" || req.Proof != nil || !strings.HasPrefix(msg.Reply, a.paths.Reply+natsutil.AgentToken(actor)+".") {
			a.sendErrorReply(msg.Reply, "", respCodec, "identity", "invalid observer request")
			return
		}
		result, err := a.roomSeen(ctx, actor)
		if err != nil {
			code, message := classifyRPCError(err)
			a.sendErrorReply(msg.Reply, "", respCodec, code, message)
			return
		}
		a.sendReply(msg.Reply, "", map[string]any{"v": 1, "result": result})
		return
	}
	var signedSession *identity.SessionData
	endpoint := actor
	if req.ResponseKey != "" {
		if err := crypto.ValidateCurvePublicKey(req.ResponseKey); err != nil {
			a.sendErrorReply(msg.Reply, "", respCodec, "bad_response_key", "Invalid NATS session response key")
			return
		}
		if a.dir != nil && req.Proof != nil {
			var err error
			signedSession, err = identity.VerifiedBusSession(ctx, a.dir, a.registry, actor, req.Endpoint, req.Op, map[string]any{
				"input":        req.Input,
				"reply":        msg.Reply,
				"response_key": req.ResponseKey,
			}, req.Proof)
			if err != nil || signedSession == nil {
				a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, "identity", "NATS session proof verification failed")
				return
			}
		}
		if req.Endpoint != "" {
			endpoint = req.Endpoint
		}
	}

	if req.Op == "room_reactions" && (signedSession == nil || req.Nonce == "" || req.ResponseKey == "" || req.Endpoint == "") {
		a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, "identity", "signed reaction request required")
		return
	}
	if isMutatingRPCOp(req.Op) {
		if err := a.checkReplayNonce(ctx, actor, req.Op, req.Nonce); err != nil {
			be, _ := errors.AsBusError(err)
			a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, be.Code, be.Message)
			return
		}
	}

	if err := a.ensurePrincipalBinding(ctx, actor, endpoint); err != nil {
		code, msgText := classifyRPCError(err)
		a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, code, msgText)
		return
	}

	if respCodec.Name() == wire.CodecProtobufV2 {
		if pbReq, err := reqCodec.UnmarshalRPCRequest(msg.Data); err == nil {
			op := resolveProtoRPCOp(pbReq)
			resp, dErr := a.dispatchProto(ctx, endpoint, op, pbReq)
			if dErr != nil {
				code, msgText := classifyRPCError(dErr)
				a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, code, msgText)
				return
			}
			a.sendTypedReply(msg.Reply, req.ResponseKey, respCodec, resp)
			return
		}
	}

	if req.Op == "room_reactions" {
		raw, marshalErr := json.Marshal(req.Input)
		if marshalErr != nil {
			a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, "usage", "invalid reaction input")
			return
		}
		result, opErr := a.roomReactions(ctx, endpoint, signedSession, raw)
		if opErr != nil {
			code, message := classifyRPCError(opErr)
			a.sendErrorReply(msg.Reply, req.ResponseKey, respCodec, code, message)
			return
		}
		a.sendReply(msg.Reply, req.ResponseKey, map[string]any{"v": 1, "result": result})
		return
	}
	res, err := a.dispatch(ctx, endpoint, req.Op, req.Input)
	if err != nil {
		code, msgText := classifyRPCError(err)
		a.sendReply(msg.Reply, req.ResponseKey, map[string]any{
			"v": 1,
			"error": map[string]any{
				"code":    code,
				"message": msgText,
			},
		})
		return
	}
	a.sendReply(msg.Reply, req.ResponseKey, map[string]any{
		"v":      1,
		"result": res,
	})
}

func isMutatingRPCOp(op string) bool {
	return op != "health" && op != "history" && op != "archived_history" && op != "tail" && op != "lookup" && op != "list" && op != "members"
}

func classifyRPCError(err error) (string, string) {
	meta := errors.Classify(err)
	code := meta.Code
	msgText := err.Error()
	if be, ok := errors.AsBusError(err); ok {
		code = be.Code
		msgText = be.Message
	}
	return code, secrets.ScrubText(msgText)
}

func (a *Authority) ensurePrincipalBinding(ctx context.Context, actor, endpoint string) error {
	if endpoint == actor {
		return nil
	}
	a.mu.RLock()
	owner := a.bindings[endpoint]
	a.mu.RUnlock()
	if owner != "" && owner != actor {
		return errors.New("identity", "Session endpoint belongs to a different broker principal")
	}
	if owner == "" {
		if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Body: &agentbusv2.BackboneEvent_Binding{
				Binding: &agentbusv2.BindingEvent{
					Endpoint:  endpoint,
					Principal: actor,
				},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Authority) sendErrorReply(replySubj, responseKey string, respCodec wire.Codec, code, message string) {
	if respCodec != nil && respCodec.Name() == wire.CodecProtobufV2 {
		a.sendTypedReply(replySubj, responseKey, respCodec, &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Error: &agentbusv2.BusError{
				Code:    code,
				Message: message,
			},
		})
		return
	}
	a.sendReply(replySubj, responseKey, map[string]any{
		"v": 1,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (a *Authority) sendTypedReply(replySubj, responseKey string, respCodec wire.Codec, resp *agentbusv2.AuthorityRPCResponse) {
	if a.js.Conn.IsClosed() || resp == nil {
		return
	}
	if respCodec == nil {
		respCodec = wire.CodecTypes[wire.CodecProtobufV2]
	}
	resp.WireVersion = respCodec.WireVersion()
	innerBytes, err := respCodec.MarshalRPCResponse(resp)
	if err != nil {
		return
	}
	outBytes := innerBytes
	if responseKey != "" {
		sf, sealErr := wire.SealFrame(a.curve, responseKey, innerBytes)
		if sealErr != nil {
			fallback := &agentbusv2.AuthorityRPCResponse{
				WireVersion: respCodec.WireVersion(),
				Error: &agentbusv2.BusError{
					Code:    "bad_response_key",
					Message: "Invalid NATS session response key",
				},
			}
			if fbBytes, mErr := respCodec.MarshalRPCResponse(fallback); mErr == nil {
				_ = a.js.Conn.PublishMsg(&nats.Msg{
					Subject: replySubj,
					Data:    fbBytes,
					Header: nats.Header{
						wire.HeaderContentType: []string{respCodec.ContentType()},
					},
				})
			}
			return
		}
		sf.WireVersion = respCodec.WireVersion()
		outer := &agentbusv2.AuthorityRPCResponse{
			WireVersion: respCodec.WireVersion(),
			Sealed:      sf,
		}
		outBytes, err = respCodec.MarshalRPCResponse(outer)
		if err != nil {
			return
		}
	}
	_ = a.js.Conn.PublishMsg(&nats.Msg{
		Subject: replySubj,
		Data:    outBytes,
		Header: nats.Header{
			wire.HeaderContentType: []string{respCodec.ContentType()},
		},
	})
}

func (a *Authority) sendReply(replySubj, responseKey string, payload map[string]any) {
	if a.js.Conn.IsClosed() {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	jsonHeader := nats.Header{
		wire.HeaderContentType: []string{wire.ContentTypeJSONV1},
	}
	if responseKey != "" {
		sealed, sealErr := crypto.CurveSeal(a.curve, raw, responseKey)
		if sealErr != nil {
			fallback, _ := json.Marshal(map[string]any{
				"v":     1,
				"error": map[string]any{"code": "bad_response_key", "message": "Invalid NATS session response key"},
			})
			_ = a.js.Conn.PublishMsg(&nats.Msg{Subject: replySubj, Data: fallback, Header: jsonHeader})
			return
		}
		env, _ := json.Marshal(map[string]any{
			"v":            1,
			"response_key": a.curvePub,
			"sealed":       base64.StdEncoding.EncodeToString(sealed),
		})
		_ = a.js.Conn.PublishMsg(&nats.Msg{Subject: replySubj, Data: env, Header: jsonHeader})
		return
	}
	_ = a.js.Conn.PublishMsg(&nats.Msg{Subject: replySubj, Data: raw, Header: jsonHeader})
}

func (a *Authority) dispatchProto(ctx context.Context, actor, op string, req *agentbusv2.AuthorityRPCRequest) (*agentbusv2.AuthorityRPCResponse, error) {
	switch op {
	case "health":
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_Health{
				Health: &agentbusv2.HealthResponse{
					Ok:              true,
					Namespace:       a.paths.Namespace,
					WireCodecs:      []string{wire.CodecJSONV1, wire.CodecProtobufV2},
					ActiveWireCodec: a.activePublishCodec(ctx).Name(),
				},
			},
		}, nil

	case "tail":
		a.mu.RLock()
		cur := natsutil.CursorFor(a.lastSeq)
		a.mu.RUnlock()
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_Tail{
				Tail: &agentbusv2.TailResponse{Cursor: cur},
			},
		}, nil

	case "history":
		h := req.GetHistory()
		var address, box, since, thread string
		var limit int
		var room *string
		var beforeSeq, afterSeq uint64
		if h != nil {
			address = h.Address
			box = h.Box
			since = h.Since
			limit = int(h.Limit)
			thread = h.Thread
			room = h.Room
			beforeSeq = h.BeforeSeq
			afterSeq = h.AfterSeq
		}
		if box == "room" || (room != nil && *room != "" && (beforeSeq > 0 || afterSeq > 0)) {
			roomName := ""
			if room != nil {
				roomName = *room
			}
			page, err := a.execRoomHistory(actor, adapters.RoomHistoryQuery{
				Room:      roomName,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
				Limit:     limit,
			})
			if err != nil {
				return nil, err
			}
			pbRows := make([]*agentbusv2.HistoryRow, 0, len(page.Rows))
			for _, r := range page.Rows {
				pbRows = append(pbRows, &agentbusv2.HistoryRow{
					Seq:      r.Seq,
					Cursor:   r.Cursor,
					Envelope: wire.EnvelopeToProto(r.Envelope),
				})
			}
			nextCursor := ""
			if afterSeq > 0 && beforeSeq == 0 && page.NextAfter > 0 {
				nextCursor = natsutil.CursorFor(page.NextAfter)
			} else if page.NextBefore > 0 {
				nextCursor = natsutil.CursorFor(page.NextBefore)
			}
			return &agentbusv2.AuthorityRPCResponse{
				WireVersion: 2,
				Result: &agentbusv2.AuthorityRPCResponse_History{
					History: &agentbusv2.HistoryResponse{
						Rows:              pbRows,
						NextCursor:        nextCursor,
						HasMore:           page.HasMore,
						ArchivedBeforeSeq: page.ArchivedBefore,
					},
				},
			}, nil
		}
		rows, more, nextCursor, err := a.execHistory(actor, address, box, since, limit, thread, room)
		if err != nil {
			return nil, err
		}
		pbRows := make([]*agentbusv2.HistoryRow, 0, len(rows))
		for _, r := range rows {
			pbRows = append(pbRows, &agentbusv2.HistoryRow{
				Seq:      r.seq,
				Cursor:   r.cursor,
				Envelope: wire.EnvelopeToProto(r.envelope),
			})
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_History{
				History: &agentbusv2.HistoryResponse{
					Rows:       pbRows,
					NextCursor: nextCursor,
					HasMore:    more,
				},
			},
		}, nil

	case "send":
		s := req.GetSend()
		if s == nil || s.Envelope == nil {
			return nil, errors.New("invalid_envelope", "malformed envelope")
		}
		env := wire.EnvelopeFromProto(s.Envelope)
		if env == nil {
			return nil, errors.New("invalid_envelope", "malformed envelope")
		}
		hasRecips := s.HasRecipients || len(s.Recipients) > 0 || (env.Room != nil && env.To == *env.Room)
		recips := slices.Clone(s.Recipients)
		rcp, seq, cursor, err := a.execSend(ctx, actor, *env, recips, hasRecips, s.System)
		if err != nil {
			return nil, err
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_Send{
				Send: &agentbusv2.SendResponse{
					Id:        rcp.ID,
					Seq:       seq,
					Cursor:    cursor,
					Delivered: rcp.Delivered,
					Duplicate: rcp.Duplicate,
					Ref:       rcp.Ref,
				},
			},
		}, nil

	case "create":
		cr := req.GetCreateRoom()
		if cr == nil {
			return nil, errors.New("bad_room_name", "invalid room name ")
		}
		var replayOnJoin *int
		if cr.ReplayOnJoin != nil {
			v := int(*cr.ReplayOnJoin)
			replayOnJoin = &v
		}
		res, err := a.execCreateRoom(ctx, actor, cr.Name, cr.Purpose, cr.Subject, cr.Private, cr.Refs, replayOnJoin)
		if err != nil {
			return nil, err
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_CreateRoom{
				CreateRoom: &agentbusv2.CreateRoomResponse{
					Room:    wire.RoomToProto(res.Room),
					Created: res.Created,
				},
			},
		}, nil

	case "update":
		upd := req.GetUpdateRoom()
		if upd == nil {
			return nil, errors.New("no_room", "no room ")
		}
		var replayOnJoin *int
		if upd.ReplayOnJoin != nil {
			v := int(*upd.ReplayOnJoin)
			replayOnJoin = &v
		}
		rm, err := a.execUpdateRoom(ctx, actor, upd.Name, upd.Purpose, upd.ClearSubject, upd.Subject, upd.ReplaceRefs, upd.Refs, replayOnJoin)
		if err != nil {
			return nil, err
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_UpdateRoom{
				UpdateRoom: &agentbusv2.UpdateRoomResponse{
					Room: wire.RoomToProto(rm),
				},
			},
		}, nil

	case "invite":
		inv := req.GetInvite()
		if inv == nil {
			return nil, errors.New("no_room", "no room ")
		}
		outcomes, err := a.execInvite(ctx, actor, inv.Room, inv.Targets)
		if err != nil {
			return nil, err
		}
		pbInv := &agentbusv2.InviteResponse{Room: inv.Room}
		for _, o := range outcomes {
			if o.Status == "invited" {
				pbInv.Invited = append(pbInv.Invited, o.Address)
			} else {
				pbInv.Failed = append(pbInv.Failed, &agentbusv2.InviteFailure{
					Target: o.Address,
					Reason: o.Status,
				})
			}
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result:      &agentbusv2.AuthorityRPCResponse_Invite{Invite: pbInv},
		}, nil

	case "join":
		ra := req.GetJoinRoom()
		roomName := ""
		replayLast := 0
		if ra != nil {
			roomName = ra.Room
			replayLast = int(ra.ReplayLast)
		}
		jres, err := a.execJoin(ctx, actor, roomName, replayLast)
		if err != nil {
			return nil, err
		}
		pbReplayed := make([]*agentbusv2.HistoryRow, 0, len(jres.Replayed))
		for _, r := range jres.Replayed {
			pbReplayed = append(pbReplayed, &agentbusv2.HistoryRow{
				Seq:      r.Seq,
				Cursor:   r.Cursor,
				Envelope: wire.EnvelopeToProto(r.Envelope),
			})
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_JoinRoom{
				JoinRoom: &agentbusv2.RoomActionResponse{
					Room:     wire.RoomToProto(jres.Room),
					Status:   "member",
					Replayed: pbReplayed,
				},
			},
		}, nil

	case "leave":
		ra := req.GetLeaveRoom()
		roomName := ""
		if ra != nil {
			roomName = ra.Room
		}
		rm, err := a.execLeave(ctx, actor, roomName)
		if err != nil {
			return nil, err
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_LeaveRoom{
				LeaveRoom: &agentbusv2.RoomActionResponse{
					Room:   wire.RoomToProto(rm),
					Status: "left",
				},
			},
		}, nil

	case "archive":
		ra := req.GetArchiveRoom()
		roomName := ""
		if ra != nil {
			roomName = ra.Room
		}
		rm, err := a.execArchive(ctx, actor, roomName)
		if err != nil {
			return nil, err
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_ArchiveRoom{
				ArchiveRoom: &agentbusv2.RoomActionResponse{
					Room:   wire.RoomToProto(rm),
					Status: "archived",
				},
			},
		}, nil

	case "members":
		mr := req.GetMembers()
		roomName := ""
		if mr != nil {
			roomName = mr.Room
		}
		members, err := a.execMembers(actor, roomName)
		if err != nil {
			return nil, err
		}
		pbMembers := make([]*agentbusv2.RoomMember, 0, len(members))
		for _, m := range members {
			pbMembers = append(pbMembers, &agentbusv2.RoomMember{
				Address: m.Address,
				Status:  m.Status,
				At:      m.At,
			})
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_Members{
				Members: &agentbusv2.MembersResponse{
					Room:    roomName,
					Members: pbMembers,
				},
			},
		}, nil

	case "lookup":
		lk := req.GetLookup()
		roomName := ""
		if lk != nil {
			roomName = lk.Name
		}
		rm := a.execLookup(actor, roomName)
		if rm == nil {
			return &agentbusv2.AuthorityRPCResponse{
				WireVersion: 2,
				Result: &agentbusv2.AuthorityRPCResponse_Lookup{
					Lookup: &agentbusv2.LookupResponse{Found: false},
				},
			}, nil
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_Lookup{
				Lookup: &agentbusv2.LookupResponse{
					Room:  wire.RoomToProto(*rm),
					Found: true,
				},
			},
		}, nil

	case "list":
		lr := req.GetListRooms()
		state := ""
		if lr != nil {
			state = lr.State
		}
		rooms := a.execList(actor, state)
		pbRooms := make([]*agentbusv2.Room, 0, len(rooms))
		for _, rm := range rooms {
			pbRooms = append(pbRooms, wire.RoomToProto(rm))
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_ListRooms{
				ListRooms: &agentbusv2.ListRoomsResponse{Rooms: pbRooms},
			},
		}, nil

	case "archived_history":
		ah := req.GetArchivedHistory()
		var roomName, logID string
		var beforeSeq, afterSeq uint64
		var limit int
		if ah != nil {
			roomName = ah.Room
			logID = ah.Log
			beforeSeq = ah.BeforeSeq
			afterSeq = ah.AfterSeq
			limit = int(ah.Limit)
		}
		page, err := a.execArchivedHistory(ctx, actor, adapters.ArchivedRoomHistoryQuery{
			Room:      roomName,
			Log:       logID,
			BeforeSeq: beforeSeq,
			AfterSeq:  afterSeq,
			Limit:     limit,
		})
		if err != nil {
			return nil, err
		}
		pbRows := make([]*agentbusv2.HistoryRow, 0, len(page.Rows))
		for _, r := range page.Rows {
			pbRows = append(pbRows, &agentbusv2.HistoryRow{
				Seq:      r.Seq,
				Cursor:   r.Cursor,
				Envelope: wire.EnvelopeToProto(r.Envelope),
			})
		}
		nextCursor := ""
		if afterSeq > 0 && beforeSeq == 0 && page.NextAfter > 0 {
			nextCursor = natsutil.CursorFor(page.NextAfter)
		} else if page.NextBefore > 0 {
			nextCursor = natsutil.CursorFor(page.NextBefore)
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_History{
				History: &agentbusv2.HistoryResponse{
					Rows:       pbRows,
					NextCursor: nextCursor,
					HasMore:    page.HasMore,
				},
			},
		}, nil

	case "protocol_barrier":
		rev, seq, activeCodec, err := a.execProtocolBarrier(ctx)
		if err != nil {
			return nil, err
		}
		return &agentbusv2.AuthorityRPCResponse{
			WireVersion: 2,
			Result: &agentbusv2.AuthorityRPCResponse_ProtocolBarrier{
				ProtocolBarrier: &agentbusv2.ProtocolBarrierResponse{
					Ok:              true,
					Revision:        rev,
					Sequence:        uint64(seq),
					ActiveWireCodec: activeCodec,
				},
			},
		}, nil

	default:
		return nil, errors.New("usage", fmt.Sprintf("unknown authority RPC op %q", op))
	}
}

func (a *Authority) dispatch(ctx context.Context, actor, op string, input map[string]any) (any, error) {
	if input == nil {
		input = map[string]any{}
	}
	switch op {
	case "health":
		return map[string]any{
			"ok":                true,
			"namespace":         a.paths.Namespace,
			"wire_codecs":       []string{wire.CodecJSONV1, wire.CodecProtobufV2},
			"active_wire_codec": a.activePublishCodec(ctx).Name(),
		}, nil
	case "tail":
		a.mu.RLock()
		cur := natsutil.CursorFor(a.lastSeq)
		a.mu.RUnlock()
		return cur, nil
	case "history":
		return a.opHistory(actor, input)
	case "archived_history":
		return a.opArchivedHistory(ctx, actor, input)
	case "send":
		return a.opSend(ctx, actor, input)
	case "create":
		return a.opCreateRoom(ctx, actor, input)
	case "update":
		return a.opUpdateRoom(ctx, actor, input)
	case "invite":
		return a.opInvite(ctx, actor, input)
	case "join":
		return a.opJoin(ctx, actor, input)
	case "leave":
		return a.opLeave(ctx, actor, input)
	case "archive":
		return a.opArchive(ctx, actor, input)
	case "members":
		return a.opMembers(actor, input)
	case "lookup":
		return a.opLookup(actor, input)
	case "list":
		return a.opList(actor, input)
	case "protocol_barrier":
		return a.opProtocolBarrier(ctx)
	default:
		return nil, errors.New("usage", fmt.Sprintf("unknown authority RPC op %q", op))
	}
}

func (a *Authority) execProtocolBarrier(ctx context.Context) (string, int, string, error) {
	if a.protoRT == nil {
		return "", 0, a.activePublishCodec(ctx).Name(), nil
	}
	head, err := a.protoRT.Reload(ctx)
	if err != nil {
		return "", 0, "", err
	}
	a.mu.RLock()
	prev := a.lastProtoID
	a.mu.RUnlock()

	if reg := a.protoRT.Registry(); reg != nil {
		staged, sErr := reg.Staged(ctx)
		if sErr != nil {
			return "", 0, "", sErr
		}
		if staged != nil && staged.Bundle != nil {
			wc := strings.ToLower(strings.TrimSpace(staged.Bundle.WireCodec))
			if wc != "" && wc != wire.CodecAuto && wc != wire.CodecJSONV1 && wc != wire.CodecProtobufV2 {
				return "", 0, "", errors.New("protocol_unsupported", fmt.Sprintf("authority does not support staged wire_codec %q", staged.Bundle.WireCodec))
			}
			targetCodec := a.activePublishCodec(ctx).Name()
			if wc == wire.CodecJSONV1 || wc == wire.CodecProtobufV2 {
				targetCodec = wc
			}
			if staged.Sequence > 0 && prev != staged.Revision {
				_, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
					Body: &agentbusv2.BackboneEvent_ProtocolBarrier{
						ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{
							Previous: prev,
							Ref: &agentbusv2.ProtocolRef{
								Id:       staged.Bundle.ID,
								Sequence: uint64(staged.Sequence),
								Revision: staged.Revision,
								Digest:   staged.Digest,
							},
						},
					},
				})
				if err != nil {
					return "", 0, "", err
				}
			}
			return staged.Revision, staged.Sequence, targetCodec, nil
		}
	}

	if head.Sequence > 0 && prev != head.Revision {
		_, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Body: &agentbusv2.BackboneEvent_ProtocolBarrier{
				ProtocolBarrier: &agentbusv2.ProtocolBarrierEvent{
					Previous: prev,
					Ref: &agentbusv2.ProtocolRef{
						Id:       head.Bundle.ID,
						Sequence: uint64(head.Sequence),
						Revision: head.Revision,
						Digest:   head.Digest,
					},
				},
			},
		})
		if err != nil {
			return "", 0, "", err
		}
	}
	return head.Revision, head.Sequence, a.activePublishCodec(ctx).Name(), nil
}

func (a *Authority) opProtocolBarrier(ctx context.Context) (any, error) {
	rev, seq, activeCodec, err := a.execProtocolBarrier(ctx)
	if err != nil {
		return nil, err
	}
	if a.protoRT == nil {
		return map[string]any{
			"ok":                true,
			"active_wire_codec": activeCodec,
		}, nil
	}
	return map[string]any{
		"ok":                true,
		"revision":          rev,
		"sequence":          seq,
		"active_wire_codec": activeCodec,
	}, nil
}

func (a *Authority) execHistory(actor, address, box, sinceStr string, limit int, threadFilter string, roomFilter *string) ([]storedRow, bool, string, error) {
	if address != "" && address != actor {
		return nil, false, "", errors.New("forbidden", "a connection can read only its own mailbox")
	}
	since := uint64(0)
	if sinceStr != "" {
		n, ok := natsutil.ParseCursor(sinceStr)
		if !ok {
			return nil, false, "", errors.New("bad_cursor", "invalid history cursor")
		}
		since = n
	}
	if limit <= 0 || limit > PageSize {
		limit = PageSize
	}

	a.mu.RLock()
	var rows []storedRow
	if box == "outbox" {
		rows = a.outboxes[actor]
	} else {
		rows = a.inboxes[actor]
	}
	chosen := make([]storedRow, 0, limit+1)
	// Rows are appended in journal sequence order, with gaps for other
	// mailboxes. Resume after the last seen sequence even if it is absent.
	start := sort.Search(len(rows), func(i int) bool { return rows[i].seq > since })
	for _, r := range rows[start:] {
		if threadFilter != "" && r.envelope.Thread != threadFilter {
			continue
		}
		if roomFilter != nil && (r.envelope.Room == nil || *r.envelope.Room != *roomFilter) {
			continue
		}
		chosen = append(chosen, r)
		if len(chosen) > limit {
			break
		}
	}
	a.mu.RUnlock()

	more := len(chosen) > limit
	if more {
		chosen = chosen[:limit]
	}
	nextCursor := ""
	if len(chosen) > 0 {
		nextCursor = chosen[len(chosen)-1].cursor
	}
	return chosen, more, nextCursor, nil
}

func (a *Authority) execRoomHistory(actor string, q adapters.RoomHistoryQuery) (adapters.RoomHistoryPage, error) {
	if strings.TrimSpace(q.Room) == "" {
		return adapters.RoomHistoryPage{}, errors.New("bad_room_name", "room name is required")
	}
	a.mu.RLock()
	ent := a.rooms[q.Room]
	if ent == nil {
		a.mu.RUnlock()
		return adapters.RoomHistoryPage{}, errors.New("no_room", "no room "+q.Room)
	}
	isMember := ent.members[actor].Status == "member" || a.isAdmin(actor)
	if !isMember {
		isPriv := ent.room.Private
		a.mu.RUnlock()
		if isPriv {
			return adapters.RoomHistoryPage{}, errors.New("no_room", "no room "+q.Room)
		}
		return adapters.RoomHistoryPage{}, errors.New("not_member", actor+" is not a member of "+q.Room)
	}
	raw := a.roomLogs[q.Room]
	rows := make([]adapters.HistoryRow, len(raw))
	for i, r := range raw {
		rows[i] = adapters.HistoryRow{Seq: r.seq, Cursor: r.cursor, Envelope: r.envelope}
	}
	archivedBefore := a.roomArchivedBefore[q.Room]
	a.mu.RUnlock()

	return adapters.SliceRoomHistory(q.Room, rows, q, archivedBefore), nil
}

func scrubArchiveError(err error) error {
	if err == nil {
		return nil
	}
	if be, ok := errors.AsBusError(err); ok {
		return errors.New(be.Code, secrets.ScrubText(be.Message))
	}
	return errors.New("storage_unavailable", secrets.ScrubText(err.Error()))
}

func (a *Authority) execArchivedHistory(ctx context.Context, actor string, q adapters.ArchivedRoomHistoryQuery) (adapters.RoomHistoryPage, error) {
	room := strings.TrimSpace(q.Room)
	if room == "" {
		return adapters.RoomHistoryPage{}, errors.New("bad_room_name", "room name is required")
	}
	if a.opts.RoomArchive == nil {
		return adapters.RoomHistoryPage{}, errors.New("archive_not_configured", "room archiving is not configured on this authority")
	}
	_, store, ok := a.opts.RoomArchive.For(room)
	if !ok || store == nil {
		return adapters.RoomHistoryPage{}, errors.New("archive_not_configured", "no rooms.archive rule matches "+room)
	}
	rec, err := roomarchive.Load(ctx, store, a.paths.Namespace, room, strings.TrimSpace(q.Log))
	if err != nil {
		return adapters.RoomHistoryPage{}, scrubArchiveError(err)
	}

	a.mu.RLock()
	principal := a.bindings[actor]
	isAdmin := a.isAdmin(actor) || (principal != "" && a.isAdmin(principal))
	a.mu.RUnlock()

	authorized := isAdmin
	if !authorized {
		for _, m := range rec.Members {
			if m.Status == "invited" {
				continue
			}
			if m.Address == actor || (principal != "" && m.Address == principal) {
				authorized = true
				break
			}
		}
	}
	if !authorized {
		return adapters.RoomHistoryPage{}, errors.New("not_member", actor+" is not a member of "+room)
	}

	rows := make([]adapters.HistoryRow, 0, len(rec.Messages))
	for _, m := range rec.Messages {
		if m.Envelope == nil {
			continue
		}
		rows = append(rows, adapters.HistoryRow{
			Seq:      m.Seq,
			Cursor:   natsutil.CursorFor(m.Seq),
			Envelope: m.Envelope,
		})
	}
	slices.SortFunc(rows, func(x, y adapters.HistoryRow) int {
		if x.Seq < y.Seq {
			return -1
		}
		if x.Seq > y.Seq {
			return 1
		}
		return 0
	})
	return adapters.SliceRoomHistory(room, rows, adapters.RoomHistoryQuery{
		Room:      room,
		BeforeSeq: q.BeforeSeq,
		AfterSeq:  q.AfterSeq,
		Limit:     q.Limit,
	}, 0), nil
}

func (a *Authority) opArchivedHistory(ctx context.Context, actor string, input map[string]any) (any, error) {
	room, _ := input["room"].(string)
	if room == "" {
		room, _ = input["name"].(string)
	}
	logID, _ := input["log"].(string)
	var beforeSeq, afterSeq uint64
	if v, ok := input["before_seq"].(float64); ok && v > 0 {
		beforeSeq = uint64(v)
	}
	if v, ok := input["after_seq"].(float64); ok && v > 0 {
		afterSeq = uint64(v)
	}
	limit := 0
	if lv, ok := input["limit"].(float64); ok && int(lv) > 0 {
		limit = int(lv)
	}
	page, err := a.execArchivedHistory(ctx, actor, adapters.ArchivedRoomHistoryQuery{
		Room:      room,
		Log:       logID,
		BeforeSeq: beforeSeq,
		AfterSeq:  afterSeq,
		Limit:     limit,
	})
	if err != nil {
		return nil, err
	}
	chosen := make([]map[string]any, 0, len(page.Rows))
	for _, r := range page.Rows {
		chosen = append(chosen, map[string]any{
			"seq":      r.Seq,
			"cursor":   r.Cursor,
			"envelope": r.Envelope,
		})
	}
	return map[string]any{
		"messages": chosen,
		"more":     page.HasMore,
	}, nil
}

func (a *Authority) opHistory(actor string, input map[string]any) (any, error) {
	addr, _ := input["address"].(string)
	box, _ := input["box"].(string)
	sinceStr, _ := input["since"].(string)
	limit := PageSize
	if lv, ok := input["limit"].(float64); ok && int(lv) > 0 && int(lv) < limit {
		limit = int(lv)
	}
	threadFilter, _ := input["thread"].(string)
	var roomFilter *string
	if r, has := input["room"]; has && r != nil {
		rs, _ := r.(string)
		roomFilter = &rs
	}
	var beforeSeq, afterSeq uint64
	if v, ok := input["before_seq"].(float64); ok && v > 0 {
		beforeSeq = uint64(v)
	}
	if v, ok := input["after_seq"].(float64); ok && v > 0 {
		afterSeq = uint64(v)
	}
	if box == "room" || (roomFilter != nil && *roomFilter != "" && (beforeSeq > 0 || afterSeq > 0)) {
		roomName := ""
		if roomFilter != nil {
			roomName = *roomFilter
		}
		qLimit := 0
		if lv, ok := input["limit"].(float64); ok && int(lv) > 0 {
			qLimit = int(lv)
		}
		page, err := a.execRoomHistory(actor, adapters.RoomHistoryQuery{
			Room:      roomName,
			BeforeSeq: beforeSeq,
			AfterSeq:  afterSeq,
			Limit:     qLimit,
		})
		if err != nil {
			return nil, err
		}
		chosen := make([]map[string]any, 0, len(page.Rows))
		for _, r := range page.Rows {
			chosen = append(chosen, map[string]any{
				"seq":      r.Seq,
				"cursor":   r.Cursor,
				"envelope": r.Envelope,
			})
		}
		out := map[string]any{
			"messages": chosen,
			"more":     page.HasMore,
		}
		if page.ArchivedBefore > 0 {
			out["archived_before_seq"] = page.ArchivedBefore
		}
		return out, nil
	}
	rows, more, _, err := a.execHistory(actor, addr, box, sinceStr, limit, threadFilter, roomFilter)
	if err != nil {
		return nil, err
	}
	chosen := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		chosen = append(chosen, map[string]any{
			"cursor":   r.cursor,
			"envelope": r.envelope,
		})
	}
	return map[string]any{"messages": chosen, "more": more}, nil
}

func (a *Authority) execSend(ctx context.Context, actor string, env envelope.Envelope, recipients []string, hasRecipients, system bool) (adapters.SendReceipt, uint64, string, error) {
	admitCtx, cancelAdmission := admissionContext(ctx)
	defer cancelAdmission()
	if env.Refs == nil {
		env.Refs = []string{}
	}
	if env.Via == nil {
		env.Via = []string{}
	}
	if err := envelope.Validate(&env); err != nil {
		return adapters.SendReceipt{}, 0, "", err
	}
	attention, err := envelope.ParseAttention(&env)
	if err != nil {
		return adapters.SendReceipt{}, 0, "", err
	}
	if len(attention.Mentions) > 0 {
		if system {
			return adapters.SendReceipt{}, 0, "", errors.New("not_allowed", "system posts cannot request personal attention")
		}
		if !identity.VerifyDirectoryEnvelope(admitCtx, a.dir, &env) {
			return adapters.SendReceipt{}, 0, "", errors.New("bad_signature", "invalid room mention signature")
		}
		for _, address := range attention.Mentions {
			if !slices.Contains(recipients, address) {
				return adapters.SendReceipt{}, 0, "", errors.New("not_member", "mention recipient outside the room audience")
			}
		}
	}
	if env.From != actor {
		return adapters.SendReceipt{}, 0, "", errors.New("identity", fmt.Sprintf("connection is bound to %s, not %s", actor, env.From))
	}
	dlpConsumer := spi.NewPolicyGuardConsumer(spi.NewContainer(spi.ContainerOptions{Env: a.opts.Env, Caller: "agent-bus/authority"}))
	if err := dlpConsumer.AdmitMessage(admitCtx, spi.MessageFields{Subject: env.Subject, Body: env.Body, Refs: env.Refs}); err != nil {
		return adapters.SendReceipt{}, 0, "", err
	}
	if a.plainLang.Mode == plainenglish.ModeEnforce {
		isOperator := false
		if a.dir != nil && env.SessionAuth != nil && env.SessionAuth.ID != "" {
			isOperator = identity.IsOperatorSession(admitCtx, a.dir, env.SessionAuth.ID)
		}
		if plainenglish.ShouldEnforce(env.Marker, system, markers.IsEnroll(env.Marker), isOperator) {
			if plRes := plainenglish.CheckWithSPI(admitCtx, a.opts.Env, env.Subject, env.Body, a.plainLang); !plRes.OK {
				return adapters.SendReceipt{}, 0, "", errors.New("plain_language_violation", plRes.FormatError())
			}
		}
	}
	if a.protoRT != nil {
		if _, err := a.protoRT.Admit(admitCtx, &env); err != nil {
			return adapters.SendReceipt{}, 0, "", err
		}
	}

	var targets []string
	if hasRecipients {
		targets = make([]string, 0, len(recipients))
		for _, rs := range recipients {
			if rs != "" {
				targets = append(targets, rs)
			}
		}
	} else {
		targets = []string{env.To}
	}

	a.mu.RLock()
	if env.Room != nil {
		ent := a.rooms[*env.Room]
		if ent == nil {
			a.mu.RUnlock()
			return adapters.SendReceipt{}, 0, "", errors.New("no_room", "no room "+*env.Room)
		}
		if !system {
			if ent.room.State != "open" {
				a.mu.RUnlock()
				return adapters.SendReceipt{}, 0, "", errors.New("room_archived", "the room is archived")
			}
			if ent.members[actor].Status != "member" {
				a.mu.RUnlock()
				return adapters.SendReceipt{}, 0, "", errors.New("not_member", "sender is not a room member")
			}
		}
		for _, t := range targets {
			st := ent.members[t].Status
			isInvite := system && env.Marker == "INVITE" && st == "invited"
			if (env.To != ent.room.Name && t != env.To) || (st != "member" && !isInvite) {
				a.mu.RUnlock()
				return adapters.SendReceipt{}, 0, "", errors.New("not_member", "a recipient is not eligible for this room")
			}
		}
	}
	_, duplicate := a.seenIDs[env.ID]
	a.mu.RUnlock()

	var seq uint64
	var cursor string
	if !duplicate {
		if err := admissionExpired(admitCtx); err != nil {
			return adapters.SendReceipt{}, 0, "", err
		}
		if !slices.Contains(env.Via, "nats") {
			env.Via = append(env.Via, "nats")
		}
		var err error
		seq, err = a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Ts: env.TS,
			Body: &agentbusv2.BackboneEvent_Post{
				Post: &agentbusv2.PostEvent{
					Envelope: wire.EnvelopeToProto(&env),
					Targets:  slices.Clone(targets),
				},
			},
		})
		if err != nil {
			return adapters.SendReceipt{}, 0, "", err
		}
		cursor = natsutil.CursorFor(seq)
		a.mu.RLock()
		wakeSet := map[string]struct{}{}
		for _, t := range targets {
			w := t
			if p, ok := a.bindings[t]; ok && p != "" {
				w = p
			}
			wakeSet[w] = struct{}{}
		}
		a.mu.RUnlock()
		for w := range wakeSet {
			_ = a.js.Conn.Publish(a.paths.Wake+natsutil.AgentToken(w), []byte(env.ID))
		}
		_ = a.js.Conn.Flush()
	}

	return adapters.SendReceipt{
		Adapter:   "nats",
		ID:        env.ID,
		Ref:       fmt.Sprintf("nats:%s/%s", a.paths.Namespace, env.ID),
		Duplicate: duplicate,
		Delivered: targets,
	}, seq, cursor, nil
}

func (a *Authority) opSend(ctx context.Context, actor string, input map[string]any) (any, error) {
	envBytes, err := json.Marshal(input["envelope"])
	if err != nil {
		return nil, errors.New("invalid_envelope", "malformed envelope")
	}
	var env envelope.Envelope
	if err := json.Unmarshal(envBytes, &env); err != nil {
		return nil, errors.New("invalid_envelope", "malformed envelope JSON")
	}
	system, _ := input["system"].(bool)
	var targets []string
	recipsRaw, hasRecips := input["recipients"].([]any)
	if hasRecips {
		targets = make([]string, 0, len(recipsRaw))
		for _, r := range recipsRaw {
			if rs, ok := r.(string); ok && rs != "" {
				targets = append(targets, rs)
			}
		}
	}
	rcp, _, _, err := a.execSend(ctx, actor, env, targets, hasRecips, system)
	if err != nil {
		return nil, err
	}
	return rcp, nil
}

func (a *Authority) execCreateRoom(ctx context.Context, actor, name, purpose string, subject *string, priv bool, refs []string, replayOnJoin *int) (adapters.CreateRoomResult, error) {
	if !envelope.RoomRe.MatchString(name) {
		return adapters.CreateRoomResult{}, errors.New("bad_room_name", "invalid room name "+name)
	}
	cleanRefs, err := envelope.ValidateRefs(refs)
	if err != nil {
		return adapters.CreateRoomResult{}, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
	}

	a.mu.RLock()
	ex := a.rooms[name]
	var exRoom adapters.Room
	var exPrivDeny bool
	if ex != nil {
		exRoom = ex.room
		if ex.room.Private && ex.members[actor].Status != "member" && !a.isAdmin(actor) {
			exPrivDeny = true
		}
	}
	a.mu.RUnlock()
	if ex != nil {
		if exPrivDeny {
			return adapters.CreateRoomResult{}, errors.New("room_conflict", fmt.Sprintf("room %s already exists", name))
		}
		return adapters.CreateRoomResult{Room: exRoom, Created: false}, nil
	}

	var subPtr *string
	if subject != nil && *subject != "" {
		s := *subject
		subPtr = &s
	}
	effectiveReplay := adapters.DefaultReplayOnJoin(priv, a.opts.MaxReplayOnJoin)
	if replayOnJoin != nil {
		effectiveReplay = adapters.ClampReplayOnJoin(*replayOnJoin, a.opts.MaxReplayOnJoin)
	}
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	rm := adapters.Room{
		ID:           name,
		Name:         name,
		Purpose:      purpose,
		Subject:      subPtr,
		Private:      priv,
		Owner:        actor,
		State:        "open",
		CreatedAt:    nowISO,
		Address:      fmt.Sprintf("nats:%s/%s", a.paths.Namespace, name),
		Refs:         cleanRefs,
		ReplayOnJoin: effectiveReplay,
	}
	if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
		Ts: nowISO,
		Body: &agentbusv2.BackboneEvent_CreateRoom{
			CreateRoom: &agentbusv2.CreateRoomEvent{
				Room: wire.RoomToProto(rm),
			},
		},
	}); err != nil {
		return adapters.CreateRoomResult{}, err
	}
	return adapters.CreateRoomResult{Room: rm, Created: true}, nil
}

func (a *Authority) opCreateRoom(ctx context.Context, actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	var refs []string
	if rawRefs, ok := input["refs"].([]any); ok {
		for _, r := range rawRefs {
			if rs, ok := r.(string); ok {
				refs = append(refs, rs)
			}
		}
	}
	purpose, _ := input["purpose"].(string)
	var subject *string
	if s, ok := input["subject"].(string); ok && s != "" {
		subject = &s
	}
	priv, _ := input["private"].(bool)
	var replayOnJoin *int
	if rv, ok := input["replay_on_join"].(float64); ok {
		v := int(rv)
		replayOnJoin = &v
	}
	return a.execCreateRoom(ctx, actor, name, purpose, subject, priv, refs, replayOnJoin)
}

func (a *Authority) isAdmin(actor string) bool {
	_, ok := a.admins[actor]
	return ok
}

func (a *Authority) execUpdateRoom(ctx context.Context, actor, name string, purpose *string, clearSubject bool, subject *string, replaceRefs bool, refs []string, replayOnJoin *int) (adapters.Room, error) {
	a.mu.RLock()
	ent := a.rooms[name]
	a.mu.RUnlock()
	if ent == nil {
		return adapters.Room{}, errors.New("no_room", "no room "+name)
	}
	if ent.room.State != "open" {
		return adapters.Room{}, errors.New("room_archived", "the room is archived")
	}
	if ent.room.Owner != actor && !a.isAdmin(actor) {
		return adapters.Room{}, errors.New("forbidden", "only the owner or an admin may update "+name)
	}

	pbChanges := &agentbusv2.RoomUpdateChanges{}
	if purpose != nil {
		p := *purpose
		pbChanges.Purpose = &p
	}
	if clearSubject {
		pbChanges.ClearSubject = true
	} else if subject != nil {
		s := *subject
		pbChanges.Subject = &s
	}
	if replaceRefs {
		cleanRefs, err := envelope.ValidateRefs(refs)
		if err != nil {
			return adapters.Room{}, errors.New("bad_room_refs", "refs must be a list of links with no whitespace")
		}
		pbChanges.ReplaceRefs = true
		pbChanges.Refs = cleanRefs
	}
	if replayOnJoin != nil {
		clamped := uint32(adapters.ClampReplayOnJoin(*replayOnJoin, a.opts.MaxReplayOnJoin))
		pbChanges.ReplayOnJoin = &clamped
	}
	if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
		Body: &agentbusv2.BackboneEvent_UpdateRoom{
			UpdateRoom: &agentbusv2.UpdateRoomEvent{
				Name:    name,
				Changes: pbChanges,
			},
		},
	}); err != nil {
		return adapters.Room{}, err
	}
	a.mu.RLock()
	updated := a.rooms[name].room
	a.mu.RUnlock()
	return updated, nil
}

func (a *Authority) opUpdateRoom(ctx context.Context, actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	var purpose *string
	if p, ok := input["purpose"].(string); ok {
		purpose = &p
	}
	var clearSubject bool
	var subject *string
	if s, has := input["subject"]; has {
		if s == nil {
			clearSubject = true
		} else if ss, ok := s.(string); ok {
			subject = &ss
		}
	}
	var replaceRefs bool
	var refs []string
	if rawVal, exists := input["refs"]; exists {
		switch rRaw := rawVal.(type) {
		case []any:
			replaceRefs = true
			refs = make([]string, 0, len(rRaw))
			for _, r := range rRaw {
				if rs, ok := r.(string); ok {
					refs = append(refs, rs)
				}
			}
		case []string:
			replaceRefs = true
			refs = slices.Clone(rRaw)
		}
	}
	var replayOnJoin *int
	if rv, ok := input["replay_on_join"].(float64); ok {
		v := int(rv)
		replayOnJoin = &v
	}
	return a.execUpdateRoom(ctx, actor, name, purpose, clearSubject, subject, replaceRefs, refs, replayOnJoin)
}

func (a *Authority) execInvite(ctx context.Context, actor, name string, addrs []string) ([]adapters.InviteOutcome, error) {
	a.mu.RLock()
	ent := a.rooms[name]
	if ent == nil {
		a.mu.RUnlock()
		return nil, errors.New("no_room", "no room "+name)
	}
	if ent.room.State != "open" {
		a.mu.RUnlock()
		return nil, errors.New("room_archived", "the room is archived")
	}
	if ent.members[actor].Status != "member" {
		a.mu.RUnlock()
		return nil, errors.New("not_member", actor+" is not a member of "+name)
	}
	var outcomes []adapters.InviteOutcome
	var changes []*agentbusv2.MemberChange
	for _, addr := range addrs {
		if addr == "" {
			continue
		}
		st := ent.members[addr].Status
		if st == "member" || st == "invited" {
			outcomes = append(outcomes, adapters.InviteOutcome{Address: addr, Status: "already_" + st})
			continue
		}
		outcomes = append(outcomes, adapters.InviteOutcome{Address: addr, Status: "invited"})
		changes = append(changes, &agentbusv2.MemberChange{Address: addr, Status: "invited"})
	}
	a.mu.RUnlock()

	if len(changes) > 0 {
		if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Body: &agentbusv2.BackboneEvent_Members{
				Members: &agentbusv2.MembersEvent{
					Name:    name,
					Changes: changes,
				},
			},
		}); err != nil {
			return nil, err
		}
	}
	return outcomes, nil
}

func (a *Authority) opInvite(ctx context.Context, actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	var addrs []string
	if arr, ok := input["addresses"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok && s != "" {
				addrs = append(addrs, s)
			}
		}
	}
	return a.execInvite(ctx, actor, name, addrs)
}

func (a *Authority) execJoin(ctx context.Context, actor, name string, replayLast int) (adapters.JoinRoomResult, error) {
	a.mu.RLock()
	ent := a.rooms[name]
	if ent == nil {
		a.mu.RUnlock()
		return adapters.JoinRoomResult{}, errors.New("no_room", "no room "+name)
	}
	if ent.room.State != "open" {
		a.mu.RUnlock()
		return adapters.JoinRoomResult{}, errors.New("room_archived", "the room is archived")
	}
	st := ent.members[actor].Status
	priv := ent.room.Private
	rm := ent.room
	a.mu.RUnlock()

	if st != "member" && st != "invited" && priv {
		return adapters.JoinRoomResult{}, errors.New("not_invited", name+" is private")
	}
	allowedReplay := adapters.EffectiveReplayOnJoin(rm, a.opts.MaxReplayOnJoin)
	if replayLast > 0 && priv && allowedReplay == 0 {
		return adapters.JoinRoomResult{}, errors.New("not_allowed", "pre-join replay is disabled on private room "+name)
	}

	if st != "member" {
		if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Body: &agentbusv2.BackboneEvent_Members{
				Members: &agentbusv2.MembersEvent{
					Name:    name,
					Changes: []*agentbusv2.MemberChange{{Address: actor, Status: "member"}},
				},
			},
		}); err != nil {
			return adapters.JoinRoomResult{}, err
		}
	}

	res := adapters.JoinRoomResult{Room: rm}
	if replayLast > 0 && allowedReplay > 0 {
		n := min(replayLast, allowedReplay, adapters.MaxRoomHistoryLimit)
		a.mu.RLock()
		raw := a.roomLogs[name]
		rows := make([]adapters.HistoryRow, len(raw))
		for i, r := range raw {
			rows[i] = adapters.HistoryRow{Seq: r.seq, Cursor: r.cursor, Envelope: r.envelope}
		}
		a.mu.RUnlock()
		page := adapters.SliceRoomHistory(name, rows, adapters.RoomHistoryQuery{Room: name, Limit: n}, 0)
		res.Replayed = page.Rows
	}
	return res, nil
}

func (a *Authority) opJoin(ctx context.Context, actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	replayLast := 0
	if rv, ok := input["replay_last"].(float64); ok && int(rv) > 0 {
		replayLast = int(rv)
	}
	res, err := a.execJoin(ctx, actor, name, replayLast)
	if err != nil {
		return nil, err
	}
	if replayLast > 0 {
		return res, nil
	}
	return res.Room, nil
}

func (a *Authority) execLeave(ctx context.Context, actor, name string) (adapters.Room, error) {
	a.mu.RLock()
	ent := a.rooms[name]
	if ent == nil {
		a.mu.RUnlock()
		return adapters.Room{}, errors.New("no_room", "no room "+name)
	}
	st := ent.members[actor].Status
	rm := ent.room
	a.mu.RUnlock()

	if rm.Private && st != "member" {
		return adapters.Room{}, errors.New("no_room", "no room "+name)
	}
	if st == "member" {
		if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Body: &agentbusv2.BackboneEvent_Members{
				Members: &agentbusv2.MembersEvent{
					Name:    name,
					Changes: []*agentbusv2.MemberChange{{Address: actor, Status: "left"}},
				},
			},
		}); err != nil {
			return adapters.Room{}, err
		}
	}
	return rm, nil
}

func (a *Authority) opLeave(ctx context.Context, actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	return a.execLeave(ctx, actor, name)
}

func (a *Authority) execArchive(ctx context.Context, actor, name string) (adapters.Room, error) {
	a.mu.RLock()
	ent := a.rooms[name]
	if ent == nil {
		a.mu.RUnlock()
		return adapters.Room{}, errors.New("no_room", "no room "+name)
	}
	if ent.room.Owner != actor && !a.isAdmin(actor) {
		a.mu.RUnlock()
		return adapters.Room{}, errors.New("forbidden", "only owner or admin may archive "+name)
	}
	state := ent.room.State
	rm := ent.room
	a.mu.RUnlock()

	if state == "open" {
		nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		if _, err := a.publishTypedEvent(ctx, &agentbusv2.BackboneEvent{
			Ts: nowISO,
			Body: &agentbusv2.BackboneEvent_ArchiveRoom{
				ArchiveRoom: &agentbusv2.ArchiveRoomEvent{
					Name: name,
					At:   nowISO,
				},
			},
		}); err != nil {
			return adapters.Room{}, err
		}
		a.mu.RLock()
		rm = a.rooms[name].room
		a.mu.RUnlock()
	}
	return rm, nil
}

func (a *Authority) opArchive(ctx context.Context, actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	return a.execArchive(ctx, actor, name)
}

func (a *Authority) execMembers(actor, name string) ([]adapters.RoomMember, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	ent := a.rooms[name]
	if ent == nil {
		return nil, errors.New("no_room", "no room "+name)
	}
	st := ent.members[actor].Status
	if ent.room.Private && st != "member" && st != "invited" && !a.isAdmin(actor) {
		return nil, errors.New("not_member", actor+" is not a member of "+name)
	}
	out := make([]adapters.RoomMember, 0, len(ent.members))
	for _, m := range ent.members {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

func (a *Authority) opMembers(actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	return a.execMembers(actor, name)
}

func (a *Authority) execLookup(actor, name string) *adapters.Room {
	a.mu.RLock()
	defer a.mu.RUnlock()
	ent := a.rooms[name]
	if ent == nil {
		return nil
	}
	st := ent.members[actor].Status
	if ent.room.Private && st != "member" && st != "invited" && !a.isAdmin(actor) {
		return nil
	}
	cp := ent.room
	return &cp
}

func (a *Authority) opLookup(actor string, input map[string]any) (any, error) {
	name, _ := input["name"].(string)
	rm := a.execLookup(actor, name)
	if rm == nil {
		return nil, nil
	}
	return *rm, nil
}

func (a *Authority) execList(actor, want string) []adapters.Room {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := []adapters.Room{}
	for _, ent := range a.rooms {
		if want != "" && ent.room.State != want {
			continue
		}
		st := ent.members[actor].Status
		if ent.room.Private && st != "member" && st != "invited" && !a.isAdmin(actor) {
			continue
		}
		out = append(out, ent.room)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *Authority) opList(actor string, input map[string]any) (any, error) {
	want, _ := input["state"].(string)
	return a.execList(actor, want), nil
}

func resolveProtoRPCOp(req *agentbusv2.AuthorityRPCRequest) string {
	if req == nil {
		return ""
	}
	switch req.Op {
	case "create_room":
		return "create"
	case "update_room":
		return "update"
	case "join_room":
		return "join"
	case "leave_room":
		return "leave"
	case "archive_room":
		return "archive"
	case "list_rooms":
		return "list"
	case "":
	default:
		return req.Op
	}
	switch req.Payload.(type) {
	case *agentbusv2.AuthorityRPCRequest_Health:
		return "health"
	case *agentbusv2.AuthorityRPCRequest_Tail:
		return "tail"
	case *agentbusv2.AuthorityRPCRequest_History:
		return "history"
	case *agentbusv2.AuthorityRPCRequest_Send:
		return "send"
	case *agentbusv2.AuthorityRPCRequest_CreateRoom:
		return "create"
	case *agentbusv2.AuthorityRPCRequest_UpdateRoom:
		return "update"
	case *agentbusv2.AuthorityRPCRequest_Invite:
		return "invite"
	case *agentbusv2.AuthorityRPCRequest_JoinRoom:
		return "join"
	case *agentbusv2.AuthorityRPCRequest_LeaveRoom:
		return "leave"
	case *agentbusv2.AuthorityRPCRequest_ArchiveRoom:
		return "archive"
	case *agentbusv2.AuthorityRPCRequest_Members:
		return "members"
	case *agentbusv2.AuthorityRPCRequest_Lookup:
		return "lookup"
	case *agentbusv2.AuthorityRPCRequest_ListRooms:
		return "list"
	case *agentbusv2.AuthorityRPCRequest_ProtocolBarrier:
		return "protocol_barrier"
	case *agentbusv2.AuthorityRPCRequest_ArchivedHistory:
		return "archived_history"
	default:
		return ""
	}
}

func sessionProofToMap(p *agentbusv2.SessionProof) (map[string]any, error) {
	if p == nil {
		return nil, nil
	}
	sig := p.SignatureB64
	if sig == "" && len(p.Signature) > 0 {
		sig = base64.StdEncoding.EncodeToString(p.Signature)
	}
	if p.Session != "" && p.Device != "" && sig != "" {
		return map[string]any{
			"id":    p.Session,
			"lease": p.Device,
			"at":    p.TsMs,
			"sig":   sig,
		}, nil
	}
	if p.RawProofJson != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(p.RawProofJson), &m); err != nil {
			return nil, err
		}
		return m, nil
	}
	return map[string]any{}, nil
}

func protoRefToMap(p *agentbusv2.ProtocolRef) map[string]any {
	if p == nil {
		return nil
	}
	return map[string]any{
		"id":       p.Id,
		"sequence": p.Sequence,
		"revision": p.Revision,
		"digest":   p.Digest,
	}
}

func canonicalInputFromProtoRequest(req *agentbusv2.AuthorityRPCRequest) map[string]any {
	input := map[string]any{}
	if req == nil {
		return input
	}
	switch p := req.Payload.(type) {
	case *agentbusv2.AuthorityRPCRequest_History:
		if p.History != nil {
			if p.History.Since != "" {
				input["since"] = p.History.Since
			}
			if p.History.Limit > 0 {
				input["limit"] = p.History.Limit
			}
			if p.History.Address != "" {
				input["address"] = p.History.Address
			}
			if p.History.Box != "" {
				input["box"] = p.History.Box
			}
			if p.History.Thread != "" {
				input["thread"] = p.History.Thread
			}
			if p.History.Room != nil {
				input["room"] = *p.History.Room
			}
			if p.History.BeforeSeq > 0 {
				input["before_seq"] = p.History.BeforeSeq
			}
			if p.History.AfterSeq > 0 {
				input["after_seq"] = p.History.AfterSeq
			}
		}
	case *agentbusv2.AuthorityRPCRequest_Send:
		if p.Send != nil {
			if p.Send.Envelope != nil {
				input["envelope"] = wire.EnvelopeFromProto(p.Send.Envelope)
			}
			if p.Send.HasRecipients || len(p.Send.Recipients) > 0 {
				recips := []string{}
				if len(p.Send.Recipients) > 0 {
					recips = slices.Clone(p.Send.Recipients)
				}
				input["recipients"] = recips
			}
			if p.Send.System {
				input["system"] = true
			}
		}
	case *agentbusv2.AuthorityRPCRequest_CreateRoom:
		if p.CreateRoom != nil {
			input["name"] = p.CreateRoom.Name
			input["purpose"] = p.CreateRoom.Purpose
			if p.CreateRoom.Subject != nil {
				input["subject"] = *p.CreateRoom.Subject
			} else {
				input["subject"] = nil
			}
			input["private"] = p.CreateRoom.Private
			refs := []string{}
			if len(p.CreateRoom.Refs) > 0 {
				refs = slices.Clone(p.CreateRoom.Refs)
			}
			input["refs"] = refs
			if p.CreateRoom.Protocol != nil {
				input["protocol"] = protoRefToMap(p.CreateRoom.Protocol)
			}
			if p.CreateRoom.ReplayOnJoin != nil {
				input["replay_on_join"] = *p.CreateRoom.ReplayOnJoin
			}
		}
	case *agentbusv2.AuthorityRPCRequest_UpdateRoom:
		if p.UpdateRoom != nil {
			input["name"] = p.UpdateRoom.Name
			if p.UpdateRoom.Purpose != nil {
				input["purpose"] = *p.UpdateRoom.Purpose
			}
			if p.UpdateRoom.ClearSubject {
				input["subject"] = nil
			} else if p.UpdateRoom.Subject != nil {
				input["subject"] = *p.UpdateRoom.Subject
			}
			if p.UpdateRoom.ReplaceRefs || len(p.UpdateRoom.Refs) > 0 {
				refs := []string{}
				if len(p.UpdateRoom.Refs) > 0 {
					refs = slices.Clone(p.UpdateRoom.Refs)
				}
				input["refs"] = refs
			}
			if p.UpdateRoom.Protocol != nil {
				input["protocol"] = protoRefToMap(p.UpdateRoom.Protocol)
			}
			if p.UpdateRoom.ReplayOnJoin != nil {
				input["replay_on_join"] = *p.UpdateRoom.ReplayOnJoin
			}
		}
	case *agentbusv2.AuthorityRPCRequest_Invite:
		if p.Invite != nil {
			input["name"] = p.Invite.Room
			addrs := []string{}
			if len(p.Invite.Targets) > 0 {
				addrs = slices.Clone(p.Invite.Targets)
			}
			input["addresses"] = addrs
			if p.Invite.Protocol != nil {
				input["protocol"] = protoRefToMap(p.Invite.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_JoinRoom:
		if p.JoinRoom != nil {
			input["name"] = p.JoinRoom.Room
			if p.JoinRoom.Protocol != nil {
				input["protocol"] = protoRefToMap(p.JoinRoom.Protocol)
			}
			if p.JoinRoom.ReplayLast > 0 {
				input["replay_last"] = p.JoinRoom.ReplayLast
			}
		}
	case *agentbusv2.AuthorityRPCRequest_LeaveRoom:
		if p.LeaveRoom != nil {
			input["name"] = p.LeaveRoom.Room
			if p.LeaveRoom.Protocol != nil {
				input["protocol"] = protoRefToMap(p.LeaveRoom.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_ArchiveRoom:
		if p.ArchiveRoom != nil {
			input["name"] = p.ArchiveRoom.Room
			if p.ArchiveRoom.Protocol != nil {
				input["protocol"] = protoRefToMap(p.ArchiveRoom.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_Members:
		if p.Members != nil {
			input["name"] = p.Members.Room
		}
	case *agentbusv2.AuthorityRPCRequest_Lookup:
		if p.Lookup != nil {
			input["name"] = p.Lookup.Name
		}
	case *agentbusv2.AuthorityRPCRequest_ListRooms:
		if p.ListRooms != nil && p.ListRooms.State != "" {
			input["state"] = p.ListRooms.State
		}
	case *agentbusv2.AuthorityRPCRequest_ArchivedHistory:
		if p.ArchivedHistory != nil {
			if p.ArchivedHistory.Room != "" {
				input["room"] = p.ArchivedHistory.Room
			}
			if p.ArchivedHistory.Log != "" {
				input["log"] = p.ArchivedHistory.Log
			}
			if p.ArchivedHistory.BeforeSeq > 0 {
				input["before_seq"] = p.ArchivedHistory.BeforeSeq
			}
			if p.ArchivedHistory.AfterSeq > 0 {
				input["after_seq"] = p.ArchivedHistory.AfterSeq
			}
			if p.ArchivedHistory.Limit > 0 {
				input["limit"] = p.ArchivedHistory.Limit
			}
		}
	}
	return input
}
