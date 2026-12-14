package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/protocol"
)

func TestCLIProtocolResumeCompletesInterruptedSignedRevision(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	config := fmt.Sprintf(`{"agent":"reviewer","root":%q,"routes":["local"],"protocol":{"publishers":["reviewer"]}}`, f.Root)
	if err := os.WriteFile(f.Env["AGENT_BUS_CONFIG"], []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	adminJSON[protocol.InitKeysResult](t, f, "protocol", "init")
	initial := adminJSON[protocol.ActivationRecord](t, f, "protocol", "show")
	markdown := filepath.Join(f.Root, "protocol.md")
	const text = "# Fixture protocol\nKeep each question in its original message thread."
	if err := os.WriteFile(markdown, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	bundleFile := filepath.Join(f.Root, "compiled.json")
	compiled := adminJSON[protocol.MarkdownCompileResult](t, f, "protocol", "compile", markdown, "--source", "confluence",
		"--url", "https://wiki.example.test/wiki/pages/42", "--page-version", "3", "--title", "Fixture protocol",
		"--id", "fixture-protocol", "--out", bundleFile)
	if compiled.Bundle == nil || compiled.Bundle.ID != "fixture-protocol" ||
		!strings.Contains(compiled.Bundle.Instructions, "original message thread") || compiled.Digest == "" {
		t.Fatalf("compile omitted the source document instructions: %+v", compiled)
	}
	valid := adminJSON[protocolValidation](t, f, "protocol", "validate", "--bundle", bundleFile)
	if !valid.Valid || valid.Digest != compiled.Digest {
		t.Fatalf("invalid standalone bundle output: %+v", valid)
	}
	interrupted := errors.New("fixture activation interrupted")
	registry, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root: f.Root, Publishers: []string{"reviewer"}, Env: f.Env,
		BeforeActivate: func(_ context.Context, _, _ *protocol.ActivationRecord, _ map[string]any) error {
			return interrupted
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registry.Store().Close() })
	if _, err := registry.Publish(t.Context(), compiled.Bundle, protocol.PublishOptions{Actor: "reviewer", ExpectedRevision: initial.Revision}); err == nil ||
		!strings.Contains(err.Error(), interrupted.Error()) {
		t.Fatalf("publication should remain staged after barrier failure: %v", err)
	}
	type protocolStatus struct {
		Active *protocol.ActivationRecord `json:"active"`
		Staged *protocol.ActivationRecord `json:"staged"`
		Agents []protocol.ReceiptRecord   `json:"agents"`
	}
	staged := adminJSON[protocolStatus](t, f, "protocol", "status", "--agents")
	if staged.Active == nil || staged.Active.Revision != initial.Revision || staged.Staged == nil ||
		staged.Staged.Revision == initial.Revision {
		t.Fatalf("CLI status did not show a separate staged revision: %+v", staged)
	}
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "protocol", "resume", "--expected-revision", strings.Repeat("f", 64))
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "conflict") {
		t.Fatalf("stale resume should reject before activation: %d %q %q", code, stdout, stderr)
	}
	resumed := adminJSON[protocol.ActivationRecord](t, f, "protocol", "resume")
	if resumed.Revision != staged.Staged.Revision || resumed.Sequence != initial.Sequence+1 ||
		resumed.Bundle == nil || resumed.Bundle.ID != "fixture-protocol" {
		t.Fatalf("resume did not activate the existing staged revision: %+v", resumed)
	}
	after := adminJSON[protocolStatus](t, f, "protocol", "status")
	if after.Staged != nil || after.Active == nil || after.Active.Revision != resumed.Revision {
		t.Fatalf("successful CLI resume left the registry staged: %+v", after)
	}
}
