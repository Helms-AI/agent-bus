package protocol

import (
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestProtocolMarkdownBackupPreservesRulesWithoutImportingProvenance(t *testing.T) {
	instructions := "Use an ordinary sentence when reporting status."
	for _, tc := range []struct {
		title string
		id    string
	}{
		{"  Révision / 1 ", "revision-1"},
		{"☃", "protocol"},
		{strings.Repeat("long-name-", 10), strings.TrimRight(strings.Repeat("long-name-", 10)[:64], "-")},
	} {
		parsed, err := ParseProtocolMarkdown(instructions, MarkdownCompileOptions{Title: tc.title})
		if err != nil || parsed.Bundle.ID != tc.id || parsed.HasRulesBlock || parsed.Bundle.Instructions != instructions {
			t.Fatalf("compile title %q = %+v, %v", tc.title, parsed, err)
		}
	}
	r := openProtocolFaultRegistry(t, RegistryOptions{Store: NewMemoryProtocolStore(nil)})
	bundle := BuiltinProtocol()
	bundle.Instructions = instructions
	bundle.Routes = []string{"nats"}
	bundle.Source = map[string]any{"page_id": "16", "page_version": 2, "title": "Source fixture"}
	head, err := r.Publish(t.Context(), bundle, PublishOptions{Actor: "publisher"})
	if err != nil {
		t.Fatal(err)
	}
	backup := RenderProtocolMarkdown(head)
	if backup.Bytes != len(backup.Markdown) || backup.Revision != head.Revision || backup.Sequence != head.Sequence ||
		!strings.Contains(backup.Markdown, "This document is a copy") || !strings.Contains(backup.Markdown, instructions) {
		t.Fatalf("unexpected backup document: %+v", backup)
	}
	recovered, err := ParseProtocolMarkdown(backup.Markdown, MarkdownCompileOptions{Title: backup.Title})
	if err != nil {
		t.Fatal(err)
	}
	withoutOrigin := head.Bundle.Clone()
	withoutOrigin.Source = nil
	want, err := withoutOrigin.Digest()
	if err != nil || recovered.Digest != want || recovered.Backup["revision"] != head.Revision || recovered.Bundle.Source != nil {
		t.Fatalf("backup did not keep authoring metadata separate from signed rules: %+v, %v", recovered, err)
	}
	origin, ok := recovered.Backup["imported_from"].(map[string]any)
	if !ok || origin["page_id"] != "16" {
		t.Fatalf("document lost informational provenance: %+v", recovered.Backup)
	}
	if _, err := ParseProtocolMarkdown(backup.Markdown, MarkdownCompileOptions{Title: backup.Title, BundleID: "invalid id"}); !buserr.HasCode(err, "invalid_protocol") {
		t.Fatalf("explicit invalid bundle id was not rejected: %v", err)
	}
}
