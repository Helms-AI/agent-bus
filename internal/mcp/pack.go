package mcp

import (
	"context"
	"os"

	"github.com/ryanhelms/agent-bus/internal/extensions"
)

type packInput struct {
	Source string `json:"source"`
	Out    string `json:"out"`
}

func registerPackTool(reg *ToolRegistry, opts ServerOptions) {
	registerTypedTool(reg, ToolDef{
		Name:        "extension_pack",
		Description: "Build a local single-file extension archive, manifest and checksums in a new workspace directory. Does not execute, install or publish the extension.",
		InputSchema: objSchema(map[string]any{
			"source": strProp("Workspace-relative source directory containing extension.template.json. Use . for the current directory.", map[string]any{"minLength": 1, "maxLength": 1024}),
			"out":    strProp("New workspace-relative output directory. Use forward slashes.", map[string]any{"minLength": 1, "maxLength": 1024}),
		}, "source", "out"),
		Annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false},
	}, func(_ context.Context, _ map[string]string, in packInput) (extensions.PackResult, error) {
		workspace, err := os.OpenRoot(opts.CWD)
		if err != nil {
			return extensions.PackResult{}, err
		}
		defer workspace.Close()
		return extensions.PackExtension(extensions.PackOptions{Workspace: workspace, Source: in.Source, Output: in.Out})
	})
}
