package adapters

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const NatsDefaultMaxSize = 256 * 1024

var wireMagicV2 = [4]byte{'A', 'B', '2', 0x00}

const (
	wireCodecAuto         = "auto"
	wireCodecJSONV1       = "json-v1"
	wireCodecProtobufV2   = "protobuf-v2"
	wireHeaderContentType = "Content-Type"
	wireHeaderAccept      = "Accept"
	wireContentTypeJSONV1 = "application/json"
	wireContentTypeProto2 = "application/x-agent-bus-v2+protobuf"
	wireISOTimeLayout     = "2006-01-02T15:04:05.000Z"
)

// NatsOptions parameterizes NewNatsAdapter.
type NatsOptions struct {
	Name                     string
	Agent                    string
	Principal                string
	Config                   natsutil.ClientConfig
	Identity                 *identity.Session
	Env                      map[string]string
	MaxSize                  int
	PollMS                   int
	Pool                     *natsutil.ConnectionPool
	EnrollmentCredentialsDir string
	WireCodec                string
}

// NatsAdapter implements NATS RPC client + Curve xkv1 sealed session exchanges + wake subscriptions.
type NatsAdapter struct {
	name           string
	agent          string
	principal      string
	cfg            natsutil.ClientConfig
	paths          natsutil.NamespaceSubjects
	ident          *identity.Session
	env            map[string]string
	maxSize        int
	timeout        time.Duration
	sendTimeout    time.Duration
	pollDur        time.Duration
	pool           *natsutil.ConnectionPool
	enrollCredsDir string

	mu              sync.Mutex
	protoRef        func(context.Context) (*envelope.ProtocolRef, error)
	wireCodec       string
	wireCodecFn     func(context.Context) string
	negotiatedCodec string
	js              *natsutil.JSClient
	release         func()
	closed          bool
}

// SetProtocolRef registers a callback that stamps active protocol references on NATS room RPCs.
func (n *NatsAdapter) SetProtocolRef(fn func(context.Context) (*envelope.ProtocolRef, error)) {
	n.mu.Lock()
	n.protoRef = fn
	n.mu.Unlock()
}

// SetWireCodecFn registers a callback resolving the active protocol wire codec override.
func (n *NatsAdapter) SetWireCodecFn(fn func(context.Context) string) {
	n.mu.Lock()
	n.wireCodecFn = fn
	n.mu.Unlock()
}

// NewNatsAdapter initializes a NatsAdapter for a given agent/session and NATS config.
func NewNatsAdapter(opts NatsOptions) (*NatsAdapter, error) {
	name := opts.Name
	if name == "" {
		name = "nats"
	}
	principal := opts.Principal
	if principal == "" {
		principal = opts.Agent
	}
	ns := opts.Config.Namespace
	if ns == "" {
		ns = natsutil.DefaultNamespace
	}
	paths, err := natsutil.Subjects(ns)
	if err != nil {
		return nil, err
	}
	maxSz := opts.MaxSize
	if maxSz <= 0 {
		maxSz = NatsDefaultMaxSize
	}
	to, sendTo := 5*time.Second, natsDefaultSendTimeout
	if opts.Config.TimeoutMS > 0 {
		to = time.Duration(opts.Config.TimeoutMS) * time.Millisecond
		sendTo = to
	}
	poll := 1500 * time.Millisecond
	if opts.PollMS > 0 {
		poll = time.Duration(opts.PollMS) * time.Millisecond
	}
	wc := strings.ToLower(strings.TrimSpace(opts.WireCodec))
	switch wc {
	case wireCodecJSONV1, wireCodecProtobufV2, wireCodecAuto:
	default:
		wc = wireCodecAuto
	}
	return &NatsAdapter{
		name:           name,
		agent:          opts.Agent,
		principal:      principal,
		cfg:            opts.Config,
		paths:          paths,
		ident:          opts.Identity,
		env:            opts.Env,
		maxSize:        maxSz,
		timeout:        to,
		sendTimeout:    sendTo,
		pollDur:        poll,
		pool:           opts.Pool,
		enrollCredsDir: opts.EnrollmentCredentialsDir,
		wireCodec:      wc,
	}, nil
}

func (n *NatsAdapter) Name() string      { return n.name }
func (n *NatsAdapter) Type() string      { return "nats" }
func (n *NatsAdapter) Agent() string     { return n.agent }
func (n *NatsAdapter) Principal() string { return n.principal }
func (n *NatsAdapter) Capabilities() Capabilities {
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
		Wake:         true,
		MaxSize:      n.maxSize,
	}
}

func (n *NatsAdapter) CredentialSpec() []CredentialSpec {
	uEnv := n.cfg.UserEnv
	if uEnv == "" {
		uEnv = "AGENT_BUS_NATS_USER"
	}
	pEnv := n.cfg.PasswordEnv
	if pEnv == "" {
		pEnv = "AGENT_BUS_NATS_PASSWORD"
	}
	return []CredentialSpec{
		{Name: "AGENT_BUS_NATS_USER", Kind: "key", Env: uEnv, Required: false, Scope: "per-agent", Description: "the NATS login restricted to this agent's subjects"},
		{Name: "AGENT_BUS_NATS_PASSWORD", Kind: "secret", Env: pEnv, Required: false, Scope: "per-agent", Description: "the secret for this agent's scoped NATS login"},
	}
}

func (n *NatsAdapter) Mint(agent, _ string, _ func(string) string) (*IssueResult, error) {
	dir := strings.TrimSpace(n.enrollCredsDir)
	if dir == "" {
		servers := n.cfg.Servers
		if len(servers) == 0 {
			servers = []string{"nats://127.0.0.1:4222"}
		}
		allLoopback := true
		for _, rawURL := range servers {
			u, err := url.Parse(rawURL)
			if err != nil {
				allLoopback = false
				break
			}
			h := u.Hostname()
			if h != "localhost" && h != "127.0.0.1" && h != "::1" {
				allLoopback = false
				break
			}
		}
		hasAuthCfg := n.cfg.TokenEnv != "" || n.cfg.UserEnv != "" || n.cfg.PasswordEnv != "" ||
			n.cfg.CredsFile != "" || n.cfg.TLS != nil ||
			n.env["AGENT_BUS_NATS_USER"] != "" || n.env["AGENT_BUS_NATS_PASSWORD"] != ""
		if allLoopback && !hasAuthCfg {
			return &IssueResult{Credentials: map[string]string{}}, nil
		}
		return nil, errors.New("credential_missing", "configure a directory of operator-provisioned per-agent NATS credentials before enrolling this agent")
	}

	credFile := filepath.Join(dir, natsutil.AgentToken(agent)+".json")
	rawBytes, err := os.ReadFile(credFile)
	if err != nil {
		return nil, errors.Wrap("credential_missing", fmt.Sprintf("missing provisioned NATS credentials for %s at %s", agent, credFile), err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawBytes, &parsed); err != nil {
		return nil, errors.Wrap("bad_config", "decode provisioned NATS credential file "+credFile, err)
	}
	creds := map[string]string{}
	if uVal, ok := parsed["user"].(string); ok && uVal != "" {
		creds["AGENT_BUS_NATS_USER"] = uVal
	}
	if pVal, ok := parsed["password"].(string); ok && pVal != "" {
		secrets.RegisterSecret(pVal)
		creds["AGENT_BUS_NATS_PASSWORD"] = pVal
	}
	if len(creds) == 0 {
		return nil, errors.New("credential_missing", "provisioned NATS credential file is missing credentials at "+credFile)
	}
	return &IssueResult{Credentials: creds}, nil
}

func (n *NatsAdapter) Issue(agent, role string, lookup func(string) string) (*IssueResult, error) {
	creds := map[string]string{}
	if lookup != nil {
		for _, k := range []string{"AGENT_BUS_NATS_USER", "AGENT_BUS_NATS_PASSWORD", "NATS_USER", "NATS_PASSWORD", "NATS_CREDS"} {
			if v := lookup(k); v != "" {
				creds[k] = v
			}
		}
	}
	return &IssueResult{
		Credentials: creds,
		Config: map[string]any{
			"type":      "nats",
			"servers":   n.cfg.Servers,
			"namespace": n.paths.Namespace,
		},
	}, nil
}

func (n *NatsAdapter) OnEnroll(_ string, cfg map[string]any) (map[string]any, error) {
	if cfg == nil {
		return map[string]any{"type": "nats"}, nil
	}
	return cfg, nil
}

func (n *NatsAdapter) Revoke(agent string) (*RevokeGuidance, error) {
	return &RevokeGuidance{
		Rotate: []string{"AGENT_BUS_NATS_PASSWORD"},
		Notes:  []string{"NATS: remove login/grants for " + agent + " from broker configuration and reload nats-server."},
	}, nil
}

func (n *NatsAdapter) connect(ctx context.Context) (*natsutil.JSClient, error) {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil, errors.New("nats_unavailable", "adapter is closed")
	}
	if n.js != nil && n.js.Conn != nil && !n.js.Conn.IsClosed() {
		js := n.js
		n.mu.Unlock()
		return js, nil
	}
	n.mu.Unlock()

	var client *natsutil.JSClient
	var rel func()
	var err error
	if n.pool != nil {
		client, rel, err = n.pool.Acquire(ctx, n.cfg, n.env)
	} else {
		client, err = natsutil.OpenJetStream(ctx, n.cfg, n.env)
		if client != nil {
			rel = client.Close
		}
	}
	if err != nil {
		return nil, errors.Wrap("nats_unavailable", "connect to NATS", err)
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		if rel != nil {
			rel()
		}
		return nil, errors.New("nats_unavailable", "adapter is closed")
	}
	n.js = client
	n.release = rel
	return client, nil
}

