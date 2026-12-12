package extensions

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/secrets"
)

const (
	SubprocessProtocolVersion = 1
	maxStderrRingLines        = 200
	maxSubprocessSeen         = 4096
)

var (
	sha256Hex64Re    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	baseAllowEnvKeys = []string{
		"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ",
		"TMPDIR", "TMP", "TEMP", "TERM", "SYSTEMROOT", "COMSPEC",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
	}
	interpretersSet = map[string]struct{}{
		"node": {}, "python": {}, "python3": {}, "deno": {},
		"bun": {}, "ruby": {}, "perl": {}, "sh": {}, "bash": {}, "zsh": {},
	}
)

// SubprocessOptions configures NewSubprocessExtension.
type SubprocessOptions struct {
	Name              string
	Mode              string
	Projection        EventProjection
	Command           string
	Args              []string
	Cwd               string
	SHA256            string
	SHA256File        string
	EnvVars           []string
	Env               map[string]string
	ExtensionConfig   map[string]any
	TimeoutMS         int
	ShutdownTimeoutMS int
	MaxFrameBytes     int
	MaxInboundQueue   int
	Capabilities      *Capabilities
	Rooms             []string
	Markers           []string
	Enabled           *bool
}

type rpcPending struct {
	ch chan rpcResponse
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

// SubprocessExtension executes an out-of-process worker over newline-delimited JSON-RPC 2.0 v1.
type SubprocessExtension struct {
	mu                sync.Mutex
	name              string
	mode              string
	projection        EventProjection
	enabled           bool
	rooms             []string
	markers           []string
	command           string
	args              []string
	cwd               string
	sha256Hex         string
	sha256File        string
	envVars           []string
	env               map[string]string
	extensionConfig   map[string]any
	timeoutMS         int
	shutdownTimeoutMS int
	maxFrameBytes     int
	maxInboundQueue   int
	caps              Capabilities
	supportsBatch     bool
	supportsPollIn    bool

	cmd          *exec.Cmd
	stdin        io.WriteCloser
	alive        bool
	started      bool
	stopping     bool
	exitDetail   string
	nextID       int64
	pending      map[int64]rpcPending
	inboundQueue []InboundItem
	seen         map[string]struct{}
	seenOrder    []string
	seenHead     int
	stderrLines  []string
	extCtx       ExtensionContext
	exitCh       chan struct{}
}

// NewSubprocessExtension validates options and constructs a SubprocessExtension.
func NewSubprocessExtension(opts SubprocessOptions) (*SubprocessExtension, error) {
	name := opts.Name
	if name == "" {
		name = "subprocess"
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeReplicate
	}
	if !opts.Projection.validFor(mode) {
		return nil, buserr.New("bad_config", "subprocess projection must be metrics and requires tap mode")
	}
	if strings.TrimSpace(opts.Command) == "" {
		return nil, buserr.New("bad_config", fmt.Sprintf("subprocess extension %q requires a non-empty command", name))
	}
	for _, k := range opts.EnvVars {
		if !envVarNameRe.MatchString(k) {
			return nil, buserr.New("bad_config", fmt.Sprintf("subprocess extension %q invalid env_vars entry %q", name, k))
		}
	}
	shaHex := strings.ToLower(strings.TrimSpace(opts.SHA256))
	if shaHex != "" && !sha256Hex64Re.MatchString(shaHex) {
		return nil, buserr.New("bad_config", fmt.Sprintf("subprocess extension %q sha256 must be 64 lowercase hex characters", name))
	}
	caps := Capabilities{Replicate: mode != ModeTap, Ingest: mode == ModeBridge, Rooms: true, Tap: mode == ModeTap}
	if opts.Capabilities != nil {
		caps = *opts.Capabilities
	}
	timeoutMS := opts.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 15000
	}
	shutMS := opts.ShutdownTimeoutMS
	if shutMS <= 0 {
		shutMS = 5000
	}
	maxFrame := opts.MaxFrameBytes
	if maxFrame <= 0 {
		maxFrame = 1048576
	}
	maxQ := opts.MaxInboundQueue
	if maxQ <= 0 {
		maxQ = 1024
	}
	enabled := true
	if opts.Enabled != nil {
		enabled = *opts.Enabled
	}
	upperMarkers := make([]string, len(opts.Markers))
	for i, m := range opts.Markers {
		upperMarkers[i] = strings.ToUpper(m)
	}
	s := &SubprocessExtension{
		name:              name,
		mode:              mode,
		projection:        opts.Projection,
		enabled:           enabled,
		rooms:             slices.Clone(opts.Rooms),
		markers:           upperMarkers,
		command:           opts.Command,
		args:              slices.Clone(opts.Args),
		cwd:               opts.Cwd,
		sha256Hex:         shaHex,
		sha256File:        opts.SHA256File,
		envVars:           slices.Clone(opts.EnvVars),
		env:               opts.Env,
		extensionConfig:   opts.ExtensionConfig,
		timeoutMS:         timeoutMS,
		shutdownTimeoutMS: shutMS,
		maxFrameBytes:     maxFrame,
		maxInboundQueue:   maxQ,
		caps:              caps,
		pending:           make(map[int64]rpcPending),
		seen:              make(map[string]struct{}),
	}
	if err := CheckExtension(s); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SubprocessExtension) Name() string          { return s.name }
