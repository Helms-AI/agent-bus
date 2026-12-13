package extensions

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// RuntimeCapability describes one runtime driver or interpreter detected on this supervisor node.
type RuntimeCapability struct {
	Driver    string `json:"driver"`
	Runtime   string `json:"runtime"`
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// RuntimeDriver is the GoF Strategy interface isolating language/sandbox execution
// from ExtensionSupervisor lifecycle and JetStream coordination.
type RuntimeDriver interface {
	Kind() string
	CanRun(ctx context.Context, rec *InstalledExtensionRecord, env map[string]string) error
	Build(ctx context.Context, store PackageStore, rec *InstalledExtensionRecord, stateDir string, env map[string]string) (Extension, error)
}

// SubprocessDriver executes native binaries and polyglot interpreters (Node, Python, Go, Rust, etc.)
// over framed newline-delimited JSON-RPC 2.0 with fail-closed SHA-256 verification and PGID cleanup.
type SubprocessDriver struct{}

func (SubprocessDriver) Kind() string { return "subprocess" }

func (SubprocessDriver) CanRun(ctx context.Context, rec *InstalledExtensionRecord, env map[string]string) error {
	if rec == nil {
		return buserr.New("bad_package", "extension record is nil")
	}
	return VerifyRuntimeMinVersion(ctx, rec.Manifest.Runtime.Command, rec.Manifest.Runtime.MinVersion, env)
}

func (SubprocessDriver) Build(ctx context.Context, store PackageStore, rec *InstalledExtensionRecord, stateDir string, env map[string]string) (Extension, error) {
	if _, _, err := HydratePackage(ctx, store, rec, stateDir); err != nil {
		return nil, err
	}
	if err := VerifyRuntimeMinVersion(ctx, rec.Manifest.Runtime.Command, rec.Manifest.Runtime.MinVersion, env); err != nil {
		return nil, err
	}
	spOpts, err := BuildSubprocessOptionsFromRecord(rec, stateDir, env)
	if err != nil {
		return nil, err
	}
	return NewSubprocessExtension(spOpts)
}

// unsupportedDriver cleanly reports optional future drivers (`wasm`, `oci`) in the fixed Factory table.
type unsupportedDriver struct {
	kind   string
	detail string
}

func (u unsupportedDriver) Kind() string { return u.kind }

func (u unsupportedDriver) CanRun(_ context.Context, _ *InstalledExtensionRecord, _ map[string]string) error {
	return buserr.New("runtime_unsupported", u.detail)
}

func (u unsupportedDriver) Build(_ context.Context, _ PackageStore, _ *InstalledExtensionRecord, _ string, _ map[string]string) (Extension, error) {
	return nil, buserr.New("runtime_unsupported", u.detail)
}

// RuntimeDrivers is the fixed GoF Factory Registry mapping manifest `runtime.kind` -> RuntimeDriver Strategy.
var RuntimeDrivers = map[string]RuntimeDriver{
	"subprocess": SubprocessDriver{},
	"wasm":       unsupportedDriver{kind: "wasm", detail: "wasm runtime driver is not enabled on this supervisor build"},
	"oci":        unsupportedDriver{kind: "oci", detail: "oci container runtime driver is not enabled on this supervisor build"},
}

// ResolveRuntimeDriver looks up the fixed RuntimeDriver Strategy for an extension manifest.
func ResolveRuntimeDriver(rec *InstalledExtensionRecord) (RuntimeDriver, error) {
	kind := "subprocess"
	if rec != nil {
		if k := strings.TrimSpace(rec.Manifest.Runtime.Kind); k != "" {
			kind = k
		} else if t := strings.TrimSpace(rec.Manifest.Type); t != "" {
			kind = t
		}
	}
	drv, ok := RuntimeDrivers[kind]
	if !ok {
		return nil, buserr.New("runtime_unsupported", fmt.Sprintf("unknown extension runtime driver %q", kind))
	}
	return drv, nil
}

// DetectRuntimeCapabilities probes available polyglot interpreters and driver capabilities
// on this supervisor node for `ABEXT_STATE_<ns>` capability advertisements and the UI strip.
func DetectRuntimeCapabilities(ctx context.Context, env map[string]string) []RuntimeCapability {
	caps := []RuntimeCapability{
		{
			Driver:    "subprocess",
			Runtime:   "native",
			Available: true,
			Detail:    "native executable subprocesses (Go/Rust/C/static binaries)",
		},
	}
	for _, probe := range []struct {
		name string
		cmd  string
	}{
		{name: "node", cmd: "node"},
		{name: "python3", cmd: "python3"},
	} {
		capEntry := RuntimeCapability{
			Driver:  "subprocess",
			Runtime: probe.name,
		}
		resolved, err := ResolveVerifiedRuntimeCommand(ctx, probe.cmd, "", env)
		if err == nil && resolved != "" {
			capEntry.Available = true
			capEntry.Path = resolved
			pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			c := exec.CommandContext(pCtx, resolved, "--version")
			c.Env = buildSafeChildEnv(env, nil)
			if out, vErr := c.CombinedOutput(); vErr == nil {
				if tri, ok := parseSemverTriple(string(out)); ok {
					capEntry.Version = fmt.Sprintf("%d.%d.%d", tri[0], tri[1], tri[2])
				} else {
					capEntry.Version = strings.TrimSpace(string(out))
				}
			}
			cancel()
		} else {
			capEntry.Available = false
			if err != nil {
				capEntry.Detail = err.Error()
			}
		}
		caps = append(caps, capEntry)
	}
	for _, kind := range []string{"wasm", "oci"} {
		if drv, ok := RuntimeDrivers[kind]; ok {
			_, isStub := drv.(unsupportedDriver)
			detail := ""
			if u, ok := drv.(unsupportedDriver); ok {
				detail = u.detail
			}
			caps = append(caps, RuntimeCapability{
				Driver:    kind,
				Runtime:   kind,
				Available: !isStub,
				Detail:    detail,
			})
		}
	}
	return caps
}

// EffectiveSupervision resolves defaults for supervision policy fields cleanly.
func EffectiveSupervision(rec *InstalledExtensionRecord) ExtensionSupervisionSpec {
	out := ExtensionSupervisionSpec{
		RestartPolicy:         "permanent",
		MaxRestartsPerMinute:  5,
		HealthIntervalSeconds: 30,
		Network:               "default",
	}
	if rec == nil || rec.Manifest.Supervision == nil {
		return out
	}
	s := rec.Manifest.Supervision
	if slices.Contains([]string{"permanent", "transient", "never"}, s.RestartPolicy) {
		out.RestartPolicy = s.RestartPolicy
	}
	if s.MaxRestartsPerMinute > 0 {
		out.MaxRestartsPerMinute = s.MaxRestartsPerMinute
	}
	if s.HealthIntervalSeconds > 0 {
		out.HealthIntervalSeconds = s.HealthIntervalSeconds
	}
	if s.MemoryMB > 0 {
		out.MemoryMB = s.MemoryMB
	}
	if s.Network == "none" || s.Network == "default" {
		out.Network = s.Network
	}
	return out
}