func (n *NatsAdapter) Close() error {
	n.mu.Lock()
	n.closed = true
	rel := n.release
	n.js = nil
	n.release = nil
	n.mu.Unlock()
	if rel != nil {
		rel()
	}
	return nil
}

func randomHex16() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// resolveCodec picks the wire codec for the next RPC:
// protocol ActiveWireCodec > explicit NatsOptions.WireCodec > cached negotiatedCodec > protobuf-v2 (auto).
func (n *NatsAdapter) resolveCodec(ctx context.Context) (codec string, allowFallback bool) {
	n.mu.Lock()
	wireCodecFn := n.wireCodecFn
	explicit := n.wireCodec
	negotiated := n.negotiatedCodec
	n.mu.Unlock()

	if wireCodecFn != nil {
		switch strings.ToLower(strings.TrimSpace(wireCodecFn(ctx))) {
		case wireCodecJSONV1:
			return wireCodecJSONV1, false
		case wireCodecProtobufV2:
			return wireCodecProtobufV2, false
		}
	}
	switch explicit {
	case wireCodecJSONV1:
		return wireCodecJSONV1, false
	case wireCodecProtobufV2:
		return wireCodecProtobufV2, false
	}
	if negotiated != "" {
		return negotiated, false
	}
	return wireCodecProtobufV2, true
}

// natsDefaultSendTimeout covers the authority's secret scan, which starts
// external providers and is slow on a busy machine.
const natsDefaultSendTimeout = 30 * time.Second

func (n *NatsAdapter) rpcTimeout(op string) time.Duration {
	if op == "send" {
		return n.sendTimeout
	}
	return n.timeout
}

// setRPCDeadline tells the authority how long this client will still wait.
func setRPCDeadline(ctx context.Context, header nats.Header) {
	if deadline, ok := ctx.Deadline(); ok {
		header.Set(natsutil.HeaderRPCTimeoutMS, strconv.FormatInt(max(1, time.Until(deadline).Milliseconds()), 10))
	}
}

// noReplyError separates an authority that is not running from one that is slow.
func (n *NatsAdapter) noReplyError(op string, err error) error {
	if stderrors.Is(err, nats.ErrNoResponders) {
		return errors.New("nats_unavailable", "no NATS authority is running for namespace "+n.paths.Namespace)
	}
	msg := "the NATS authority did not reply in time"
	if op == "send" {
		msg += ". The message may still be delivered. Retry the same submission to avoid a duplicate"
	}
	return errors.New("nats_unavailable", msg)
}

