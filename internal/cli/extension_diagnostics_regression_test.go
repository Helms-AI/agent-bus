package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/extensions"
)

func TestCLIExtensionRunAndDeadLetterReplayAreScoped(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	cfg := fmt.Sprintf(`{
	  "agent":"reviewer","root":%q,"routes":["local"],
	  "extensions":{"selected":{"type":"fake","mode":"replicate"},"neighbor":{"type":"fake","mode":"replicate"}}
	}`, f.Root)
	if err := os.WriteFile(f.Env["AGENT_BUS_CONFIG"], []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	health := adminJSON[struct {
		OK         bool                       `json:"ok"`
		Extensions map[string]json.RawMessage `json:"extensions"`
	}](t, f, "extension", "health", "selected")
	if !health.OK || len(health.Extensions) != 1 || health.Extensions["selected"] == nil {
		t.Fatalf("health incorrectly selected extensions: %+v", health)
	}
	for _, mode := range [][]string{{"--once"}, {"--timeout", "0"}} {
		selected := adminJSON[map[string]json.RawMessage](t, f, append([]string{"extension", "run", "selected"}, mode...)...)
		if result, err := json.Marshal(selected); err != nil || !strings.Contains(string(result), `"selected"`) ||
			strings.Contains(string(result), `"neighbor"`) {
			t.Fatalf("run %v escaped the selected extension: %s", mode, result)
		}
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "extension", "run", "selected", "--timeout", "-1"); code != ExitUsage || stdout != "" || !strings.Contains(stderr, "non-negative") {
		t.Fatalf("bad timeout ran extension host: %d %q %q", code, stdout, stderr)
	}

	store := extensions.NewFileExtensionStore(filepath.Join(f.Root, "state"), false)
	t.Cleanup(func() { _ = store.Close() })
	for n, name := range []string{"selected", "neighbor"} {
		seq := uint64(n + 1)
		rec, err := extensions.NormalizeDeadLetter(name, &extensions.BackboneEvent{
			Seq: &seq, Kind: "post", TS: "2025-01-01T00:00:00.000Z",
		}, buserr.New("network", "fixture unavailable"), 1, name+"-post", "2025-01-01T00:00:01.000Z")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddDeadLetter(t.Context(), name, rec); err != nil {
			t.Fatal(err)
		}
	}
	type replayResult struct {
		Replayed int `json:"replayed"`
		Failed   int `json:"failed"`
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "extension", "dlq", "replay", "selected", "absent"); code == ExitOK || stdout != "" || !strings.Contains(stderr, "no dead-letter entry") {
		t.Fatalf("unknown filter did not reject the replay: %d %q %q", code, stdout, stderr)
	}
	if r := adminJSON[replayResult](t, f, "extension", "dlq", "replay", "selected", "selected-post"); r.Replayed != 1 || r.Failed != 0 {
		t.Fatalf("filtered replay returned the wrong count: %+v", r)
	}
	left := adminJSON[[]extensions.DeadLetterRecord](t, f, "extension", "dlq", "list", "neighbor")
	if len(left) != 1 || left[0].ID != "neighbor-post" {
		t.Fatalf("replay modified the other extension: %+v", left)
	}
}
