package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/extensions"
)

func TestExtensionPackWorkspace(t *testing.T) {
	cwd := t.TempDir()
	const template = `{
	  "schema_version":1,"protocol_version":1,"name":"demo","version":"0.2.0",
	  "repository":"example/demo","release_tag":"v0.2.0","default_mode":"tap",
	  "runtime":{"command":"node","entrypoint":"worker.mjs"},"capabilities":{"tap":true}
	}`
	for name, data := range map[string]string{
		"extension.template.json": template,
		"worker.mjs":              "throw new Error('the worker must never run during packing')",
	} {
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOME": cwd, "AGENT_BUS_CONFIG": filepath.Join(cwd, "absent")}
	srv := NewServer(ServerOptions{CWD: cwd, Env: env})
	args := map[string]any{"source": ".", "out": "build/release"}
	raw, failed, rpcErr := callToolJSON(t, srv, env, "extension_pack", args)
	var result extensions.PackResult
	if failed || rpcErr != nil || json.Unmarshal([]byte(raw), &result) != nil ||
		result.Name != "demo" || result.Directory != args["out"] || result.Artifact.SHA256 == "" {
		t.Fatalf("pack failed: %s, %v", raw, rpcErr)
	}
	for _, name := range []string{"extension.json", "checksums.txt", result.Artifact.Filename} {
		f, err := os.Stat(filepath.Join(cwd, result.Directory, name))
		if err != nil || !f.Mode().IsRegular() || f.Size() == 0 {
			t.Fatalf("missing release file %s: %v", name, err)
		}
	}
	if _, failed, _ := callToolJSON(t, srv, env, "extension_pack", args); !failed {
		t.Fatal("accepted existing destination")
	}
	if _, _, rpcErr := callToolJSON(t, srv, env, "extension_pack", map[string]any{
		"source": ".", "out": "next", "command": "unexpected",
	}); rpcErr == nil {
		t.Fatal("accepted a command argument")
	}
}
