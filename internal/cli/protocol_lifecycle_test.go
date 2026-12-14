package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/protocol"
)

type protocolValidation struct {
	Valid  bool   `json:"valid"`
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

func TestCLIProtocolPublishAndRestore(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config.json")
	if err := os.WriteFile(config, []byte(`{"agent":"reviewer","routes":["local"],"protocol":{"publishers":["reviewer"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := adminFixture{Root: root, Env: map[string]string{
		"HOME": root, "AGENT_BUS_CONFIG": config, "AGENT_BUS_ROOT": root,
		"AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": "protocol-operator",
		"AGENT_BUS_CREDENTIAL_STORE": "file",
	}}
	code, stdout, stderr := runCLITest(t, root, fixture.Env, "", "identity", "ensure", "--json")
	if code != ExitOK {
		t.Fatalf("identity ensure returned %d: %s %s", code, stdout, stderr)
	}
	keys := adminJSON[protocol.InitKeysResult](t, fixture, "protocol", "init")
	if keys.Fingerprint == "" {
		t.Fatal("protocol init omitted the publisher fingerprint")
	}

	const markdown = "# Room protocol\n\nReply to the originating question.\n\n\x60\x60\x60json\n{\"id\":\"agent-bus\",\"rules\":{\"PROGRESS\":{\"required\":[]}}}\n\x60\x60\x60\n"
	bundlePath := filepath.Join(root, "bundle.json")
	code, stdout, stderr = runCLITest(t, root, fixture.Env, markdown, "protocol", "compile", "--in", "-", "--out", bundlePath, "--json")
	if code != ExitOK {
		t.Fatalf("protocol compile returned %d: %s %s", code, stdout, stderr)
	}
	var compiled protocol.MarkdownCompileResult
	if err := json.Unmarshal([]byte(stdout), &compiled); err != nil || compiled.Bundle == nil || compiled.Bundle.Title != "Agent Bus Protocol" || compiled.Digest == "" {
		t.Fatalf("unexpected compilation: %s (%v)", stdout, err)
	}

	for _, source := range []string{bundlePath, "-"} {
		code, validated, stderr := runCLITest(t, root, fixture.Env, stdout, "protocol", "validate", "--file", source, "--json")
		var result protocolValidation
		if err := json.Unmarshal([]byte(validated), &result); code != ExitOK || err != nil || !result.Valid || result.ID != compiled.Bundle.ID || result.Digest != compiled.Digest {
			t.Fatalf("validate %s returned %d: %s %s (%v)", source, code, validated, stderr, err)
		}
	}
	code, stdout, stderr = runCLITest(t, root, fixture.Env, "{", "protocol", "validate", "--file", "-")
	if code == ExitOK || !strings.Contains(stdout+stderr, "invalid JSON bundle") {
		t.Fatalf("invalid bundle returned %d: %s %s", code, stdout, stderr)
	}

	original := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "show")
	published := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "publish", "--expected", original.Revision, "--in", bundlePath)
	if published.Sequence != original.Sequence+1 || published.Bundle.Title != compiled.Bundle.Title {
		t.Fatalf("unexpected published revision: %+v", published)
	}
	code, stdout, stderr = runCLITest(t, root, fixture.Env, "", "protocol", "publish", "--expected", original.Revision, "--in", bundlePath)
	if code == ExitOK || !strings.Contains(stdout+stderr, "conflict") {
		t.Fatalf("publish against a stale revision returned %d: %s %s", code, stdout, stderr)
	}

	for _, source := range []string{"markdown", "confluence"} {
		page := adminJSON[protocol.RenderedPage](t, fixture, "protocol", "export", "--source", source)
		if page.Revision != published.Revision || page.Sequence != published.Sequence || !strings.Contains(page.Markdown, "Reply to the originating question.") {
			t.Fatalf("export %s did not reflect the published protocol: %+v", source, page)
		}
	}

	routed := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "switch", "--routes", "local")
	if !slices.Equal(routed.Bundle.Routes, []string{"local"}) || !slices.Contains(routed.Bundle.Capabilities, "routes-v1") {
		t.Fatalf("route switch did not preserve the declared override: %+v", routed.Bundle)
	}
	wired := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "switch", "--wire", " PROTOBUF-V2 ")
	if wired.Bundle.WireCodec != "protobuf-v2" || !slices.Equal(wired.Bundle.Routes, routed.Bundle.Routes) {
		t.Fatalf("wire switch did not preserve the route override: %+v", wired.Bundle)
	}
	code, stdout, stderr = runCLITest(t, root, fixture.Env, "", "protocol", "switch", "--wire", "auto", "--clear-wire")
	if code == ExitOK || !strings.Contains(stdout+stderr, "cannot combine") {
		t.Fatalf("conflicting switches returned %d: %s %s", code, stdout, stderr)
	}
	cleared := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "switch", "--clear-wire")
	if cleared.Bundle.WireCodec != "" {
		t.Fatalf("wire override is still present: %q", cleared.Bundle.WireCodec)
	}
	restored := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "rollback", "--to", original.Revision)
	if restored.Sequence != cleared.Sequence+1 || restored.Bundle.Title != original.Bundle.Title || len(restored.Bundle.Routes) != 0 {
		t.Fatalf("rollback did not activate the original bundle as a new revision: %+v", restored)
	}
	reloaded := adminJSON[protocol.ActivationRecord](t, fixture, "protocol", "reload")
	versions := adminJSON[[]protocol.ActivationRecord](t, fixture, "protocol", "versions")
	if reloaded.Revision != restored.Revision || len(versions) != 6 || versions[0].Revision != restored.Revision || versions[len(versions)-1].Revision != original.Revision {
		t.Fatalf("reload or version order differs from the signed history: revision=%s history=%+v", reloaded.Revision, versions)
	}
}
