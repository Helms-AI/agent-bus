package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/mcp"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

// Exit codes aligned with Node v1.4.0 CLI contract.
const (
	ExitOK      = buserr.CLIExitOK
	ExitError   = buserr.CLIExitError
	ExitUsage   = buserr.CLIExitUsage
	ExitTimeout = buserr.CLIExitTimeout
	ExitPartial = buserr.CLIExitPartial
)

// ExtraHandler handles dynamically attached subcommand groups (`service`, `update`).
type ExtraHandler func(ctx context.Context, rt *Runtime, args []string, flags ParsedFlags) (int, error)

// Runtime encapsulates CLI I/O streams, workspace context, and optional Phase 2/3 command plugins.
type Runtime struct {
	CWD                 string
	Env                 map[string]string
	Stdout              io.Writer
	Stderr              io.Writer
	Stdin               io.Reader
	ServiceHandler      ExtraHandler
	UpdateHandler       ExtraHandler
	SetupHandler        ExtraHandler
	MCPSetupFn          mcp.MCPToolFunc
	MCPServiceControlFn mcp.MCPToolFunc
	MCPServiceLogsFn    mcp.MCPToolFunc
	MCPUpdateCheckFn    mcp.MCPToolFunc
	MCPUpdateApplyFn    mcp.MCPToolFunc
	inheritedAgent      string // set by applyProfileEnvironment, reported by doctor
}

// ParsedFlags holds normalized GNU-style long options parsed from CLI arguments.
type ParsedFlags struct {
	Values  map[string][]string
	Bools   map[string]bool
	Explicit map[string]bool
}

func (f ParsedFlags) Has(name string) bool {
	return f.Explicit[name]
}

// without returns a copy that no longer carries the named value options.
func (f ParsedFlags) without(names ...string) ParsedFlags {
	out := ParsedFlags{Values: maps.Clone(f.Values), Bools: f.Bools, Explicit: maps.Clone(f.Explicit)}
	for _, name := range names {
		delete(out.Values, name)
		delete(out.Explicit, name)
	}
	return out
}

func (f ParsedFlags) Str(name string) string {
	vals := f.Values[name]
	if len(vals) == 0 {
		return ""
	}
	return vals[len(vals)-1]
}

func (f ParsedFlags) Strs(name string) []string {
	return f.Values[name]
}

func (f ParsedFlags) Bool(name string) bool {
	return f.Bools[name]
}

func (f ParsedFlags) CSV(name string) []string {
	var out []string
	for _, raw := range f.Values[name] {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimSpace(part)
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func (f ParsedFlags) PositiveInt(name string) (int, error) {
	v := strings.TrimSpace(f.Str(name))
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, buserr.New("usage", fmt.Sprintf("--%s must be a positive integer", name))
	}
	return n, nil
}

func (f ParsedFlags) NonnegInt(name string) (int, error) {
	v := strings.TrimSpace(f.Str(name))
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, buserr.New("usage", fmt.Sprintf("--%s must be a non-negative integer", name))
	}
	return n, nil
}

func (f ParsedFlags) PositiveFloat(name string) (float64, error) {
	v := strings.TrimSpace(f.Str(name))
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n <= 0 {
		return 0, buserr.New("usage", fmt.Sprintf("--%s must be positive", name))
	}
	return n, nil
}

