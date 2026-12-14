package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/protocol"
)

type workflowTool struct {
	t      *testing.T
	server *Server
	env    map[string]string
}

func (w workflowTool) success(name string, args map[string]any) string {
	w.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	text, isErr, rpcErr := callToolJSON(w.t, w.server, w.env, name, args)
	if rpcErr != nil || isErr {
		w.t.Fatalf("%s failed: text=%q error=%v rpc=%+v", name, text, isErr, rpcErr)
	}
	return text
}

func (w workflowTool) rejected(name string, args map[string]any, expected string) {
	w.t.Helper()
	text, isErr, rpcErr := callToolJSON(w.t, w.server, w.env, name, args)
	if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), strings.ToLower(expected)) {
		w.t.Fatalf("%s should report %q, got text=%q error=%v rpc=%+v", name, expected, text, isErr, rpcErr)
	}
}

type workflowRevision struct {
	Revision string `json:"revision"`
}

type workflowCompile struct {
	Valid  bool   `json:"valid"`
	Digest string `json:"digest"`
	Source struct {
		Type        string `json:"type"`
		Version     int    `json:"version"`
		PageID      string `json:"page_id"`
		PageVersion int    `json:"page_version"`
	} `json:"source"`
}

type workflowValidation struct {
	Valid  bool   `json:"valid"`
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

type workflowResult interface {
	workflowRevision | workflowCompile | workflowValidation | protocol.ActivationRecord | []protocol.ActivationRecord
}

func decodeWorkflowResult[T workflowResult](t *testing.T, text string) T {
	t.Helper()
	var result T
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf("decode tool result: %v (%s)", err, text)
	}
	return result
}

func TestProtocolMCPCompilePublishRollback(t *testing.T) {
	cwd, _, env := setupMCPEnv(t)
	tools := workflowTool{t: t, server: NewServer(ServerOptions{CWD: cwd, Env: env}), env: env}
	tools.success("protocol_init", nil)
	current := decodeWorkflowResult[workflowRevision](t, tools.success("protocol_show", nil))
	if len(current.Revision) != 64 {
		t.Fatalf("invalid active revision: %q", current.Revision)
	}

	const instruction = "Keep review notices in the release room."
	compiled := decodeWorkflowResult[workflowCompile](t, tools.success("protocol_compile", map[string]any{
		"source": "markdown", "title": "Review protocol", "markdown": instruction,
		"page_version": 2, "bundle_id": "review-protocol",
	}))
	if !compiled.Valid || len(compiled.Digest) != 64 || compiled.Source.Type != "markdown" || compiled.Source.Version != 2 {
		t.Fatalf("unexpected compile result: %+v", compiled)
	}
	confluence := decodeWorkflowResult[workflowCompile](t, tools.success("protocol_compile", map[string]any{
		"url": "https://docs.example.test/wiki/pages/42", "page_id": "42", "page_version": 3,
		"title": "Review protocol", "markdown": instruction,
	}))
	if !confluence.Valid || confluence.Source.PageID != "42" || confluence.Source.PageVersion != 3 {
		t.Fatalf("unexpected Confluence compile result: %+v", confluence)
	}

	built, err := protocol.ParseProtocolMarkdown(instruction, protocol.MarkdownCompileOptions{
		Title: "Review protocol", BundleID: "review-protocol",
		Source: map[string]any{"type": "markdown", "ref": "inline", "version": 2, "title": "Review protocol"},
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle := built.Bundle.CanonicalMap()
	validation := decodeWorkflowResult[workflowValidation](t, tools.success("protocol_validate", map[string]any{"bundle": bundle}))
	if !validation.Valid || validation.ID != "review-protocol" || validation.Digest != compiled.Digest {
		t.Fatalf("validation lost the compiled bundle identity: %+v", validation)
	}

	tools.rejected("protocol_publish", map[string]any{"bundle": bundle, "expected_revision": strings.Repeat("f", 64)}, "revision")
	published := decodeWorkflowResult[protocol.ActivationRecord](t, tools.success("protocol_publish", map[string]any{
		"bundle": bundle, "expected_revision": current.Revision,
	}))
	if published.Revision == current.Revision || published.Bundle == nil || published.Bundle.ID != validation.ID {
		t.Fatalf("publication did not create the requested verified revision: %+v", published)
	}
	reloaded := decodeWorkflowResult[workflowRevision](t, tools.success("protocol_reload", nil))
	if reloaded.Revision != published.Revision {
		t.Fatalf("revision after reload = %s, want %s", reloaded.Revision, published.Revision)
	}
	for _, args := range []map[string]any{nil, {"source": "markdown"}} {
		export := tools.success("protocol_export", args)
		if !strings.Contains(export, instruction) || !strings.Contains(export, published.Revision) {
			t.Fatalf("export lost instructions or revision: %q", export)
		}
	}
	tools.rejected("protocol_resume", map[string]any{"expected_revision": published.Revision}, "no staged transition")
	rolledBack := decodeWorkflowResult[protocol.ActivationRecord](t, tools.success("protocol_rollback", map[string]any{
		"revision": current.Revision, "expected_revision": published.Revision,
	}))
	if rolledBack.Revision == current.Revision || rolledBack.Revision == published.Revision || rolledBack.Bundle == nil ||
		rolledBack.Bundle.ID == published.Bundle.ID {
		t.Fatalf("rollback did not reactivate the earlier bundle as a fresh revision: %+v", rolledBack)
	}
	history := decodeWorkflowResult[[]protocol.ActivationRecord](t, tools.success("protocol_versions", nil))
	if len(history) < 3 || history[0].Revision != rolledBack.Revision || history[1].Revision != published.Revision {
		t.Fatalf("signed history is not newest-first: %+v", history)
	}
}
