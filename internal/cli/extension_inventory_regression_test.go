package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestCLIExtensionInventoryReadDoesNotUnpauseOrStartWorkers(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	cfg := fmt.Sprintf(`{"agent":"reviewer","root":%q,"routes":["local"],"extensions":{
	  "observer":{"type":"fake","mode":"tap","rooms":["review"]},
	  "replica":{"type":"fake","mode":"replicate","markers":["PROGRESS"]}
	}}`, f.Root)
	if err := os.WriteFile(f.Env["AGENT_BUS_CONFIG"], []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	adminJSON[struct {
		Paused bool `json:"paused"`
	}](t, f, "extension", "pause", "observer")

	type entry struct {
		Mode    string `json:"mode"`
		Paused  bool   `json:"paused"`
		Enabled bool   `json:"enabled"`
	}
	all := adminJSON[map[string]entry](t, f, "extension", "list")
	if len(all) != 2 || !all["observer"].Paused || !all["observer"].Enabled || all["replica"].Mode != "replicate" {
		t.Fatalf("inventory did not preserve both configured extensions and pause state: %+v", all)
	}
	one := adminJSON[struct {
		Extensions map[string]entry `json:"extensions"`
	}](t, f, "extension", "status", "observer")
	if len(one.Extensions) != 1 || one.Extensions["observer"].Mode != "tap" || !one.Extensions["observer"].Paused {
		t.Fatalf("status crossed filter or changed pause: %+v", one)
	}
	for _, args := range [][]string{
		{"extension", "status", "unknown"},
		{"extension", "run", "unknown", "--once"},
		{"extension", "restart"},
		{"extension", "unquarantine"},
		{"extension", "logs"},
	} {
		code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", args...)
		if code == ExitOK || stdout != "" || strings.TrimSpace(stderr) == "" {
			t.Fatalf("invalid extension selection reported success: %v exit=%d %q", args, code, stdout)
		}
	}
}
