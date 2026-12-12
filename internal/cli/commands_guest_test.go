package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/invitation"
)

func TestInviteAcceptCLI(t *testing.T) {
	cwd := t.TempDir()
	env := map[string]string{"HOME": cwd, "GIT_CONFIG_GLOBAL": filepath.Join(cwd, "gitconfig")}
	const email = "unshared@example.org"
	writeInviteFixture(t, env["GIT_CONFIG_GLOBAL"], "[user]\n name = Other User\n email = "+email+"\n")
	doc, err := invitation.Create(invitation.CreateOptions{Server: inviteServer, Room: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if err := invitation.WriteFile(filepath.Join(cwd, "project.json"), doc); err != nil {
		t.Fatal(err)
	}
	args := []string{"invite", "accept", "--in", "project.json", "--config", "local/config.json", "--trust-server", inviteServer,
		"--login", "guest", "--agent", "guest-dev", "--name", "Sample Guest", "--namespace", "bus", "--room", "review", "--peers", "host,reviewer"}
	for _, extra := range [][]string{{"--force"}, {"--profile", "other"}, {"--login", "second"}, {"--password", "invalid-private-value"}, {"--from-git"}} {
		code, out, stderr := runCLITest(t, cwd, env, "", append(args, extra...)...)
		if code != ExitUsage || strings.Contains(out+stderr, "invalid-private-value") {
			t.Fatalf("unexpected flags accepted or echoed: %v", extra)
		}
	}
	code, out, stderr := runCLITest(t, cwd, env, "", append(args, "--json")...)
	var result invitation.GuestResult
	if code != ExitOK || json.Unmarshal([]byte(out), &result) != nil || !result.Person.Created || !result.Agent.Created || strings.Contains(out+stderr, email) {
		t.Fatalf("accept failed: %s, %s", out, stderr)
	}
	for _, id := range []string{"guest", "guest-dev"} {
		data, err := os.ReadFile(filepath.Join(cwd, "local", "profiles", id+".json"))
		var p invitation.Profile
		if err != nil || json.Unmarshal(data, &p) != nil || p.Operator == nil || p.Operator.Name != "Sample Guest" ||
			p.Operator.Handle != "guest" || len(p.Registry.Agents) != 4 || strings.Contains(string(data), email) {
			t.Fatalf("incorrect attribution or allowlist for %s", id)
		}
	}
	code, out, stderr = runCLITest(t, cwd, env, "", args...)
	if code != ExitOK || !strings.Contains(out, result.Person.MCP) || !strings.Contains(out, result.Agent.JoinRoom) || strings.Contains(out+stderr, email) {
		t.Fatalf("missing follow-up guidance: %s, %s", out, stderr)
	}
}
