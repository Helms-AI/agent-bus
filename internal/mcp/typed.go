package mcp

import (
	"bytes"
	"context"
	"encoding/json"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// registerTypedTool adapts typed in-process commands to the JSON-RPC boundary.
// Only the registry's legacy ToolHandler accepts arbitrary JSON. Validate here
// too because embedded hosts can call the registry without HandleRequest.
func registerTypedTool[Input, Output any](reg *ToolRegistry, def ToolDef, run func(context.Context, map[string]string, Input) (Output, error)) {
	def.Handler = func(ctx context.Context, env map[string]string, args map[string]any) (any, bool, error) {
		if err := validateSchema(def.InputSchema, args); err != nil {
			return nil, false, err
		}
		data, err := json.Marshal(args)
		if err != nil {
			return nil, false, buserr.New("usage", "invalid tool input")
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		var input Input
		if err := dec.Decode(&input); err != nil {
			return nil, false, buserr.New("usage", "invalid tool input")
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		result, err := run(ctx, env, input)
		return result, false, err
	}
	reg.Register(def)
}
