package extensions

import (
	"fmt"
	"net/http"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// FactoryDeps supplies optional host/environment dependencies when instantiating extensions from config.
type FactoryDeps struct {
	VerifyEnvelope func(*envelope.Envelope) bool
	Agent          string
	Admins         []string
	Env            map[string]string
	HTTPClient     *http.Client
	Now            func() time.Time
	SlackAdapter   adapters.Adapter
	SlackFactory   func(address string) (adapters.Adapter, error)
	OnTapRecord    func(map[string]any) error
	OnFakeReceive  func(BackboneEvent) error
	FailFakeOn     func(BackboneEvent) error
	FailFakeStart  func() error
	FailFakeHealth func() error
	FailFakeIn     func() error
}

// KnownExtensionTypes lists the fixed GoF factory keys supported in configuration.
var KnownExtensionTypes = []string{"slack", "wiretap", "webhook", "subprocess", "fake"}

// CreateExtension instantiates and validates a configured Extension from the fixed registry table.
// Arbitrary module/binary paths from extension configs are never dynamically loaded as plugins.
func CreateExtension(name string, cfg map[string]any, deps FactoryDeps) (Extension, error) {
	if cfg == nil {
		cfg = map[string]any{}
	}
	extType := strVal(cfg["type"])
	if extType == "" {
		extType = name
	}
	mode := strVal(cfg["mode"])
	var projection EventProjection
	if raw, exists := cfg["projection"]; exists {
		value, ok := raw.(string)
		if !ok || extType != "subprocess" || EventProjection(value) != ProjectionMetrics || mode != ModeTap {
			return nil, buserr.New("bad_config", "extension projection must be metrics and requires a subprocess tap")
		}
		projection = ProjectionMetrics
	}
	rooms := strSliceVal(cfg["rooms"])
	markers := strSliceVal(cfg["markers"])
	enabledPtr := optBoolVal(cfg, "enabled")

	switch extType {
	case "wiretap":
		if mode == "" {
			mode = ModeTap
		}
		return NewWiretapExtension(WiretapOptions{
			Name:           name,
			Mode:           mode,
			Path:           strVal(cfg["path"]),
			Format:         strVal(cfg["format"]),
			OnRecord:       deps.OnTapRecord,
			VerifyEnvelope: deps.VerifyEnvelope,
			IncludeKinds:   strSliceVal(cfg["include_kinds"]),
			MaxEvents:      intVal(cfg["max_events"]),
			Rooms:          rooms,
			Markers:        markers,
			Enabled:        enabledPtr,
		})
	case "slack":
		if mode == "" {
			mode = ModeReplicate
		}
		agent := strVal(cfg["agent"])
		if agent == "" {
			agent = deps.Agent
		}
		return NewSlackExtension(SlackOptions{
			Name:           name,
			Mode:           mode,
			Agent:          agent,
			Admins:         deps.Admins,
			Rooms:          rooms,
			Markers:        markers,
			Enabled:        enabledPtr,
			Channel:        strVal(cfg["channel"]),
			Users:          strMapVal(cfg["users"]),
			DisplayNames:   strMapVal(cfg["display_names"]),
			HumanTo:        strVal(cfg["human_to"]),
			MaxSize:        intVal(cfg["max_size"]),
			APIBase:        strVal(cfg["api_base"]),
			WatchAgents:    strSliceVal(cfg["watch_agents"]),
			MaxAdapters:    intVal(cfg["max_adapters"]),
			Env:            deps.Env,
			Adapter:        deps.SlackAdapter,
			AdapterFactory: deps.SlackFactory,
		})
	case "webhook":
		if mode == "" {
			mode = ModeReplicate
		}
		return NewWebhookExtension(WebhookOptions{
			Name:         name,
			Mode:         mode,
			URL:          strVal(cfg["url"]),
			HealthURL:    strVal(cfg["health_url"]),
			HealthMethod: strVal(cfg["health_method"]),
			SecretEnv:    strVal(cfg["secret_env"]),
			Env:          deps.Env,
			IncludeKinds: strSliceVal(cfg["include_kinds"]),
			Headers:      strMapVal(cfg["headers"]),
			TimeoutMS:    intVal(cfg["timeout_ms"]),
			MaxRetries:   intVal(cfg["max_retries"]),
			BatchSize:    intVal(cfg["batch_size"]),
			AllowHTTP:    boolVal(cfg["allow_http"]),
			AllowPrivate: boolVal(cfg["allow_private"]),
			Rooms:        rooms,
			Markers:      markers,
			Enabled:      enabledPtr,
			HTTPClient:   deps.HTTPClient,
			Now:          deps.Now,
		})
	case "subprocess":
		if mode == "" {
			mode = ModeReplicate
		}
		extCfg, _ := cfg["config"].(map[string]any)
		var capsPtr *Capabilities
		if cm, ok := cfg["capabilities"].(map[string]any); ok && cm != nil {
			c := Capabilities{
				Replicate: boolVal(cm["replicate"]),
				Ingest:    boolVal(cm["ingest"]),
				Rooms:     boolVal(cm["rooms"]),
				Tap:       boolVal(cm["tap"]),
				UIEnhance: boolVal(cm["ui_enhance"]),
			}
			capsPtr = &c
		}
		return NewSubprocessExtension(SubprocessOptions{
			Name:              name,
			Mode:              mode,
			Projection:        projection,
			Command:           strVal(cfg["command"]),
			Args:              strSliceVal(cfg["args"]),
			Cwd:               strVal(cfg["cwd"]),
			SHA256:            strVal(cfg["sha256"]),
			SHA256File:        strVal(cfg["sha256_file"]),
			EnvVars:           strSliceVal(cfg["env_vars"]),
			Env:               deps.Env,
			ExtensionConfig:   extCfg,
			TimeoutMS:         intVal(cfg["timeout_ms"]),
			ShutdownTimeoutMS: intVal(cfg["shutdown_timeout_ms"]),
			MaxFrameBytes:     intVal(cfg["max_frame_bytes"]),
			MaxInboundQueue:   intVal(cfg["max_inbound_queue"]),
			Capabilities:      capsPtr,
			Rooms:             rooms,
			Markers:           markers,
			Enabled:           enabledPtr,
		})
	case "fake":
		if mode == "" {
			mode = ModeReplicate
		}
		return NewFakeExtension(FakeOptions{
			Name:        name,
			Mode:        mode,
			Rooms:       rooms,
			Markers:     markers,
			Enabled:     enabledPtr,
			MaxEvents:   intVal(cfg["max_events"]),
			OnReceive:   deps.OnFakeReceive,
			FailOn:      deps.FailFakeOn,
			FailStart:   deps.FailFakeStart,
			FailHealth:  deps.FailFakeHealth,
			FailInbound: deps.FailFakeIn,
		})
	default:
		return nil, buserr.New("bad_config", fmt.Sprintf("extension %q has unknown type %q", name, extType))
	}
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func optBoolVal(m map[string]any, k string) *bool {
	raw, exists := m[k]
	if !exists || raw == nil {
		return nil
	}
	b, ok := raw.(bool)
	if !ok {
		return nil
	}
	return &b
}

func intVal(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}

func strSliceVal(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func strMapVal(v any) map[string]string {
	switch x := v.(type) {
	case map[string]string:
		return x
	case map[string]any:
		out := make(map[string]string, len(x))
		for k, val := range x {
			if s, ok := val.(string); ok {
				out[k] = s
			}
		}
		return out
	default:
		return nil
	}
}