// Only explicit reads may rely on their own reply for liveness. A connection
// that was reconnecting at entry must still pass the probe before publishing.
func (n *NatsAdapter) awaitRPCConnection(ctx context.Context, nc *nats.Conn, op string) error {
	switch op {
	case "health", "history", "archived_history", "tail", "lookup", "list", "members":
		if nc.Status() == nats.CONNECTED {
			if err := ctx.Err(); err != nil {
				return n.noReplyError(op, err)
			}
			return nil
		}
	}
	for {
		if _, err := nc.RTT(); err == nil {
			return nil
		}
		if nc.IsClosed() || ctx.Err() != nil {
			if nc.IsClosed() {
				n.mu.Lock()
				n.js = nil
				n.mu.Unlock()
			}
			return errors.New("nats_unavailable", "NATS connection is unavailable")
		}
		select {
		case <-ctx.Done():
			return errors.New("nats_unavailable", "NATS authority timed out on RTT")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// RPC invokes a NATS authority operation with dual-codec wire negotiation
// (protobuf-v2 / json-v1) and optional Curve sealing.
func (n *NatsAdapter) RPC(ctx context.Context, op string, input any) (json.RawMessage, error) {
	if n.agent == "" {
		return nil, errors.New("no_agent", "a NATS agent identity is required")
	}
	client, err := n.connect(ctx)
	if err != nil {
		return nil, err
	}
	nc := client.Conn

	rpcCtx, cancel := context.WithTimeout(ctx, n.rpcTimeout(op))
	defer cancel()

	if err := n.awaitRPCConnection(rpcCtx, nc, op); err != nil {
		return nil, err
	}

	n.mu.Lock()
	protoFn := n.protoRef
	n.mu.Unlock()

	var protoRef *envelope.ProtocolRef
	if protoFn != nil && (op == "create" || op == "update" || op == "invite" || op == "join" || op == "leave" || op == "archive") {
		ref, rErr := protoFn(rpcCtx)
		if rErr != nil {
			return nil, rErr
		}
		protoRef = ref
	}

	// Proactively renew an expiring session lease before invoking a signed authority RPC.
	if n.ident != nil {
		renewThreshold := n.ident.LeaseTTL() / 3
		if renewThreshold < 50*time.Millisecond {
			renewThreshold = 50 * time.Millisecond
		}
		if n.ident.LeaseRemaining() <= renewThreshold {
			if rErr := n.ident.RenewLease(rpcCtx); rErr != nil && errors.HasCode(rErr, "lease_held") {
				return nil, rErr
			}
		}
	}

	invokeOnce := func() (json.RawMessage, error) {
		// These reaction operations have no protobuf oneof. Keep the negotiated
		// envelope codec intact for all other traffic.
		if op == "room_reactions" || op == "room_seen" {
			return n.rpcJSONv1(rpcCtx, nc, op, input, protoRef)
		}
		codec, allowFallback := n.resolveCodec(rpcCtx)
		if codec == wireCodecProtobufV2 {
			res, fallback, pErr := n.rpcProtobufV2(rpcCtx, nc, op, input, protoRef, allowFallback)
			if pErr == nil {
				return res, nil
			}
			if fallback {
				n.mu.Lock()
				n.negotiatedCodec = wireCodecJSONV1
				n.mu.Unlock()
				return n.rpcJSONv1(rpcCtx, nc, op, input, protoRef)
			}
			return nil, pErr
		}
		return n.rpcJSONv1(rpcCtx, nc, op, input, protoRef)
	}

	res, rpcErr := invokeOnce()
	if rpcErr != nil && n.ident != nil && errors.HasCode(rpcErr, "identity") {
		if rErr := n.ident.RenewLease(rpcCtx); rErr != nil {
			if errors.HasCode(rErr, "lease_held") {
				return nil, rErr
			}
			return nil, rpcErr
		}
		return invokeOnce()
	}
	return res, rpcErr
}

func (n *NatsAdapter) rpcProtobufV2(ctx context.Context, nc *nats.Conn, op string, input any, protoRef *envelope.ProtocolRef, allowFallback bool) (json.RawMessage, bool, error) {
	addrTok := natsutil.AgentToken(n.principal)
	replySubj := n.paths.Reply + addrTok + "." + randomHex16()
	nonce := randomHex16()

	pbReq, signInput, err := buildProtoRPCRequest(op, input, protoRef)
	if err != nil {
		return nil, false, err
	}
	pbReq.WireVersion = 2
	pbReq.Op = op
	pbReq.Nonce = nonce

	var curveKP nkeys.KeyPair
	if n.ident != nil {
		curveKP, err = crypto.NewCurveKeyPair()
		if err != nil {
			return nil, false, err
		}
		defer curveKP.Wipe()
		respPub, _ := curveKP.PublicKey()
		proofMap, err := n.ident.SignBusOperation(n.principal, n.agent, op, map[string]any{
			"input":        signInput,
			"reply":        replySubj,
			"response_key": respPub,
		})
		if err != nil {
			return nil, false, err
		}
		pbReq.Endpoint = n.agent
		pbReq.ResponseKey = respPub
		pbReq.Proof = sessionProofFromMap(proofMap, n.principal, n.agent, op, nonce)
	}

	wireBytes, err := marshalRPCRequestV2(pbReq)
	if err != nil {
		return nil, false, err
	}

	sub, err := nc.SubscribeSync(replySubj)
	if err != nil {
		return nil, false, errors.Wrap("nats_unavailable", "subscribe RPC reply", err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	_ = sub.AutoUnsubscribe(1)

	reqMsg := &nats.Msg{
		Subject: n.paths.RPC + addrTok,
		Reply:   replySubj,
		Data:    wireBytes,
		Header: nats.Header{
			wireHeaderContentType: []string{wireContentTypeProto2},
			wireHeaderAccept:      []string{wireContentTypeProto2},
		},
	}
	setRPCDeadline(ctx, reqMsg.Header)
	if err := nc.PublishMsg(reqMsg); err != nil {
		return nil, false, errors.Wrap("nats_unavailable", "publish NATS RPC", err)
	}
	_ = nc.Flush()

	msg, err := sub.NextMsgWithContext(ctx)
	if err != nil {
		return nil, false, n.noReplyError(op, err)
	}
	if len(msg.Data) == 0 {
		return nil, false, errors.New("nats_unavailable", "NATS authority returned empty reply")
	}

	isProto := hasWireMagicV2(msg.Data) || wireMediaTypeMatches(msg.Header.Get(wireHeaderContentType), wireContentTypeProto2)
	if !isProto {
		raw, decodeErr := decodeJSONv1RPCReply(msg.Data, curveKP)
		if decodeErr != nil {
			if be, ok := errors.AsBusError(decodeErr); ok && allowFallback && isLegacyProtobufDecodeError(be.Code, be.Message) {
				return nil, true, decodeErr
			}
			return nil, false, decodeErr
		}
		return raw, false, nil
	}

	pbResp, err := unmarshalRPCResponseV2(msg.Data)
	if err != nil {
		return nil, false, errors.New("bad_response", "NATS authority returned malformed protobuf")
	}

	if curveKP != nil {
		if pbResp.Sealed != nil {
			clear, err := openSealedFrameV2(curveKP, pbResp.Sealed)
			if err != nil {
				return nil, false, errors.New("bad_response", "NATS session response failed authentication")
			}
			innerResp, err := unmarshalRPCResponseV2(clear)
			if err != nil {
				return nil, false, errors.New("bad_response", "NATS authority returned malformed sealed protobuf")
			}
			pbResp = innerResp
		} else if pbResp.Error == nil {
			return nil, false, errors.New("bad_response", "Expected a sealed NATS session reply")
		}
	}

	if pbResp.WireVersion != 2 && pbResp.WireVersion != 1 {
		return nil, false, errors.New("bad_response", "unsupported NATS authority response")
	}
	if pbResp.Error != nil {
		return nil, false, errors.New(pbResp.Error.Code, pbResp.Error.Message)
	}
	raw, err := n.protoRPCResultToJSON(op, pbResp)
	if err != nil {
		return nil, false, err
	}
	return raw, false, nil
}

func (n *NatsAdapter) rpcJSONv1(ctx context.Context, nc *nats.Conn, op string, input any, protoRef *envelope.ProtocolRef) (json.RawMessage, error) {
	var inputAny any = input
	if protoRef != nil {
		m := map[string]any{}
		if b, mErr := json.Marshal(input); mErr == nil {
			_ = json.Unmarshal(b, &m)
		}
		m["protocol"] = protoRef
		inputAny = m
	}

	addrTok := natsutil.AgentToken(n.principal)
	replySubj := n.paths.Reply + addrTok + "." + randomHex16()
	nonce := randomHex16()

	wireMap := map[string]any{
		"v":     1,
		"op":    op,
		"input": inputAny,
		"nonce": nonce,
	}

	var curveKP nkeys.KeyPair
	var err error
	if n.ident != nil {
		curveKP, err = crypto.NewCurveKeyPair()
		if err != nil {
			return nil, err
		}
		defer curveKP.Wipe()
		respPub, _ := curveKP.PublicKey()
		proof, err := n.ident.SignBusOperation(n.principal, n.agent, op, map[string]any{
			"input":        inputAny,
			"reply":        replySubj,
			"response_key": respPub,
		})
		if err != nil {
			return nil, err
		}
		wireMap["endpoint"] = n.agent
		wireMap["response_key"] = respPub
		wireMap["proof"] = proof
	}

	wireBytes, err := json.Marshal(wireMap)
	if err != nil {
		return nil, err
	}

	sub, err := nc.SubscribeSync(replySubj)
	if err != nil {
		return nil, errors.Wrap("nats_unavailable", "subscribe RPC reply", err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	_ = sub.AutoUnsubscribe(1)

	reqMsg := &nats.Msg{
		Subject: n.paths.RPC + addrTok,
		Reply:   replySubj,
		Data:    wireBytes,
		Header: nats.Header{
			wireHeaderContentType: []string{wireContentTypeJSONV1},
			wireHeaderAccept:      []string{wireContentTypeJSONV1},
		},
	}
	setRPCDeadline(ctx, reqMsg.Header)
	if err := nc.PublishMsg(reqMsg); err != nil {
		return nil, errors.Wrap("nats_unavailable", "publish NATS RPC", err)
	}
	_ = nc.Flush()

	msg, err := sub.NextMsgWithContext(ctx)
	if err != nil {
		return nil, n.noReplyError(op, err)
	}
	if len(msg.Data) == 0 {
		return nil, errors.New("nats_unavailable", "NATS authority returned empty reply")
	}
	return decodeJSONv1RPCReply(msg.Data, curveKP)
}

func decodeJSONv1RPCReply(data []byte, curveKP nkeys.KeyPair) (json.RawMessage, error) {
	var envelopeResp struct {
		V           int             `json:"v"`
		ResponseKey string          `json:"response_key"`
		Sealed      string          `json:"sealed"`
		Result      json.RawMessage `json:"result"`
		Error       *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &envelopeResp); err != nil {
		return nil, errors.New("bad_response", "NATS authority returned malformed JSON")
	}

	if curveKP != nil {
		if envelopeResp.Sealed != "" {
			sealedRaw, err := base64.StdEncoding.DecodeString(envelopeResp.Sealed)
			if err != nil {
				return nil, errors.New("bad_response", "NATS session response invalid base64")
			}
			clear, err := crypto.CurveOpen(curveKP, sealedRaw, envelopeResp.ResponseKey)
			if err != nil {
				return nil, errors.New("bad_response", "NATS session response failed authentication")
			}
			envelopeResp = struct {
				V           int             `json:"v"`
				ResponseKey string          `json:"response_key"`
				Sealed      string          `json:"sealed"`
				Result      json.RawMessage `json:"result"`
				Error       *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}{}
			if err := json.Unmarshal(clear, &envelopeResp); err != nil {
				return nil, errors.New("bad_response", "NATS authority returned malformed sealed JSON")
			}
		} else if envelopeResp.Error == nil {
			return nil, errors.New("bad_response", "Expected a sealed NATS session reply")
		}
	}

	if envelopeResp.V != 1 {
		return nil, errors.New("bad_response", "unsupported NATS authority response")
	}
	if envelopeResp.Error != nil {
		return nil, errors.New(envelopeResp.Error.Code, envelopeResp.Error.Message)
	}
	return envelopeResp.Result, nil
}

func isLegacyProtobufDecodeError(code, message string) bool {
	low := strings.ToLower(message)
	switch code {
	case "usage":
		return strings.Contains(low, "malformed") || strings.Contains(low, "json")
	case "invalid_json":
		return true
	case "bad_request":
		return strings.Contains(low, "invalid nats request") || strings.Contains(low, "malformed") || strings.Contains(low, "json")
	case "nats_unavailable":
		return strings.Contains(low, "could not complete this request")
	default:
		return false
	}
}

func (n *NatsAdapter) Health(ctx context.Context) (map[string]any, error) {
	started := time.Now()
	if _, err := n.RPC(ctx, "health", map[string]any{}); err != nil {
		return map[string]any{"ok": false, "type": "nats", "error": err.Error()}, err
	}
	return map[string]any{"ok": true, "type": "nats", "ms": time.Since(started).Milliseconds()}, nil
}

func (n *NatsAdapter) Send(ctx context.Context, env *envelope.Envelope, opts SendOptions) (*SendReceipt, error) {
	if err := envelope.Validate(env); err != nil {
		return nil, err
	}
	if envelope.BodyBytes(env.Body) > n.maxSize {
		return nil, errors.New("too_large", "body exceeds NATS adapter max_size")
	}
	targets := opts.Recipients
	if targets == nil {
		targets = []string{env.To}
	}
	raw, err := n.RPC(ctx, "send", map[string]any{
		"envelope":   env,
		"recipients": targets,
		"system":     opts.System,
	})
	if err != nil {
		return nil, err
	}
	var receipt SendReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, errors.Wrap("bad_response", "decode send receipt", err)
	}
	if receipt.Adapter == "" {
		receipt.Adapter = n.name
	}
	return &receipt, nil
}

func (n *NatsAdapter) History(ctx context.Context, filter HistoryFilter) ([]InboundMessage, error) {
	const pageSize = 200
	limit := filter.Limit
	if limit <= 0 {
		limit = 100000
	}
	cursor := filter.Since
	var out []InboundMessage

	for len(out) < limit {
		pageLim := pageSize
		if limit-len(out) < pageLim {
			pageLim = limit - len(out)
		}
		req := map[string]any{"limit": pageLim}
		if filter.Address != "" {
			req["address"] = filter.Address
		}
		if filter.Box != "" {
			req["box"] = filter.Box
		}
		if filter.Thread != "" {
			req["thread"] = filter.Thread
		}
		if filter.Room != nil {
			req["room"] = *filter.Room
		}
		if cursor != "" {
			req["since"] = cursor
		}

		raw, err := n.RPC(ctx, "history", req)
		if err != nil {
			return nil, err
		}
		var page struct {
			Messages []struct {
				Cursor   string             `json:"cursor"`
				Envelope *envelope.Envelope `json:"envelope"`
			} `json:"messages"`
			More bool `json:"more"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, errors.Wrap("bad_response", "decode history page", err)
		}
		for _, m := range page.Messages {
			if m.Envelope != nil {
				if m.Envelope.Refs == nil {
					m.Envelope.Refs = []string{}
				}
				if m.Envelope.Via == nil {
					m.Envelope.Via = []string{}
				}
			}
			out = append(out, InboundMessage{
				Adapter:  n.name,
				Cursor:   m.Cursor,
				Envelope: m.Envelope,
			})
			cursor = m.Cursor
		}
		if !page.More || len(page.Messages) == 0 {
			break
		}
	}
	return out, nil
}

// SubscribeWake receives only the current principal's wake signals. Core NATS
// does not replay missed signals, so reconcile on reconnect as well.
func (n *NatsAdapter) SubscribeWake(ctx context.Context, wake func()) (func(), error) {
	client, err := n.connect(ctx)
	if err != nil {
		return nil, err
	}
	nc := client.Conn
	sub, err := nc.Subscribe(n.paths.Wake+natsutil.AgentToken(n.principal), func(*nats.Msg) { wake() })
	if err != nil {
		return nil, err
	}
	connected := nc.StatusChanged(nats.CONNECTED)
	stop := sync.OnceFunc(func() {
		nc.RemoveStatusListener(connected)
		_ = sub.Unsubscribe()
	})
	go func() {
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-connected:
				if !ok {
					return
				}
				wake()
			}
		}
	}()
	return stop, nil
}

func (n *NatsAdapter) Subscribe(ctx context.Context, filter HistoryFilter, onMsg func(InboundMessage)) (func(), error) {
	since := filter.Since
	if since == "" {
		raw, err := n.RPC(ctx, "tail", map[string]any{})
		if err == nil {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				since = s
			}
		}
	}
	wakeCh := make(chan struct{}, 1)
	stopWake, err := n.SubscribeWake(ctx, func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	})
	if err != nil {
		return nil, err
	}

	stopCh := make(chan struct{})
	var closeOnce sync.Once
	var cursorMu sync.Mutex
	cursor := since

	reportErr := func(e error) {
		if e != nil && ctx.Err() == nil && filter.OnError != nil {
			filter.OnError(e)
		}
	}

	drain := func() {
		cursorMu.Lock()
		cur := cursor
		cursorMu.Unlock()

		f := filter
		f.Since = cur
		rows, err := n.History(ctx, f)
		if err != nil {
			reportErr(err)
			return
		}
		for _, r := range rows {
			cursorMu.Lock()
			if r.Cursor > cursor {
				cursor = r.Cursor
			}
			cursorMu.Unlock()
			if onMsg != nil {
				onMsg(r)
			}
		}
	}

	go func() {
		drain()
		ticker := time.NewTicker(n.pollDur)
		defer ticker.Stop()

		var hbTicker *time.Ticker
		var hbCh <-chan time.Time
		if n.ident != nil {
			hbDur := n.ident.LeaseTTL() / 3
			if hbDur < 50*time.Millisecond {
				hbDur = 50 * time.Millisecond
			}
			hbTicker = time.NewTicker(hbDur)
			defer hbTicker.Stop()
			hbCh = hbTicker.C
		}

		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-hbCh:
				hbCtx, hbCancel := context.WithTimeout(ctx, n.timeout)
				hbErr := n.ident.RenewLease(hbCtx)
				hbCancel()
				if hbErr != nil {
					reportErr(hbErr)
				}
			case <-wakeCh:
				drain()
			case <-ticker.C:
				drain()
			}
		}
	}()

	return func() {
		closeOnce.Do(func() {
			close(stopCh)
			stopWake()
		})
	}, nil
}

func (n *NatsAdapter) CreateRoom(ctx context.Context, in CreateRoomInput) (*CreateRoomResult, error) {
	raw, err := n.RPC(ctx, "create", in)
	if err != nil {
		return nil, err
	}
	var res CreateRoomResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (n *NatsAdapter) UpdateRoom(ctx context.Context, in UpdateRoomInput) (*Room, error) {
	payload := map[string]any{"name": in.Name}
	if in.Purpose != nil {
		payload["purpose"] = *in.Purpose
	}
	if in.Subject != nil {
		payload["subject"] = *in.Subject
	}
	if in.Refs != nil {
		payload["refs"] = in.Refs
	}
	if in.ReplayOnJoin != nil {
		payload["replay_on_join"] = *in.ReplayOnJoin
	}
	raw, err := n.RPC(ctx, "update", payload)
	if err != nil {
		return nil, err
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	return &rm, nil
}

func (n *NatsAdapter) Invite(ctx context.Context, room string, addresses []string) ([]InviteOutcome, error) {
	raw, err := n.RPC(ctx, "invite", map[string]any{"name": room, "addresses": addresses})
	if err != nil {
		return nil, err
	}
	var out []InviteOutcome
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (n *NatsAdapter) Join(ctx context.Context, room string) (*Room, error) {
	raw, err := n.RPC(ctx, "join", map[string]any{"name": room})
	if err != nil {
		return nil, err
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	return &rm, nil
}

func (n *NatsAdapter) JoinWithOptions(ctx context.Context, room string, opts JoinRoomOptions) (*JoinRoomResult, error) {
	if opts.ReplayLast <= 0 {
		rm, err := n.Join(ctx, room)
		if err != nil {
			return nil, err
		}
		return &JoinRoomResult{Room: *rm}, nil
	}
	raw, err := n.RPC(ctx, "join", map[string]any{"name": room, "replay_last": opts.ReplayLast})
	if err != nil {
		return nil, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}
	if _, hasRoom := probe["room"]; hasRoom {
		var res JoinRoomResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, err
		}
		for i := range res.Replayed {
			if res.Replayed[i].Envelope != nil {
				if res.Replayed[i].Envelope.Refs == nil {
					res.Replayed[i].Envelope.Refs = []string{}
				}
				if res.Replayed[i].Envelope.Via == nil {
					res.Replayed[i].Envelope.Via = []string{}
				}
			}
		}
		return &res, nil
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	return &JoinRoomResult{Room: rm}, nil
}

func (n *NatsAdapter) RoomHistory(ctx context.Context, q RoomHistoryQuery) (*RoomHistoryPage, error) {
	if strings.TrimSpace(q.Room) == "" {
		return nil, errors.New("bad_room_name", "room name is required")
	}
	req := map[string]any{
		"box":   "room",
		"room":  q.Room,
		"limit": ClampRoomHistoryLimit(q.Limit),
	}
	if q.BeforeSeq > 0 {
		req["before_seq"] = q.BeforeSeq
	}
	if q.AfterSeq > 0 {
		req["after_seq"] = q.AfterSeq
	}
	raw, err := n.RPC(ctx, "history", req)
	if err != nil {
		return nil, err
	}
	return decodeRoomHistoryPage(q.Room, raw)
}

func (n *NatsAdapter) ArchivedRoomHistory(ctx context.Context, q ArchivedRoomHistoryQuery) (*RoomHistoryPage, error) {
	if strings.TrimSpace(q.Room) == "" {
		return nil, errors.New("bad_room_name", "room name is required")
	}
	req := map[string]any{
		"room":  q.Room,
		"limit": ClampRoomHistoryLimit(q.Limit),
	}
	if strings.TrimSpace(q.Log) != "" {
		req["log"] = strings.TrimSpace(q.Log)
	}
	if q.BeforeSeq > 0 {
		req["before_seq"] = q.BeforeSeq
	}
	if q.AfterSeq > 0 {
		req["after_seq"] = q.AfterSeq
	}
	raw, err := n.RPC(ctx, "archived_history", req)
	if err != nil {
		return nil, err
	}
	return decodeRoomHistoryPage(q.Room, raw)
}

func decodeRoomHistoryPage(room string, raw json.RawMessage) (*RoomHistoryPage, error) {
	var resp struct {
		Messages []struct {
			Seq      uint64             `json:"seq"`
			Cursor   string             `json:"cursor"`
			Envelope *envelope.Envelope `json:"envelope"`
		} `json:"messages"`
		More              bool   `json:"more"`
		ArchivedBeforeSeq uint64 `json:"archived_before_seq"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, errors.Wrap("bad_response", "decode room history page", err)
	}
	rows := make([]HistoryRow, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		seq := m.Seq
		if seq == 0 && m.Cursor != "" {
			if parsed, ok := natsutil.ParseCursor(m.Cursor); ok {
				seq = parsed
			}
		}
		if m.Envelope != nil {
			if m.Envelope.Refs == nil {
				m.Envelope.Refs = []string{}
			}
			if m.Envelope.Via == nil {
				m.Envelope.Via = []string{}
			}
		}
		rows = append(rows, HistoryRow{
			Seq:      seq,
			Cursor:   m.Cursor,
			Envelope: m.Envelope,
		})
	}
	page := &RoomHistoryPage{
		Room:           room,
		Rows:           rows,
		HasMore:        resp.More,
		ArchivedBefore: resp.ArchivedBeforeSeq,
	}
	if len(rows) > 0 {
		page.NextBefore = rows[0].Seq
		page.NextAfter = rows[len(rows)-1].Seq
	}
	return page, nil
}

func (n *NatsAdapter) Leave(ctx context.Context, room string) (*Room, error) {
	raw, err := n.RPC(ctx, "leave", map[string]any{"name": room})
	if err != nil {
		return nil, err
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	return &rm, nil
}

func (n *NatsAdapter) ArchiveRoom(ctx context.Context, room string) (*Room, error) {
	raw, err := n.RPC(ctx, "archive", map[string]any{"name": room})
	if err != nil {
		return nil, err
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	return &rm, nil
}

func (n *NatsAdapter) Members(ctx context.Context, room string) ([]RoomMember, error) {
	raw, err := n.RPC(ctx, "members", map[string]any{"name": room})
	if err != nil {
		return nil, err
	}
	var out []RoomMember
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (n *NatsAdapter) VisibleRoom(ctx context.Context, room string) (*Room, error) {
	raw, err := n.RPC(ctx, "lookup", map[string]any{"name": room})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	var rm Room
	if err := json.Unmarshal(raw, &rm); err != nil {
		return nil, err
	}
	return &rm, nil
}

func (n *NatsAdapter) ListRooms(ctx context.Context, stateFilter ...string) ([]Room, error) {
	req := map[string]any{}
	if len(stateFilter) > 0 && stateFilter[0] != "" {
		req["state"] = stateFilter[0]
	}
	raw, err := n.RPC(ctx, "list", req)
	if err != nil {
		return nil, err
	}
	var out []Room
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ProtocolBarrier invokes the synchronous authority protocol reload barrier RPC.
func (n *NatsAdapter) ProtocolBarrier(ctx context.Context, previous, next, staged any) (map[string]any, error) {
	raw, err := n.RPC(ctx, "protocol_barrier", map[string]any{
		"previous": previous,
		"next":     next,
		"staged":   staged,
	})
	if err != nil {
		return nil, err
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res, nil
}

// --- Protobuf v2 RPC wire framing & conversion helpers (avoids wire -> adapters import cycle) ---

func hasWireMagicV2(data []byte) bool {
	return len(data) >= len(wireMagicV2) &&
		data[0] == wireMagicV2[0] &&
		data[1] == wireMagicV2[1] &&
		data[2] == wireMagicV2[2] &&
		data[3] == wireMagicV2[3]
}

func wireMediaTypeMatches(headerVal, target string) bool {
	if headerVal == "" {
		return false
	}
	mt := headerVal
	if semi := strings.IndexByte(mt, ';'); semi >= 0 {
		mt = mt[:semi]
	}
	return strings.EqualFold(strings.TrimSpace(mt), target)
}

func marshalRPCRequestV2(req *agentbusv2.AuthorityRPCRequest) ([]byte, error) {
	if req == nil {
		return nil, errors.New("bad_request", "RPC request cannot be nil")
	}
	size := req.SizeVT()
	buf := make([]byte, len(wireMagicV2)+size)
	copy(buf, wireMagicV2[:])
	if size == 0 {
		return buf, nil
	}
	n, err := req.MarshalToSizedBufferVT(buf[len(wireMagicV2):])
	if err != nil {
		return nil, errors.Wrap("bad_request", "marshal protobuf-v2 RPC request", err)
	}
	return buf[:len(wireMagicV2)+n], nil
}

func unmarshalRPCResponseV2(data []byte) (*agentbusv2.AuthorityRPCResponse, error) {
	if !hasWireMagicV2(data) {
		return nil, errors.New("bad_response", "missing protobuf-v2 magic header")
	}
	var resp agentbusv2.AuthorityRPCResponse
	if err := resp.UnmarshalVT(data[len(wireMagicV2):]); err != nil {
		return nil, errors.Wrap("bad_response", "unmarshal protobuf-v2 RPC response", err)
	}
	return &resp, nil
}

func openSealedFrameV2(recipientKP nkeys.KeyPair, frame *agentbusv2.SealedFrame) ([]byte, error) {
	if recipientKP == nil {
		return nil, errors.New("bad_key", "recipient curve keypair is required")
	}
	if frame == nil {
		return nil, errors.New("bad_response", "sealed frame cannot be nil")
	}
	if frame.WireVersion != 2 && frame.WireVersion != 1 {
		return nil, errors.New("bad_response", fmt.Sprintf("unsupported sealed frame wire version %d", frame.WireVersion))
	}
	if err := crypto.ValidateCurvePublicKey(frame.SenderCurvePub); err != nil {
		return nil, err
	}
	if len(frame.Ciphertext) == 0 {
		return nil, errors.New("bad_response", "sealed frame ciphertext is empty")
	}
	pt, err := crypto.CurveOpen(recipientKP, frame.Ciphertext, frame.SenderCurvePub)
	if err != nil {
		return nil, errors.Wrap("bad_response", "sealed frame failed authentication", err)
	}
	return pt, nil
}

func sessionProofFromMap(m map[string]any, principal, endpoint, op, nonce string) *agentbusv2.SessionProof {
	if m == nil {
		return nil
	}
	p := &agentbusv2.SessionProof{
		Principal: principal,
		Endpoint:  endpoint,
		Op:        op,
		Nonce:     nonce,
	}
	if s, ok := m["id"].(string); ok {
		p.Session = s
	} else if s, ok := m["session"].(string); ok {
		p.Session = s
	}
	if s, ok := m["lease"].(string); ok {
		p.Device = s
	} else if s, ok := m["device"].(string); ok {
		p.Device = s
	}
	if ts, ok := natsToInt64(m["at"]); ok {
		p.TsMs = ts
	} else if ts, ok := natsToInt64(m["ts_ms"]); ok {
		p.TsMs = ts
	}
	if sig, ok := m["sig"].(string); ok && sig != "" {
		p.SignatureB64 = sig
		if rawSig, err := base64.StdEncoding.DecodeString(sig); err == nil && len(rawSig) == ed25519.SignatureSize {
			p.Signature = rawSig
		}
	}
	return p
}

func buildProtoRPCRequest(op string, input any, protoRef *envelope.ProtocolRef) (*agentbusv2.AuthorityRPCRequest, map[string]any, error) {
	req := &agentbusv2.AuthorityRPCRequest{
		WireVersion: 2,
		Op:          op,
	}
	pbProtoRef := natsProtocolRefToProto(protoRef)

	switch op {
	case "health":
		req.Payload = &agentbusv2.AuthorityRPCRequest_Health{Health: &agentbusv2.HealthRequest{}}

	case "tail":
		req.Payload = &agentbusv2.AuthorityRPCRequest_Tail{Tail: &agentbusv2.TailRequest{}}

	case "history":
		m := natsInputAsMap(input)
		since, _ := m["since"].(string)
		var limit uint32
		if lim, ok := natsToUint64(m["limit"]); ok && lim <= math.MaxUint32 {
			limit = uint32(lim)
		}
		addr, _ := m["address"].(string)
		box, _ := m["box"].(string)
		thread, _ := m["thread"].(string)
		var roomPtr *string
		if rm, ok := m["room"].(string); ok {
			roomPtr = &rm
		}
		beforeSeq, _ := natsToUint64(m["before_seq"])
		afterSeq, _ := natsToUint64(m["after_seq"])
		req.Payload = &agentbusv2.AuthorityRPCRequest_History{
			History: &agentbusv2.HistoryRequest{
				Since:     since,
				Limit:     limit,
				Address:   addr,
				Box:       box,
				Thread:    thread,
				Room:      roomPtr,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
			},
		}

	case "send":
		m := natsInputAsMap(input)
		var envObj *envelope.Envelope
		switch ev := m["envelope"].(type) {
		case *envelope.Envelope:
			envObj = ev
		case envelope.Envelope:
			cp := ev
			envObj = &cp
		default:
			if ev != nil {
				if raw, err := json.Marshal(ev); err == nil {
					var parsed envelope.Envelope
					dec := json.NewDecoder(bytes.NewReader(raw))
					dec.UseNumber()
					if dec.Decode(&parsed) == nil {
						envObj = &parsed
					}
				}
			}
		}
		var envProto *agentbusv2.Envelope
		if envObj != nil {
			var err error
			envProto, err = natsEnvelopeToProto(envObj)
			if err != nil {
				return nil, nil, err
			}
		}
		sysFlag, _ := m["system"].(bool)
		_, hasRecips := m["recipients"]
		recips := natsToStringSlice(m["recipients"])
		if len(recips) > 0 {
			hasRecips = true
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_Send{
			Send: &agentbusv2.SendRequest{
				Envelope:      envProto,
				Recipients:    recips,
				System:        sysFlag,
				HasRecipients: hasRecips,
			},
		}

	case "create", "create_room":
		cr := &agentbusv2.CreateRoomRequest{Protocol: pbProtoRef}
		switch in := input.(type) {
		case CreateRoomInput:
			cr.Name = in.Name
			cr.Purpose = in.Purpose
			cr.Subject = natsCloneStrPtr(in.Subject)
			cr.Private = in.Private
			cr.Refs = slices.Clone(in.Refs)
			if in.ReplayOnJoin != nil {
				u := uint32(max(0, *in.ReplayOnJoin))
				cr.ReplayOnJoin = &u
			}
		case *CreateRoomInput:
			if in != nil {
				cr.Name = in.Name
				cr.Purpose = in.Purpose
				cr.Subject = natsCloneStrPtr(in.Subject)
				cr.Private = in.Private
				cr.Refs = slices.Clone(in.Refs)
				if in.ReplayOnJoin != nil {
					u := uint32(max(0, *in.ReplayOnJoin))
					cr.ReplayOnJoin = &u
				}
			}
		default:
			m := natsInputAsMap(input)
			cr.Name, _ = m["name"].(string)
			cr.Purpose, _ = m["purpose"].(string)
			if s, ok := m["subject"].(string); ok {
				cr.Subject = &s
			}
			cr.Private, _ = m["private"].(bool)
			cr.Refs = natsToStringSlice(m["refs"])
			if v, ok := natsToUint64(m["replay_on_join"]); ok && v <= math.MaxUint32 {
				u := uint32(v)
				cr.ReplayOnJoin = &u
			}
			if cr.Protocol == nil {
				cr.Protocol = natsProtoRefFromAny(m["protocol"])
			}
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_CreateRoom{CreateRoom: cr}

	case "update", "update_room":
		upd := &agentbusv2.UpdateRoomRequest{Protocol: pbProtoRef}
		switch in := input.(type) {
		case UpdateRoomInput:
			upd.Name = in.Name
			upd.Purpose = natsCloneStrPtr(in.Purpose)
			upd.Subject = natsCloneStrPtr(in.Subject)
			if len(in.Refs) > 0 {
				upd.ReplaceRefs = true
				upd.Refs = slices.Clone(in.Refs)
			}
			if in.ReplayOnJoin != nil {
				u := uint32(max(0, *in.ReplayOnJoin))
				upd.ReplayOnJoin = &u
			}
		case *UpdateRoomInput:
			if in != nil {
				upd.Name = in.Name
				upd.Purpose = natsCloneStrPtr(in.Purpose)
				upd.Subject = natsCloneStrPtr(in.Subject)
				if len(in.Refs) > 0 {
					upd.ReplaceRefs = true
					upd.Refs = slices.Clone(in.Refs)
				}
				if in.ReplayOnJoin != nil {
					u := uint32(max(0, *in.ReplayOnJoin))
					upd.ReplayOnJoin = &u
				}
			}
		default:
			m := natsInputAsMap(input)
			upd.Name, _ = m["name"].(string)
			if p, ok := m["purpose"].(string); ok {
				upd.Purpose = &p
			}
			if sub, hasSub := m["subject"]; hasSub {
				if sub == nil {
					upd.ClearSubject = true
				} else if ss, ok := sub.(string); ok {
					upd.Subject = &ss
				}
			}
			if rawRefs, hasRefs := m["refs"]; hasRefs {
				upd.ReplaceRefs = true
				upd.Refs = natsToStringSlice(rawRefs)
			}
			if v, ok := natsToUint64(m["replay_on_join"]); ok && v <= math.MaxUint32 {
				u := uint32(v)
				upd.ReplayOnJoin = &u
			}
			if upd.Protocol == nil {
				upd.Protocol = natsProtoRefFromAny(m["protocol"])
			}
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_UpdateRoom{UpdateRoom: upd}

	case "invite":
		m := natsInputAsMap(input)
		room, _ := m["name"].(string)
		if room == "" {
			room, _ = m["room"].(string)
		}
		targets := natsToStringSlice(m["addresses"])
		if len(targets) == 0 {
			targets = natsToStringSlice(m["targets"])
		}
		pr := pbProtoRef
		if pr == nil {
			pr = natsProtoRefFromAny(m["protocol"])
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_Invite{
			Invite: &agentbusv2.InviteRequest{
				Room:     room,
				Targets:  targets,
				Protocol: pr,
			},
		}

	case "join", "join_room":
		req.Payload = &agentbusv2.AuthorityRPCRequest_JoinRoom{JoinRoom: natsRoomActionFromInput(input, pbProtoRef)}

	case "leave", "leave_room":
		req.Payload = &agentbusv2.AuthorityRPCRequest_LeaveRoom{LeaveRoom: natsRoomActionFromInput(input, pbProtoRef)}

	case "archive", "archive_room":
		req.Payload = &agentbusv2.AuthorityRPCRequest_ArchiveRoom{ArchiveRoom: natsRoomActionFromInput(input, pbProtoRef)}

	case "members":
		m := natsInputAsMap(input)
		room, _ := m["name"].(string)
		if room == "" {
			room, _ = m["room"].(string)
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_Members{
			Members: &agentbusv2.MembersRequest{Room: room},
		}

	case "lookup":
		m := natsInputAsMap(input)
		name, _ := m["name"].(string)
		req.Payload = &agentbusv2.AuthorityRPCRequest_Lookup{
			Lookup: &agentbusv2.LookupRequest{Name: name},
		}

	case "list", "list_rooms":
		m := natsInputAsMap(input)
		state, _ := m["state"].(string)
		req.Payload = &agentbusv2.AuthorityRPCRequest_ListRooms{
			ListRooms: &agentbusv2.ListRoomsRequest{State: state},
		}

	case "protocol_barrier":
		req.Payload = &agentbusv2.AuthorityRPCRequest_ProtocolBarrier{
			ProtocolBarrier: &agentbusv2.ProtocolBarrierRequest{},
		}

	case "archived_history":
		m := natsInputAsMap(input)
		room, _ := m["room"].(string)
		if room == "" {
			room, _ = m["name"].(string)
		}
		logID, _ := m["log"].(string)
		beforeSeq, _ := natsToUint64(m["before_seq"])
		afterSeq, _ := natsToUint64(m["after_seq"])
		var limit uint32
		if lim, ok := natsToUint64(m["limit"]); ok && lim <= math.MaxUint32 {
			limit = uint32(lim)
		}
		req.Payload = &agentbusv2.AuthorityRPCRequest_ArchivedHistory{
			ArchivedHistory: &agentbusv2.ArchivedRoomHistoryRequest{
				Room:      room,
				Log:       logID,
				BeforeSeq: beforeSeq,
				AfterSeq:  afterSeq,
				Limit:     limit,
			},
		}
	}

	return req, canonicalInputFromProtoRPC(req), nil
}

func natsRoomActionFromInput(input any, pbProtoRef *agentbusv2.ProtocolRef) *agentbusv2.RoomActionRequest {
	m := natsInputAsMap(input)
	room, _ := m["name"].(string)
	if room == "" {
		room, _ = m["room"].(string)
	}
	pr := pbProtoRef
	if pr == nil {
		pr = natsProtoRefFromAny(m["protocol"])
	}
	var replayLast uint32
	if v, ok := natsToUint64(m["replay_last"]); ok && v <= math.MaxUint32 {
		replayLast = uint32(v)
	}
	return &agentbusv2.RoomActionRequest{
		Room:       room,
		Protocol:   pr,
		ReplayLast: replayLast,
	}
}

func canonicalInputFromProtoRPC(req *agentbusv2.AuthorityRPCRequest) map[string]any {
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
				input["envelope"] = natsEnvelopeFromProto(p.Send.Envelope)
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
				input["protocol"] = natsProtoRefToMap(p.CreateRoom.Protocol)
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
				input["protocol"] = natsProtoRefToMap(p.UpdateRoom.Protocol)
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
				input["protocol"] = natsProtoRefToMap(p.Invite.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_JoinRoom:
		if p.JoinRoom != nil {
			input["name"] = p.JoinRoom.Room
			if p.JoinRoom.Protocol != nil {
				input["protocol"] = natsProtoRefToMap(p.JoinRoom.Protocol)
			}
			if p.JoinRoom.ReplayLast > 0 {
				input["replay_last"] = p.JoinRoom.ReplayLast
			}
		}
	case *agentbusv2.AuthorityRPCRequest_LeaveRoom:
		if p.LeaveRoom != nil {
			input["name"] = p.LeaveRoom.Room
			if p.LeaveRoom.Protocol != nil {
				input["protocol"] = natsProtoRefToMap(p.LeaveRoom.Protocol)
			}
		}
	case *agentbusv2.AuthorityRPCRequest_ArchiveRoom:
		if p.ArchiveRoom != nil {
			input["name"] = p.ArchiveRoom.Room
			if p.ArchiveRoom.Protocol != nil {
				input["protocol"] = natsProtoRefToMap(p.ArchiveRoom.Protocol)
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

func (n *NatsAdapter) protoRPCResultToJSON(op string, resp *agentbusv2.AuthorityRPCResponse) (json.RawMessage, error) {
	if resp == nil {
		return json.RawMessage("null"), nil
	}
	var val any
	switch r := resp.Result.(type) {
	case *agentbusv2.AuthorityRPCResponse_Health:
		m := map[string]any{}
		if r.Health != nil {
			m["ok"] = r.Health.Ok
			if r.Health.Namespace != "" {
				m["namespace"] = r.Health.Namespace
			}
			if len(r.Health.WireCodecs) > 0 {
				m["wire_codecs"] = slices.Clone(r.Health.WireCodecs)
			}
			if r.Health.ActiveWireCodec != "" {
				m["active_wire_codec"] = r.Health.ActiveWireCodec
			}
		}
		val = m

	case *agentbusv2.AuthorityRPCResponse_Tail:
		if r.Tail != nil {
			val = r.Tail.Cursor
		} else {
			val = ""
		}

	case *agentbusv2.AuthorityRPCResponse_History:
		msgs := make([]map[string]any, 0)
		var more bool
		var nextCursor string
		var archivedBefore uint64
		if r.History != nil {
			more = r.History.HasMore
			nextCursor = r.History.NextCursor
			archivedBefore = r.History.ArchivedBeforeSeq
			for _, row := range r.History.Rows {
				if row == nil {
					continue
				}
				entry := map[string]any{
					"cursor": row.Cursor,
				}
				if row.Seq > 0 {
					entry["seq"] = row.Seq
				}
				if row.Envelope != nil {
					entry["envelope"] = natsEnvelopeFromProto(row.Envelope)
				}
				msgs = append(msgs, entry)
			}
		}
		m := map[string]any{
			"messages": msgs,
			"more":     more,
		}
		if nextCursor != "" {
			m["next_cursor"] = nextCursor
		}
		if archivedBefore > 0 {
			m["archived_before_seq"] = archivedBefore
		}
		val = m

	case *agentbusv2.AuthorityRPCResponse_Send:
		rcp := SendReceipt{
			Adapter:   n.name,
			Delivered: []string{},
		}
		if r.Send != nil {
			rcp.ID = r.Send.Id
			rcp.Duplicate = r.Send.Duplicate
			if r.Send.Ref != "" {
				rcp.Ref = r.Send.Ref
			} else if r.Send.Id != "" {
				rcp.Ref = fmt.Sprintf("nats:%s/%s", n.paths.Namespace, r.Send.Id)
			}
			if len(r.Send.Delivered) > 0 {
				rcp.Delivered = slices.Clone(r.Send.Delivered)
			}
		}
		val = rcp

	case *agentbusv2.AuthorityRPCResponse_CreateRoom:
		res := CreateRoomResult{}
		if r.CreateRoom != nil {
			res.Created = r.CreateRoom.Created
			if r.CreateRoom.Room != nil {
				res.Room = n.natsRoomFromProto(r.CreateRoom.Room)
			}
		}
		val = res

	case *agentbusv2.AuthorityRPCResponse_UpdateRoom:
		if r.UpdateRoom != nil && r.UpdateRoom.Room != nil {
			val = n.natsRoomFromProto(r.UpdateRoom.Room)
		} else {
			val = nil
		}

	case *agentbusv2.AuthorityRPCResponse_Invite:
		outcomes := make([]InviteOutcome, 0)
		if r.Invite != nil {
			for _, addr := range r.Invite.Invited {
				outcomes = append(outcomes, InviteOutcome{Address: addr, Status: "invited"})
			}
			for _, f := range r.Invite.Failed {
				if f == nil {
					continue
				}
				reason := f.Reason
				if reason == "" {
					reason = "failed"
				}
				outcomes = append(outcomes, InviteOutcome{Address: f.Target, Status: reason})
			}
		}
		val = outcomes

	case *agentbusv2.AuthorityRPCResponse_JoinRoom:
		if r.JoinRoom != nil && r.JoinRoom.Room != nil {
			rm := n.natsRoomFromProto(r.JoinRoom.Room)
			if len(r.JoinRoom.Replayed) > 0 {
				replayed := make([]HistoryRow, 0, len(r.JoinRoom.Replayed))
				for _, row := range r.JoinRoom.Replayed {
					if row == nil {
						continue
					}
					replayed = append(replayed, HistoryRow{
						Seq:      row.Seq,
						Cursor:   row.Cursor,
						Envelope: natsEnvelopeFromProto(row.Envelope),
					})
				}
				val = JoinRoomResult{Room: rm, Replayed: replayed}
			} else {
				val = rm
			}
		} else {
			val = nil
		}

	case *agentbusv2.AuthorityRPCResponse_LeaveRoom:
		if r.LeaveRoom != nil && r.LeaveRoom.Room != nil {
			val = n.natsRoomFromProto(r.LeaveRoom.Room)
		} else {
			val = nil
		}

	case *agentbusv2.AuthorityRPCResponse_ArchiveRoom:
		if r.ArchiveRoom != nil && r.ArchiveRoom.Room != nil {
			val = n.natsRoomFromProto(r.ArchiveRoom.Room)
		} else {
			val = nil
		}

	case *agentbusv2.AuthorityRPCResponse_Members:
		members := make([]RoomMember, 0)
		if r.Members != nil {
			for _, m := range r.Members.Members {
				if m == nil {
					continue
				}
				members = append(members, RoomMember{
					Address: m.Address,
					Status:  m.Status,
					At:      m.At,
				})
			}
		}
		val = members

	case *agentbusv2.AuthorityRPCResponse_Lookup:
		if r.Lookup != nil && r.Lookup.Found && r.Lookup.Room != nil {
			val = n.natsRoomFromProto(r.Lookup.Room)
		} else {
			return json.RawMessage("null"), nil
		}

	case *agentbusv2.AuthorityRPCResponse_ListRooms:
		rooms := make([]Room, 0)
		if r.ListRooms != nil {
			for _, rm := range r.ListRooms.Rooms {
				if rm != nil {
					rooms = append(rooms, n.natsRoomFromProto(rm))
				}
			}
		}
		val = rooms

	case *agentbusv2.AuthorityRPCResponse_ProtocolBarrier:
		m := map[string]any{}
		if r.ProtocolBarrier != nil {
			m["ok"] = r.ProtocolBarrier.Ok
			if r.ProtocolBarrier.Revision != "" {
				m["revision"] = r.ProtocolBarrier.Revision
			}
			if r.ProtocolBarrier.Sequence > 0 {
				m["sequence"] = r.ProtocolBarrier.Sequence
			}
			if r.ProtocolBarrier.ActiveWireCodec != "" {
				m["active_wire_codec"] = r.ProtocolBarrier.ActiveWireCodec
			}
		}
		val = m

	default:
		if op == "lookup" {
			return json.RawMessage("null"), nil
		}
		return json.RawMessage("null"), nil
	}

	b, err := json.Marshal(val)
	if err != nil {
		return nil, errors.Wrap("bad_response", "encode RPC result JSON", err)
	}
	return json.RawMessage(b), nil
}

func (n *NatsAdapter) natsRoomFromProto(p *agentbusv2.Room) Room {
	if p == nil {
		return Room{Refs: []string{}}
	}
	refs := []string{}
	if len(p.Refs) > 0 {
		refs = slices.Clone(p.Refs)
	}
	createdAt := p.CreatedAt
	if createdAt == "" && p.CreatedUnixNs != 0 {
		createdAt = time.Unix(0, p.CreatedUnixNs).UTC().Format(wireISOTimeLayout)
	}
	archivedAt := natsCloneStrPtr(p.ArchivedAt)
	if archivedAt == nil && p.ArchivedUnixNs != 0 {
		s := time.Unix(0, p.ArchivedUnixNs).UTC().Format(wireISOTimeLayout)
		archivedAt = &s
	}
	state := ""
	switch p.State {
	case agentbusv2.RoomState_ROOM_STATE_OPEN:
		state = "open"
	case agentbusv2.RoomState_ROOM_STATE_ARCHIVED:
		state = "archived"
	}
	rm := Room{
		ID:           p.Name,
		Name:         p.Name,
		Purpose:      p.Purpose,
		Subject:      natsCloneStrPtr(p.Subject),
		Private:      p.Private,
		Owner:        p.Owner,
		State:        state,
		CreatedAt:    createdAt,
		ReplayOnJoin: int(p.ReplayOnJoin),
		ArchivedAt: archivedAt,
		Address:    fmt.Sprintf("nats:%s/%s", n.paths.Namespace, p.Name),
		Refs:       refs,
	}
	return rm
}

func natsEnvelopeToProto(e *envelope.Envelope) (*agentbusv2.Envelope, error) {
	if e == nil {
		return nil, nil
	}
	needs := agentbusv2.Needs_NEEDS_UNSPECIFIED
	switch strings.ToLower(strings.TrimSpace(e.Needs)) {
	case "none":
		needs = agentbusv2.Needs_NEEDS_NONE
	case "ack":
		needs = agentbusv2.Needs_NEEDS_ACK
	case "answer":
		needs = agentbusv2.Needs_NEEDS_ANSWER
	}
	var tsNs int64
	if e.TS != "" {
		if t, err := time.Parse(time.RFC3339Nano, e.TS); err == nil {
			tsNs = t.UTC().UnixNano()
		} else if t, err := time.Parse(time.RFC3339, e.TS); err == nil {
			tsNs = t.UTC().UnixNano()
		}
	}
	out := &agentbusv2.Envelope{
		Id:       e.ID,
		Room:     natsCloneStrPtr(e.Room),
		Thread:   e.Thread,
		From:     e.From,
		To:       e.To,
		Marker:   e.Marker,
		Subject:  e.Subject,
		Body:     e.Body,
		ReplyTo:  natsCloneStrPtr(e.ReplyTo),
		Needs:    needs,
		Ts:       e.TS,
		TsUnixNs: tsNs,
		Ttl:      natsCloneF64Ptr(e.TTL),
		V:        natsCloneStrPtr(e.V),
		Protocol: natsProtocolRefToProto(e.Protocol),
	}
	if len(e.Refs) > 0 {
		out.Refs = slices.Clone(e.Refs)
	}
	if len(e.Via) > 0 {
		out.Via = slices.Clone(e.Via)
	}
	if len(e.ProtocolFields) > 0 {
		pf := make(map[string]*agentbusv2.FieldValue, len(e.ProtocolFields))
		for k, v := range e.ProtocolFields {
			fv, err := natsFieldValueToProto(v)
			if err != nil {
				return nil, err
			}
			pf[k] = fv
		}
		out.ProtocolFields = pf
	}
	if e.SessionAuth != nil {
		sa := &agentbusv2.SessionAuth{
			Id:           e.SessionAuth.ID,
			SignatureB64: e.SessionAuth.Sig,
		}
		if e.SessionAuth.Sig != "" {
			if raw, err := base64.StdEncoding.DecodeString(e.SessionAuth.Sig); err == nil && len(raw) == ed25519.SignatureSize {
				sa.Signature = raw
			}
		}
		out.SessionAuth = sa
	}
	return out, nil
}

func natsEnvelopeFromProto(p *agentbusv2.Envelope) *envelope.Envelope {
	if p == nil {
		return nil
	}
	refs := []string{}
	if len(p.Refs) > 0 {
		refs = slices.Clone(p.Refs)
	}
	via := []string{}
	if len(p.Via) > 0 {
		via = slices.Clone(p.Via)
	}
	needs := ""
	switch p.Needs {
	case agentbusv2.Needs_NEEDS_NONE:
		needs = "none"
	case agentbusv2.Needs_NEEDS_ACK:
		needs = "ack"
	case agentbusv2.Needs_NEEDS_ANSWER:
		needs = "answer"
	}
	ts := p.Ts
	if ts == "" && p.TsUnixNs != 0 {
		ts = time.Unix(0, p.TsUnixNs).UTC().Format(wireISOTimeLayout)
	}
	out := &envelope.Envelope{
		ID:       p.Id,
		Room:     natsCloneStrPtr(p.Room),
		Thread:   p.Thread,
		From:     p.From,
		To:       p.To,
		Marker:   p.Marker,
		Subject:  p.Subject,
		Body:     p.Body,
		Refs:     refs,
		ReplyTo:  natsCloneStrPtr(p.ReplyTo),
		Needs:    needs,
		TS:       ts,
		TTL:      natsCloneF64Ptr(p.Ttl),
		Via:      via,
		V:        natsCloneStrPtr(p.V),
		Protocol: natsProtocolRefFromProto(p.Protocol),
	}
	if len(p.ProtocolFields) > 0 {
		pf := make(map[string]any, len(p.ProtocolFields))
		for k, v := range p.ProtocolFields {
			pf[k] = natsFieldValueFromProto(v)
		}
		out.ProtocolFields = pf
	}
	if p.SessionAuth != nil {
		sig := p.SessionAuth.SignatureB64
		if sig == "" && len(p.SessionAuth.Signature) > 0 {
			sig = base64.StdEncoding.EncodeToString(p.SessionAuth.Signature)
		}
		out.SessionAuth = &envelope.SessionAuth{
			ID:  p.SessionAuth.Id,
			Sig: sig,
		}
	}
	return out
}

func natsFieldValueToProto(v any) (*agentbusv2.FieldValue, error) {
	switch tv := v.(type) {
	case string:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_StringValue{StringValue: tv}}, nil
	case bool:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_BoolValue{BoolValue: tv}}, nil
	case int:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case int8:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case int16:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case int32:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case int64:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: tv}}, nil
	case uint:
		if uint64(tv) > math.MaxInt64 {
			return nil, errors.New("invalid_envelope", "protocol_fields integer exceeds int64 range")
		}
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case uint8:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case uint16:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case uint32:
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case uint64:
		if tv > math.MaxInt64 {
			return nil, errors.New("invalid_envelope", "protocol_fields integer exceeds int64 range")
		}
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) || math.Trunc(tv) != tv || tv < -envelope.MaxSafeInteger || tv > envelope.MaxSafeInteger {
			return nil, errors.New("invalid_envelope", "protocol_fields numeric value must be a safe integer")
		}
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(tv)}}, nil
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			if n < -envelope.MaxSafeInteger || n > envelope.MaxSafeInteger {
				return nil, errors.New("invalid_envelope", "protocol_fields numeric value must be a safe integer")
			}
			return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: n}}, nil
		}
		f, err := tv.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < -envelope.MaxSafeInteger || f > envelope.MaxSafeInteger {
			return nil, errors.New("invalid_envelope", "protocol_fields numeric value must be a safe integer")
		}
		return &agentbusv2.FieldValue{Value: &agentbusv2.FieldValue_IntValue{IntValue: int64(f)}}, nil
	default:
		return nil, errors.New("invalid_envelope", fmt.Sprintf("unsupported protocol_fields value type %T", v))
	}
}

func natsFieldValueFromProto(fv *agentbusv2.FieldValue) any {
	if fv == nil {
		return nil
	}
	switch v := fv.Value.(type) {
	case *agentbusv2.FieldValue_StringValue:
		return v.StringValue
	case *agentbusv2.FieldValue_IntValue:
		return v.IntValue
	case *agentbusv2.FieldValue_BoolValue:
		return v.BoolValue
	default:
		return nil
	}
}

func natsProtocolRefToProto(r *envelope.ProtocolRef) *agentbusv2.ProtocolRef {
	if r == nil {
		return nil
	}
	var seq uint64
	if r.Sequence > 0 {
		seq = uint64(r.Sequence)
	}
	return &agentbusv2.ProtocolRef{
		Id:       r.ID,
		Sequence: seq,
		Revision: r.Revision,
		Digest:   r.Digest,
	}
}

func natsProtocolRefFromProto(p *agentbusv2.ProtocolRef) *envelope.ProtocolRef {
	if p == nil {
		return nil
	}
	return &envelope.ProtocolRef{
		ID:       p.Id,
		Sequence: int(p.Sequence),
		Revision: p.Revision,
		Digest:   p.Digest,
	}
}

func natsProtoRefToMap(p *agentbusv2.ProtocolRef) map[string]any {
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

func natsProtoRefFromAny(v any) *agentbusv2.ProtocolRef {
	switch tv := v.(type) {
	case *envelope.ProtocolRef:
		return natsProtocolRefToProto(tv)
	case envelope.ProtocolRef:
		return natsProtocolRefToProto(&tv)
	case map[string]any:
		if tv == nil {
			return nil
		}
		id, _ := tv["id"].(string)
		rev, _ := tv["revision"].(string)
		dig, _ := tv["digest"].(string)
		seq, _ := natsToUint64(tv["sequence"])
		return &agentbusv2.ProtocolRef{
			Id:       id,
			Sequence: seq,
			Revision: rev,
			Digest:   dig,
		}
	default:
		return nil
	}
}

func natsInputAsMap(input any) map[string]any {
	if m, ok := input.(map[string]any); ok && m != nil {
		return m
	}
	if input == nil {
		return map[string]any{}
	}
	b, err := json.Marshal(input)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	_ = dec.Decode(&m)
	return m
}

func natsCloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func natsCloneF64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func natsToInt64(v any) (int64, bool) {
	switch tv := v.(type) {
	case int:
		return int64(tv), true
	case int32:
		return int64(tv), true
	case int64:
		return tv, true
	case uint32:
		return int64(tv), true
	case uint64:
		if tv <= math.MaxInt64 {
			return int64(tv), true
		}
		return 0, false
	case float64:
		if math.IsNaN(tv) || math.IsInf(tv, 0) || math.Trunc(tv) != tv {
			return 0, false
		}
		return int64(tv), true
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return n, true
		}
		if f, err := tv.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			return int64(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func natsToUint64(v any) (uint64, bool) {
	n, ok := natsToInt64(v)
	if !ok || n < 0 {
		return 0, false
	}
	return uint64(n), true
}

func natsToStringSlice(v any) []string {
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