var boolFlagSet = map[string]bool{
	"connect":        true,
	"help":           true,
	"version":        true,
	"json":           true,
	"no-color":       true,
	"no-meta":        true,
	"clear-meta":     true,
	"takeover":       true,
	"record":         true,
	"no-record":      true,
	"keep":           true,
	"all":            true,
	"peek":           true,
	"info-only":       true,
	"metadata-only":   true,
	"mentioned-only":  true,
	"chronological":   true,
	"latest":          true,
	"include-handled": true,
	"auto-receipt":   true,
	"once":           true,
	"no-reply":       true,
	"dry-run":        true,
	"post":           true,
	"offline":        true,
	"read":           true,
	"fix":            true,
	"private":        true,
	"no-private":     true,
	"public":         true,
	"apply":          true,
	"unhandled":      true,
	"preview":        true,
	"idle":           true,
	"auto":           true,
	"replace":        true,
	"force":          true,
	"pause":          true,
	"resume":         true,
	"clear":             true,
	"clear-refs":        true,
	"clear-rooms":       true,
	"clear-markers":     true,
	"clear-env-vars":    true,
	"clear-wire":        true,
	"active":            true,
	"agents":            true,
	"no-tls":            true,
	"write-profile":  true,
	"foreground":     true,
	"follow":         true,
	"yes":            true,
	"stage-only":        true,
	"healthy":           true,
	"non-interactive":   true,
	"as-operator":       true,
	"share-email":       true,
	"from-git":          true,
	"enable":            true,
	"disabled":          true,
	"purge-data":        true,
	"no-extensions":     true,
	"clear-email":       true,
	"clear-viewing":     true,
	"operator-from-git": true,
	"no-register":       true,
	"transport-only":    true,
	"bridge":            true,
	"write":             true,
	"direct":            true,
	"behind-proxy":      true,
	"archived":          true,
}

// parseCLIArgs splits argv into positional args and parsed GNU flags, supporting `--` stop sentinel.
func parseCLIArgs(argv []string) ([]string, ParsedFlags, error) {
	flags := ParsedFlags{
		Values:   map[string][]string{},
		Bools:    map[string]bool{},
		Explicit: map[string]bool{},
	}
	var pos []string
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		if tok == "--" {
			pos = append(pos, argv[i+1:]...)
			break
		}
		if tok == "-h" {
			flags.Bools["help"] = true
			flags.Explicit["help"] = true
			continue
		}
		if tok == "-v" {
			flags.Bools["version"] = true
			flags.Explicit["version"] = true
			continue
		}
		if !strings.HasPrefix(tok, "--") || len(tok) == 2 {
			pos = append(pos, tok)
			continue
		}
		raw := tok[2:]
		if eqIdx := strings.IndexByte(raw, '='); eqIdx >= 0 {
			name := raw[:eqIdx]
			val := raw[eqIdx+1:]
			flags.Explicit[name] = true
			if boolFlagSet[name] {
				low := strings.ToLower(val)
				flags.Bools[name] = low == "true" || low == "1" || low == "yes"
			} else {
				flags.Values[name] = append(flags.Values[name], val)
			}
			continue
		}
		if boolFlagSet[raw] {
			flags.Explicit[raw] = true
			if strings.HasPrefix(raw, "no-") {
				base := strings.TrimPrefix(raw, "no-")
				flags.Explicit[base] = true
				flags.Bools[base] = false
			}
			flags.Bools[raw] = true
			continue
		}
		if i+1 >= len(argv) {
			return nil, flags, buserr.New("usage", "missing value for flag --"+raw)
		}
		i++
		flags.Explicit[raw] = true
		flags.Values[raw] = append(flags.Values[raw], argv[i])
	}
	return pos, flags, nil
}

func (rt *Runtime) initDefaults() {
	if rt.CWD == "" {
		rt.CWD, _ = os.Getwd()
	}
	if rt.Env == nil {
		rt.Env = envMapFromOS()
	}
	if rt.Stdout == nil {
		rt.Stdout = os.Stdout
	}
	if rt.Stderr == nil {
		rt.Stderr = os.Stderr
	}
	if rt.Stdin == nil {
		rt.Stdin = os.Stdin
	}
}

func envMapFromOS() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func (rt *Runtime) out(text string) {
	_, _ = fmt.Fprintln(rt.Stdout, secrets.ScrubText(text))
}

func (rt *Runtime) errOut(text string) {
	_, _ = fmt.Fprintln(rt.Stderr, secrets.ScrubText(text))
}

func (rt *Runtime) rawOut(line string) {
	_, _ = fmt.Fprintln(rt.Stdout, line)
}

func (rt *Runtime) printJSON(v any) {
	safe := secrets.RedactDeep(v)
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(safe)
	_, _ = fmt.Fprint(rt.Stdout, b.String())
}

func (rt *Runtime) print(flags ParsedFlags, data any, text string) {
	if flags.Bool("json") {
		rt.printJSON(data)
		return
	}
	if text != "" {
		rt.out(text)
	}
}

