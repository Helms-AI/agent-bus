package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/extensions"
)

func TestPackWithoutBus(t *testing.T) {
	cwd := t.TempDir()
	var out, stderr bytes.Buffer
	rt := Runtime{CWD: cwd, Stdout: &out, Stderr: &stderr, Env: map[string]string{"AGENT_BUS_CONFIG": filepath.Join(cwd, "absent")}}
	if code := Run(context.Background(), []string{"extension", "pack"}, rt); code != ExitUsage {
		t.Fatal(code)
	}
	template := `{"schema_version":1,"protocol_version":1,"name":"demo","version":"0.2.0","repository":"example/demo","release_tag":"v0.2.0","default_mode":"tap","runtime":{"command":"node","entrypoint":"worker.mjs"},"capabilities":{"tap":true}}`
	for filename, data := range map[string]string{"extension.template.json": template, "worker.mjs": "// worker"} {
		if err := os.WriteFile(filepath.Join(cwd, filename), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"extension", "pack", "--source", ".", "--out", "dist", "--json"}, rt); code != ExitOK {
		t.Fatalf("%d %s", code, stderr.String())
	}
	var result extensions.PackResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Name != "demo" || result.Directory != filepath.Join(cwd, "dist") {
		t.Fatalf("unexpected pack output: %s (%v)", out.String(), err)
	}
}
