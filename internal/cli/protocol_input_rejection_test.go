package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/protocol"
)

func TestCLIProtocolRejectsUnsupportedBundlesWithoutChangingActiveRevision(t *testing.T) {
	f := enrollmentCLI(t)
	adminJSON[protocol.InitKeysResult](t, f, "protocol", "init")
	base := adminJSON[protocol.ActivationRecord](t, f, "protocol", "show")
	unsupported := protocol.BuiltinProtocol()
	unsupported.ID = "fixture-new-grammar"
	unsupported.Capabilities = append(unsupported.Capabilities, "unsupported-fixture-v7")
	raw, err := json.Marshal(unsupported)
	if err != nil {
		t.Fatal(err)
	}

	type scenario struct {
		args    []string
		input   string
		wantErr string
	}
	cases := []scenario{
		{[]string{"validate", "--bundle", "-"}, string(raw), "unsupported_protocol"},
		{[]string{"publish", "--file", "-"}, string(raw), "unsupported_protocol"},
		{[]string{"publish", "--file", "-"}, `{}`, "invalid_protocol"},
		{[]string{"validate"}, "", "provide a bundle JSON file"},
		{[]string{"validate", "--in", "-"}, `{}`, "invalid_protocol"},
		{[]string{"switch", "--wire", " "}, "", "usage"},
		{[]string{"switch", "--wire", "json-v1", "--routes", "local"}, "", "cannot combine"},
		{[]string{"switch", "--wire", "unknown"}, "", "Invalid wire_codec"},
		{[]string{"rollback"}, "", "usage"},
		{[]string{"resume", "--expected", strings.Repeat("f", 64)}, "", "conflict"},
		{[]string{"compile", "--source", "confluence", "--markdown", "content", "--url", "not-a-valid-page"}, "", "error"},
		{[]string{"compile", "--markdown", "content", "--out", f.Root}, "", "directory"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			args := append([]string{"protocol", "--json"}, tc.args...)
			code, stdout, stderr := runCLITest(t, f.Root, f.Env, tc.input, args...)
			if code == ExitOK || stdout != "" || !strings.Contains(stderr, tc.wantErr) {
				t.Fatalf("invalid transition not rejected: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
		})
	}

	current := adminJSON[protocol.ActivationRecord](t, f, "protocol", "show")
	versions := adminJSON[[]protocol.ActivationRecord](t, f, "protocol", "versions")
	if current.Revision != base.Revision || len(versions) != 1 || versions[0].Revision != base.Revision {
		t.Fatalf("rejected input changed signed history: current=%s history=%d", current.Revision, len(versions))
	}
	if code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "protocol", "export", "--source", "markdown"); code != ExitOK || stderr != "" || !strings.Contains(stdout, fmt.Sprintf(`"revision": "%s"`, base.Revision)) {
		t.Fatalf("default markdown export lost its original revision: %d %q", code, stderr)
	}
}