func (rt *Runtime) fail(flags ParsedFlags, err error) int {
	if err == nil {
		return ExitOK
	}
	meta := buserr.Classify(err)
	exit := meta.CLIExit
	if exit == 0 {
		exit = ExitError
	}
	msg := secrets.ScrubText(err.Error())
	if flags.Bool("json") {
		payload := map[string]any{
			"error": map[string]any{
				"code":      meta.Code,
				"category":  meta.Category,
				"retryable": meta.Retryable,
				"message":   msg,
			},
		}
		b, _ := json.Marshal(payload)
		_, _ = fmt.Fprintln(rt.Stderr, string(b))
	} else {
		_, _ = fmt.Fprintf(rt.Stderr, "agent-bus (%s): %s\n", meta.Code, msg)
	}
	return exit
}

func (rt *Runtime) openBus(ctx context.Context, flags ParsedFlags, readOnly, needProto, skipIdent bool) (*bus.Context, error) {
	return rt.openBusMode(ctx, flags, readOnly, needProto, skipIdent, false)
}

func (rt *Runtime) openBusMode(ctx context.Context, flags ParsedFlags, readOnly, needProto, skipIdent, offline bool) (*bus.Context, error) {
	runEnv := copyEnv(rt.Env)
	if cfgFlag := flags.Str("config"); cfgFlag != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfgFlag
	}
	metaMap, hasMeta, err := parseKeyValFlags(flags.Strs("meta"))
	if err != nil {
		return nil, err
	}
	if flags.Bool("no-meta") {
		hasMeta = false
		metaMap = nil
	}
	actorKind := flags.Str("actor-kind")
	if flags.Bool("as-operator") {
		actorKind = identity.ActorKindOperator
	}
	var opOverride *identity.OperatorInfo
	if flags.Has("operator-handle") || flags.Has("operator-name") || flags.Has("operator-email") {
		oh := flags.Str("operator-handle")
		on := flags.Str("operator-name")
		oe := flags.Str("operator-email")
		if oh == "" && on != "" {
			oh = identity.DeriveOperatorHandle(on, oe)
		}
		if on == "" && oh != "" {
			on = oh
		}
		validOp, opErr := identity.ValidateOperator(&identity.OperatorInfo{
			Handle: oh,
			Name:   on,
			Email:  oe,
			Source: "explicit",
		})
		if opErr != nil {
			return nil, opErr
		}
		opOverride = validOp
	}
	presence := flags.Str("presence")
	hasPresence := flags.Has("presence")
	viewingRoom := flags.Str("viewing-room")
	hasViewingRoom := flags.Has("viewing-room")
	if flags.Bool("clear-viewing") {
		viewingRoom = ""
		hasViewingRoom = true
		if !hasPresence {
			presence = identity.PresenceActive
			hasPresence = true
		}
	}
	return bus.Open(ctx, bus.OpenOptions{
		CWD:            rt.CWD,
		Env:            runEnv,
		Profile:        flags.Str("profile"),
		Scope:          flags.Str("scope"),
		Agent:          flags.Str("agent"),
		Host:           flags.Str("host"),
		Session:        flags.Str("session"),
		Address:        flags.Str("address"),
		Title:          flags.Str("title"),
		Rename:         flags.Str("rename"),
		Join:           flags.Str("join"),
		Takeover:       flags.Bool("takeover"),
		Metadata:       metaMap,
		HasMetadata:    hasMeta,
		ClearMeta:      flags.Bool("clear-meta"),
		ActorKind:      actorKind,
		Operator:       opOverride,
		Presence:       presence,
		ViewingRoom:    viewingRoom,
		HasPresence:    hasPresence,
		HasViewingRoom: hasViewingRoom,
		SkipIdentity:   skipIdent,
		NoRegister:     flags.Bool("no-register"),
		NeedProtocol:   needProto,
		ReadOnly:       readOnly,
		Offline:        offline,
	})
}

func copyEnv(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func parseKeyValFlags(items []string) (map[string]string, bool, error) {
	if len(items) == 0 {
		return nil, false, nil
	}
	out := map[string]string{}
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, false, buserr.New("usage", fmt.Sprintf("expected KEY=VALUE, got %q", it))
		}
		out[k] = v
	}
	return out, true, nil
}