func (s *SubprocessExtension) Type() string          { return "subprocess" }
func (s *SubprocessExtension) Mode() string          { return s.mode }
func (s *SubprocessExtension) Enabled() bool         { return s.enabled }
func (s *SubprocessExtension) RoomFilters() []string { return s.rooms }
func (s *SubprocessExtension) MarkerFilters() []string {
	return s.markers
}
func (s *SubprocessExtension) Capabilities() Capabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.caps
}

func (s *SubprocessExtension) resolvePinTarget() (string, error) {
	baseDir := s.cwd
	if baseDir == "" {
		baseDir, _ = os.Getwd()
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(baseDir, p)
	}
	if s.sha256File != "" {
		return abs(s.sha256File), nil
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(s.command)), ".exe")
	if _, isInterp := interpretersSet[base]; isInterp {
		for _, a := range s.args {
			if a != "" && !strings.HasPrefix(a, "-") {
				return abs(a), nil
			}
		}
		return "", buserr.New("digest_mismatch", fmt.Sprintf("cannot verify sha256 pin for interpreter %q without a script path or sha256_file", base))
	}
	if !strings.ContainsAny(s.command, `/\`) {
		if resolved, err := exec.LookPath(s.command); err == nil {
			return resolved, nil
		}
	}
	return abs(s.command), nil
}

func verifySubprocessSHA256(filePath, expectedHex string) error {
	st, err := os.Stat(filePath)
	if err != nil {
		return buserr.New("digest_mismatch", fmt.Sprintf("could not stat pinned extension target %q: %s", filePath, secrets.ScrubText(err.Error())))
	}
	if !st.Mode().IsRegular() {
		return buserr.New("digest_mismatch", fmt.Sprintf("pinned extension target %q is not a regular file", filePath))
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return buserr.New("digest_mismatch", fmt.Sprintf("could not read pinned extension target %q: %s", filePath, secrets.ScrubText(err.Error())))
	}
	sum := sha256.Sum256(data)
	expBytes, _ := hex.DecodeString(expectedHex)
	if subtle.ConstantTimeCompare(sum[:], expBytes) != 1 {
		return buserr.New("digest_mismatch", fmt.Sprintf("sha256 digest mismatch for extension target %q", filepath.Base(filePath)))
	}
	return nil
}

func (s *SubprocessExtension) buildChildEnv() []string {
	return buildSafeChildEnv(s.env, s.envVars)
}

func buildSafeChildEnv(env map[string]string, extraKeys []string) []string {
	lookup := func(k string) (string, bool) {
		if env != nil {
			if v, ok := env[k]; ok {
				return v, true
			}
			if k == "PATH" {
				return os.LookupEnv(k)
			}
			return "", false
		}
		return os.LookupEnv(k)
	}
	baseSet := make(map[string]struct{}, len(baseAllowEnvKeys))
	for _, k := range baseAllowEnvKeys {
		baseSet[k] = struct{}{}
	}
	extraSet := make(map[string]struct{}, len(extraKeys))
	for _, k := range extraKeys {
		extraSet[k] = struct{}{}
	}
	var out []string
	seen := map[string]struct{}{}
	for _, k := range append(slices.Clone(baseAllowEnvKeys), extraKeys...) {
		if _, ok := seen[k]; ok {
			continue
		}
		if v, exists := lookup(k); exists {
			seen[k] = struct{}{}
			if _, isExtra := extraSet[k]; isExtra {
				if _, isBase := baseSet[k]; !isBase {
					secrets.RegisterSecret(v)
				}
			}
			out = append(out, k+"="+v)
		}
	}
	return out
}

func (s *SubprocessExtension) Start(ctx context.Context, extCtx ExtensionContext) error {
	s.mu.Lock()
	if s.started && s.alive {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	if s.sha256Hex != "" {
		target, err := s.resolvePinTarget()
		if err != nil {
			return err
		}
		if err := verifySubprocessSHA256(target, s.sha256Hex); err != nil {
			return err
		}
	}

	cmd := exec.Command(s.command, s.args...)
	configureProcessGroup(cmd)
	if s.cwd != "" {
		cmd.Dir = s.cwd
	}
	cmd.Env = s.buildChildEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return buserr.New("process_exited", fmt.Sprintf("subprocess extension %q failed: %s", s.name, secrets.ScrubText(err.Error())))
	}

	exitCh := make(chan struct{})
	s.mu.Lock()
	s.cmd = cmd
	s.stdin = stdin
	s.alive = true
	s.started = false
	s.stopping = false
	s.exitDetail = ""
	s.extCtx = extCtx
	s.exitCh = exitCh
	s.mu.Unlock()

	var pipesWG sync.WaitGroup
	pipesWG.Add(2)
	go func() {
		defer pipesWG.Done()
		s.readStdout(stdout)
	}()
	go func() {
		defer pipesWG.Done()
		s.readStderr(stderr)
	}()
	go s.waitChild(cmd, exitCh, &pipesWG)

	bb := extCtx.Backbone
	if bb == "" {
		bb = "nats"
	}
	initParams := map[string]any{
		"protocol_version": SubprocessProtocolVersion,
		"extension":        s.name,
		"mode":             s.mode,
		"backbone":         bb,
		"config":           s.extensionConfig,
	}
	if s.projection != "" {
		initParams["projection"] = s.projection
	}
	initRaw, err := s.rpcCall(ctx, "initialize", initParams, time.Duration(s.timeoutMS)*time.Millisecond)
	if err != nil {
		_ = s.Stop(context.Background())
		return err
	}
	var initRes struct {
		ProtocolVersion *int          `json:"protocol_version"`
		Capabilities    *Capabilities `json:"capabilities"`
		Batch           bool          `json:"batch"`
		SupportsBatch   bool          `json:"supports_batch"`
		PollInbound     bool          `json:"poll_inbound"`
		PollInboundAlt  bool          `json:"pollInbound"`
	}
	if err := json.Unmarshal(initRaw, &initRes); err != nil || initRes.Capabilities == nil {
		_ = s.Stop(context.Background())
		return buserr.New("bad_extension", fmt.Sprintf("subprocess extension %q returned invalid initialize response", s.name))
	}
	if initRes.ProtocolVersion != nil && *initRes.ProtocolVersion != SubprocessProtocolVersion {
		_ = s.Stop(context.Background())
		return buserr.New("unsupported_protocol", fmt.Sprintf("subprocess extension %q reported unsupported protocol_version %d", s.name, *initRes.ProtocolVersion))
	}

	s.mu.Lock()
	s.caps = *initRes.Capabilities
	s.supportsBatch = initRes.Batch || initRes.SupportsBatch
	s.supportsPollIn = initRes.PollInbound || initRes.PollInboundAlt
	s.started = true
	s.mu.Unlock()

	if err := CheckExtension(s); err != nil {
		_ = s.Stop(context.Background())
		return err
	}
	return nil
}

func (s *SubprocessExtension) readStdout(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), s.maxFrameBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var raw any
		if dec, err := canonical.DecodeRaw([]byte(line)); err == nil {
			if m, ok := canonical.DropUnsafeKeys(dec).(map[string]any); ok {
				raw = m
			}
		}
		m, ok := raw.(map[string]any)
		if !ok || m == nil {
			continue
		}
		if idRaw, hasID := m["id"]; hasID && idRaw != nil {
			var id int64
			switch v := idRaw.(type) {
			case json.Number:
				id, _ = v.Int64()
			case float64:
				id = int64(v)
			}
			s.mu.Lock()
			waiter, ok := s.pending[id]
			if ok {
				delete(s.pending, id)
			}
			s.mu.Unlock()
			if ok {
				if errObj, hasErr := m["error"].(map[string]any); hasErr && errObj != nil {
					msg, _ := errObj["message"].(string)
					code := "extension_error"
					if d, _ := errObj["data"].(map[string]any); d != nil {
						if c, ok := d["code"].(string); ok && c != "" {
							code = c
						}
					}
					waiter.ch <- rpcResponse{err: buserr.New(code, secrets.ScrubText(msg))}
				} else {
					resBytes, _ := json.Marshal(m["result"])
					waiter.ch <- rpcResponse{result: resBytes}
				}
			}
			continue
		}
		// Notification from worker (e.g. inbound push)
		if method, _ := m["method"].(string); method == "inbound" && s.projection == "" {
			params, _ := m["params"].(map[string]any)
			if params != nil {
				b, _ := json.Marshal(params)
				var item InboundItem
				if json.Unmarshal(b, &item) == nil {
					s.mu.Lock()
					if len(s.inboundQueue) < s.maxInboundQueue {
						s.inboundQueue = append(s.inboundQueue, item)
					}
					s.mu.Unlock()
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		if stderrors.Is(err, bufio.ErrTooLong) {
			s.rejectAllPending(buserr.New("frame_too_large", fmt.Sprintf("subprocess extension %q frame exceeded %d bytes", s.name, s.maxFrameBytes)))
		} else {
			s.rejectAllPending(buserr.New("process_exited", fmt.Sprintf("subprocess extension %q stdout error: %s", s.name, secrets.ScrubText(err.Error()))))
		}
	}
}

func (s *SubprocessExtension) readStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := secrets.ScrubText(sc.Text())
		if len(line) > 512 {
			line = line[:512]
		}
		s.mu.Lock()
		s.stderrLines = append(s.stderrLines, line)
		if len(s.stderrLines) > maxStderrRingLines {
			s.stderrLines = s.stderrLines[len(s.stderrLines)-maxStderrRingLines:]
		}
		s.mu.Unlock()
	}
}

// RecentStderr returns up to `limit` most recent secret-scrubbed stderr lines from the worker.
func (s *SubprocessExtension) RecentStderr(limit int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.stderrLines) == 0 {
		return []string{}
	}
	if limit <= 0 || limit >= len(s.stderrLines) {
		return slices.Clone(s.stderrLines)
	}
	return slices.Clone(s.stderrLines[len(s.stderrLines)-limit:])
}

// PID returns the OS process ID of the active worker process, or 0 if not running.
func (s *SubprocessExtension) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.alive || s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// ExitCh returns a channel closed when the current subprocess exits, or nil if never started.
func (s *SubprocessExtension) ExitCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCh
}

func (s *SubprocessExtension) waitChild(cmd *exec.Cmd, exitCh chan struct{}, pipesWG *sync.WaitGroup) {
	if pipesWG != nil {
		pipesWG.Wait()
	}
	err := cmd.Wait()
	s.mu.Lock()
	s.alive = false
	if err != nil {
		s.exitDetail = secrets.ScrubText(err.Error())
	} else {
		s.exitDetail = "exited with code 0"
	}
	lastErrLine := ""
	if len(s.stderrLines) > 0 {
		lastErrLine = s.stderrLines[len(s.stderrLines)-1]
	}
	stopping := s.stopping
	detail := s.exitDetail
	s.mu.Unlock()
	if stopping {
		s.rejectAllPending(buserr.New("process_exited", fmt.Sprintf("subprocess extension %q stopped", s.name)))
	} else {
		msg := fmt.Sprintf("subprocess extension %q exited unexpectedly (%s)", s.name, detail)
		if lastErrLine != "" {
			msg += ": " + lastErrLine
		}
		s.rejectAllPending(buserr.New("process_exited", msg))
	}
	close(exitCh)
}

func (s *SubprocessExtension) rejectAllPending(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, w := range s.pending {
		delete(s.pending, id)
		select {
		case w.ch <- rpcResponse{err: err}:
		default:
		}
	}
}

func (s *SubprocessExtension) rpcCall(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	s.mu.Lock()
	if !s.alive || s.stdin == nil {
		s.mu.Unlock()
		return nil, buserr.New("process_exited", fmt.Sprintf("subprocess extension %q is not running", s.name))
	}
	s.nextID++
	id := s.nextID
	ch := make(chan rpcResponse, 1)
	s.pending[id] = rpcPending{ch: ch}
	line, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, err
	}
	line = append(line, '\n')
	_, wErr := s.stdin.Write(line)
	s.mu.Unlock()
	if wErr != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, buserr.New("process_exited", secrets.ScrubText(wErr.Error()))
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, buserr.Wrap("aborted", "subprocess rpc canceled", ctx.Err())
	case <-timer.C:
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, buserr.New("timeout", fmt.Sprintf("subprocess extension %q %s timed out", s.name, method))
	case res := <-ch:
		return res.result, res.err
	}
}

func (s *SubprocessExtension) rpcNotify(method string, params any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.alive || s.stdin == nil {
		return
	}
	line, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return
	}
	_, _ = s.stdin.Write(append(line, '\n'))
}

func (s *SubprocessExtension) wasDelivered(key string) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seen[key]
	return ok
}

// Retain the same bounded FIFO as the Node worker. Commit keys only after
// successful RPCs so a failed batch or its undelivered suffix can be retried.
func (s *SubprocessExtension) rememberDelivered(keys ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		if _, exists := s.seen[key]; key == "" || exists {
			continue
		}
		if len(s.seenOrder) == maxSubprocessSeen {
			delete(s.seen, s.seenOrder[s.seenHead])
			s.seenOrder[s.seenHead] = key
			s.seenHead = (s.seenHead + 1) % maxSubprocessSeen
		} else {
			s.seenOrder = append(s.seenOrder, key)
		}
		s.seen[key] = struct{}{}
	}
}

func (s *SubprocessExtension) OnEvent(ctx context.Context, ev BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	s.mu.Lock()
	okRun := s.started && s.alive
	s.mu.Unlock()
	if !okRun {
		return nil, buserr.New("process_exited", fmt.Sprintf("subprocess extension %q is not running", s.name))
	}
	if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, s.name) {
		return map[string]any{"skipped": true, "reason": "loop"}, nil
	}
	key := eventDedupeKey(ev)
	if s.wasDelivered(key) {
		return map[string]any{"skipped": true, "duplicate": true}, nil
	}
	rawRes, err := s.rpcCall(ctx, "event", eventParams{Event: s.eventPayload(ev)}, time.Duration(s.timeoutMS)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	s.rememberDelivered(key)
	var out map[string]any
	if json.Unmarshal(rawRes, &out) == nil && out != nil {
		return out, nil
	}
	return map[string]any{"delivered": true}, nil
}

// OnBatch delivers events via `eventBatch` when supported by the worker, otherwise falls back to sequential `event`.
func (s *SubprocessExtension) OnBatch(ctx context.Context, events []BackboneEvent, _ ExtensionContext) (map[string]any, error) {
	s.mu.Lock()
	okRun := s.started && s.alive
	supBatch := s.supportsBatch
	s.mu.Unlock()
	if !okRun {
		return nil, buserr.New("process_exited", fmt.Sprintf("subprocess extension %q is not running", s.name))
	}
	var filtered []subprocessEvent
	var keys []string
	pending := make(map[string]struct{}, len(events))
	for _, ev := range events {
		if ev.Kind == "post" && ev.Envelope != nil && HasVia(ev.Envelope, s.name) {
			continue
		}
		key := eventDedupeKey(ev)
		if key != "" {
			if _, inBatch := pending[key]; inBatch || s.wasDelivered(key) {
				continue
			}
			pending[key] = struct{}{}
		}
		filtered = append(filtered, s.eventPayload(ev))
		keys = append(keys, key)
	}
	if len(filtered) == 0 {
		return map[string]any{"delivered": 0}, nil
	}
	if supBatch {
		rawRes, err := s.rpcCall(ctx, "eventBatch", batchParams{Events: filtered}, time.Duration(s.timeoutMS)*time.Millisecond)
		if err != nil {
			return nil, err
		}
		s.rememberDelivered(keys...)
		var out map[string]any
		if json.Unmarshal(rawRes, &out) == nil && out != nil {
			return out, nil
		}
		return map[string]any{"delivered": len(filtered)}, nil
	}
	for i, ev := range filtered {
		if _, err := s.rpcCall(ctx, "event", eventParams{Event: ev}, time.Duration(s.timeoutMS)*time.Millisecond); err != nil {
			return nil, err
		}
		s.rememberDelivered(keys[i])
	}
	return map[string]any{"delivered": len(filtered)}, nil
}

func (s *SubprocessExtension) PollInbound(ctx context.Context, _ ExtensionContext) (*InboundPollResult, error) {
	if s.projection != "" {
		return &InboundPollResult{}, nil
	}
	s.mu.Lock()
	items := slices.Clone(s.inboundQueue)
	s.inboundQueue = nil
	alive := s.alive
	supPoll := s.supportsPollIn
	s.mu.Unlock()

	if alive && supPoll {
		rawRes, err := s.rpcCall(ctx, "pollInbound", map[string]any{"extension": s.name}, time.Duration(s.timeoutMS)*time.Millisecond)
		if err != nil {
			return nil, err
		}
		var pollArr []InboundItem
		if json.Unmarshal(rawRes, &pollArr) == nil {
			items = append(items, pollArr...)
		} else {
			var obj struct {
				Items []InboundItem `json:"items"`
			}
			if json.Unmarshal(rawRes, &obj) == nil {
				items = append(items, obj.Items...)
			}
		}
	}
	return &InboundPollResult{Items: items}, nil
}

func (s *SubprocessExtension) AckInbound(_ context.Context, items []InboundItem, _ ExtensionContext) error {
	var ids []string
	for _, it := range items {
		if it.Envelope != nil && it.Envelope.ID != "" {
			ids = append(ids, it.Envelope.ID)
		} else if it.ID != "" {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) > 0 {
		s.rpcNotify("ackInbound", map[string]any{"ids": ids})
	}
	return nil
}

func (s *SubprocessExtension) NackInbound(_ context.Context, item InboundItem, err error, _ ExtensionContext) error {
	id := item.ID
	if item.Envelope != nil && item.Envelope.ID != "" {
		id = item.Envelope.ID
	}
	if id == "" {
		return nil
	}
	msg := "rejected"
	if err != nil {
		msg = secrets.ScrubText(err.Error())
	}
	s.rpcNotify("nackInbound", map[string]any{"id": id, "reason": msg})
	return nil
}

func (s *SubprocessExtension) OnPause(context.Context, ExtensionContext) error  { return nil }
func (s *SubprocessExtension) OnResume(context.Context, ExtensionContext) error { return nil }

func (s *SubprocessExtension) Health(ctx context.Context) (map[string]any, error) {
	s.mu.Lock()
	okRun := s.started && s.alive
	detail := s.exitDetail
	caps := s.caps
	s.mu.Unlock()
	base := map[string]any{"mode": s.mode, "capabilities": caps}
	if !okRun {
		base["ok"] = false
		base["code"] = "process_exited"
		if detail == "" {
			detail = "subprocess is not running"
		}
		base["detail"] = detail
		return base, nil
	}
	raw, err := s.rpcCall(ctx, "health", map[string]any{}, 5*time.Second)
	if err != nil {
		base["ok"] = false
		base["code"] = buserr.Classify(err).Code
		base["detail"] = secrets.ScrubText(err.Error())
		return base, nil
	}
	var extra map[string]any
	_ = json.Unmarshal(raw, &extra)
	if len(extra) > 0 {
		if redacted, ok := secrets.RedactDeep(extra).(map[string]any); ok {
			for k, v := range redacted {
				base[k] = v
			}
		}
	}
	if base["ok"] == nil {
		base["ok"] = true
	}
	return base, nil
}

func (s *SubprocessExtension) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	s.started = false
	cmd := s.cmd
	stdin := s.stdin
	alive := s.alive
	exitCh := s.exitCh
	s.mu.Unlock()

	if cmd == nil {
		return nil
	}
	if alive {
		shutCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		_, _ = s.rpcCall(shutCtx, "shutdown", map[string]any{}, 1500*time.Millisecond)
		cancel()
		if stdin != nil {
			_ = stdin.Close()
		}
		select {
		case <-exitCh:
		case <-time.After(1 * time.Second):
			terminateProcessGroup(cmd)
			select {
			case <-exitCh:
			case <-time.After(2 * time.Second):
				killProcessGroup(cmd)
				select {
				case <-exitCh:
				case <-time.After(1 * time.Second):
				}
			}
		}
	} else if stdin != nil {
		_ = stdin.Close()
	}

	s.mu.Lock()
	s.alive = false
	s.cmd = nil
	s.stdin = nil
	s.mu.Unlock()
	s.rejectAllPending(buserr.New("process_exited", fmt.Sprintf("subprocess extension %q stopped", s.name)))
	return nil
}
