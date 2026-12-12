package mcp

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/spi"
	"github.com/ryanhelms/agent-bus/internal/version"
)

type noArguments struct{}

type initializeInput struct {
	Agent   string `json:"agent,omitempty"`
	Profile string `json:"profile,omitempty"`
	Force   bool   `json:"force,omitempty"`
}

// Only the JSON Schema at the registry boundary uses heterogeneous objects.
// The working directory, registry, executable, and storage root stay host-owned.
func registerLocalTools(reg *ToolRegistry, opts ServerOptions) {
	registerTypedTool(reg, ToolDef{
		Name: "version", Description: "Read the build, release channel, and supported wire and plugin versions.",
		InputSchema: objSchema(nil), Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
	}, func(context.Context, map[string]string, noArguments) (version.Info, error) {
		return version.Descriptor(), nil
	})
	registerTypedTool(reg, ToolDef{
		Name: "init", Description: "Initialize local filesystem messaging in a user profile. Preserves existing configuration unless force is explicitly requested.",
		InputSchema: objSchema(map[string]any{
			"profile": strProp("Profile name. Defaults to the current host selection.", map[string]any{"pattern": config.ProfileRe.String()}),
			"agent":   strProp("Agent mailbox ID.", map[string]any{"pattern": envelope.AgentRe.String()}),
			"force":   boolProp("Replace the selected configuration with a local profile. Requires explicit operator intent."),
		}), Annotations: map[string]any{"destructiveHint": true, "openWorldHint": false},
	}, func(_ context.Context, env map[string]string, in initializeInput) (config.InitResult, error) {
		if bound := env["AGENT_BUS_PROFILE"]; bound != "" && in.Profile != "" && bound != in.Profile {
			return config.InitResult{}, buserr.New("bad_config", "this connection is bound to a different profile")
		}
		return config.Initialize(config.InitOptions{CWD: opts.CWD, Env: env, Profile: in.Profile, Agent: in.Agent, Force: in.Force})
	})
	registerTypedTool(reg, ToolDef{
		Name: "spi_status", Description: "Inspect Harness SPI resolution and eligible providers without invoking them.",
		InputSchema: objSchema(nil), Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
	}, func(_ context.Context, env map[string]string, _ noArguments) (spi.RegistryStatus, error) {
		return spi.InspectRegistry(opts.CWD, env), nil
	})
	registerTypedTool(reg, ToolDef{
		Name: "spi_register", Description: "Install or refresh the local Agent Bus provider descriptors using this executable only.",
		InputSchema: objSchema(nil), Annotations: map[string]any{"idempotentHint": true, "openWorldHint": false},
	}, func(_ context.Context, env map[string]string, _ noArguments) (spi.Registration, error) {
		if !spi.CanWriteGlobalSPIRegistry(env) {
			return spi.Registration{}, buserr.New("bad_config", "SPI registry updates are disabled by the host")
		}
		files, err := bus.RegisterDefaultSPIProviders(env, "", nil, "")
		return spi.Registration{OK: err == nil, Files: files}, err
	})
	registerTypedTool(reg, ToolDef{
		Name: "spi_unregister", Description: "Remove only the local Agent Bus provider descriptors from Harness SPI.",
		InputSchema: objSchema(nil), Annotations: map[string]any{"destructiveHint": true, "idempotentHint": true, "openWorldHint": false},
	}, func(_ context.Context, env map[string]string, _ noArguments) (spi.Removal, error) {
		if !spi.CanWriteGlobalSPIRegistry(env) {
			return spi.Removal{}, buserr.New("bad_config", "SPI registry updates are disabled by the host")
		}
		return bus.UnregisterDefaultSPIProviders(env)
	})
}
