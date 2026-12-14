package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIInvitationAndHostOperationsValidateOptionsBeforeEffects(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	cases := []struct {
		args    []string
		message string
	}{
		{[]string{"invite", "pickup"}, "requires --profile"},
		{[]string{"invite", "pickup", "--profile", "one", "--profile", "two"}, "unexpected, empty or repeated"},
		{[]string{"invite", "pickup", "--profile", ""}, "unexpected, empty or repeated"},
		{[]string{"invite", "pickup", "--profile", "missing", "--trust-server", "tls://broker.example.test:4222", "--password-env", "FIXTURE_ACCESS", "--config", "missing.json"}, "pin AGENT_BUS_INVITE_SERVER"},
		{[]string{"invite", "status"}, "requires --room"},
		{[]string{"invite", "status", "--room", "review", "--ids", "one", "--register", "true"}, "unexpected, empty or repeated"},
		{[]string{"invite", "status", "--room", "review", "--ids", "one, one", "--no-register", "--as-operator"}, "distinct valid mailbox IDs"},
		{[]string{"invite", "status", "--room", "review", "--ids", "one", "--config", "missing.json"}, "existing signed host session"},
		{[]string{"host", "pair", "--pickup-port", "0"}, "invalid gateway arguments"},
		{[]string{"host", "gateway", "--unrecognized"}, "invalid gateway arguments"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			args := append([]string{}, tc.args...)
			structured := args[0] != "host"
			if structured {
				args = append(args, "--json")
			}
			code, out, stderr := runCLITest(t, f.Root, f.Env, "", args...)
			if code == ExitOK || out != "" || !strings.Contains(stderr, tc.message) {
				t.Fatalf("%v should reject before effects: exit=%d stdout=%q stderr=%q", args, code, out, stderr)
			}
			if structured {
				var fault struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(stderr), &fault); err != nil || fault.Error.Code == "" {
					t.Fatalf("expected a structured rejection, got %s", stderr)
				}
			}
		})
	}

	file := filepath.Join(f.Root, "invalid-host.json")
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "host", "--config", file)
	if code == ExitOK || stdout != "" || stderr == "" {
		t.Fatalf("host accepted a missing configuration: %d %q %q", code, stdout, stderr)
	}
}
