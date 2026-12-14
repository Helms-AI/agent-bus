package protocol

import (
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestConfluenceImportResolvesPageAndRequiresValidProvenance(t *testing.T) {
	for _, tc := range []struct{ url, supplied, want string }{
		{"https://wiki.example.test/pages/17/Fixture", "", "17"},
		{"https://wiki.example.test/wiki/view?pageId=18", "18", "18"},
		{"https://wiki.example.test/wiki/x/example", "19", "19"},
		{"https://wiki.example.test/wiki/entry", "20", "20"},
	} {
		target, err := ParseConfluenceURL(tc.url, tc.supplied)
		if err != nil || target.PageID != tc.want || target.URL != tc.url {
			t.Fatalf("page target for %q = %+v, %v", tc.url, target, err)
		}
	}
	for _, tc := range []struct {
		url, id, title string
		version        int
	}{
		{"://not-url", "", "Title", 1},
		{"https://wiki.example.test/wiki/x/example", "not-numeric", "Title", 1},
		{"https://wiki.example.test/wiki/view?pageId=invalid", "", "Title", 1},
		{"https://wiki.example.test/pages/17/Fixture", "", "Title", 0},
		{"https://wiki.example.test/pages/17/Fixture", "", "  ", 1},
	} {
		bundle, err := CompileConfluencePage(ConfluenceCompileOptions{
			URL: tc.url, PageID: tc.id, Title: tc.title, PageVersion: tc.version, Markdown: "Fixture instructions.",
		})
		if bundle != nil || !buserr.HasCode(err, "usage") {
			t.Fatalf("invalid import became a bundle: %+v, %v", bundle, err)
		}
	}
}

func TestProtocolYAMLBlockSequencesCannotSmuggleMapsIntoRouteList(t *testing.T) {
	for _, tc := range []struct{ list, reason string }{
		{"  -\n  - nats", "Invalid route"},
		{"  -\n    key: value", "Invalid route"},
		{"  - alias: nats", "Invalid route"},
		{"  - alias:", "Invalid route"},
		{"  - alias:\n    nested: value", "Invalid route"},
		{"  - alias: {bad}", "Invalid inline YAML map entry"},
		{"  - alias:\n    invalid line", "Invalid YAML mapping line"},
		{"  -\n    invalid line", "Invalid YAML mapping line"},
		{"  - 'nats:shadow'", "Invalid route"},
		{"  - nats\n  unrelated: data", "Unexpected YAML indentation"},
	} {
		t.Run(tc.list, func(t *testing.T) {
			md := "## Agent Bus rules\n\n~~~yaml\nroutes:\n" + tc.list + "\n~~~"
			result, err := ParseProtocolMarkdown(md, MarkdownCompileOptions{Title: "Fixture"})
			if result != nil || !buserr.HasCode(err, "invalid_protocol") || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("malformed route list = %+v, %v; expected %q", result, err, tc.reason)
			}
		})
	}
}
