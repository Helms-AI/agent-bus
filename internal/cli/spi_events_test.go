package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSPIEventsAreMetadataOnlyAndRecoverable(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config.json")
	if err := os.WriteFile(config, []byte(`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(agent string, args ...string) string {
		t.Helper()
		env := map[string]string{"HOME": root, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": config, "AGENT_BUS_AGENT": agent, "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": agent}
		code, out, err := runCLITest(t, root, env, "", args...)
		if code != ExitOK {
			t.Fatalf("%s: %s %s", agent, out, err)
		}
		return out
	}
	call("beta", "inbox", "--peek", "--json")
	call("alpha", "send", "--to", "beta", "--marker", "QUESTION", "--subject", "Subject privacy", "--body", "Please confirm the version.", "--json")
	raw := call("beta", "spi", "watch-events", "--timeout", "1", "--limit", "1")
	var event receivedEvent
	if err := json.Unmarshal([]byte(raw), &event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "message.received" || event.ID == "" || event.Data.ID != event.ID || event.Data.From == "" || strings.Contains(raw, "Please confirm") || strings.Contains(raw, "privacy") {
		t.Fatalf("bad event %s", raw)
	}
	if out := call("beta", "inbox", "--peek", "--json"); !strings.Contains(out, event.ID) {
		t.Fatal("watch consumed message")
	}
}
