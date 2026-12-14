package identity

import (
	"os"
	"path/filepath"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestVerifiedSessionListCombinesWorkspaceHostAndMetadataFilters(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	repo := filepath.Join(base, "fixture-repository")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "identity-state")
	primary, err := EnsureIdentity(ctx, EnsureOptions{
		Root: root, CWD: repo, Host: "codex", Session: "primary", Principal: "fixture",
		Metadata: map[string]string{"team": "review"}, ViewingRoom: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root: root, CWD: base, Host: "claude", Session: "secondary",
	}); err != nil {
		t.Fatal(err)
	}
	filter := ListOptions{
		Root: root, Repo: "fixture-repository", Host: "codex-cli", Active: true,
		Metadata: map[string]string{"team": "review"}, ViewingRoom: "review",
	}
	items, err := ListSessions(ctx, nil, filter)
	if err != nil || len(items) != 1 || items[0].Address != primary.Address ||
		items[0].Presence != PresenceViewing || items[0].Repository == nil || *items[0].Repository != filter.Repo {
		t.Fatalf("mixed filter returned %+v: %v", items, err)
	}
	for _, modify := range []func(*ListOptions){
		func(o *ListOptions) { o.Host = "claude" },
		func(o *ListOptions) { o.Repo = "missing" },
		func(o *ListOptions) { o.ViewingRoom = "other" },
		func(o *ListOptions) { o.Metadata = map[string]string{"team": "different"} },
	} {
		incompatible := filter
		modify(&incompatible)
		if rows, err := ListSessions(ctx, nil, incompatible); err != nil || len(rows) != 0 {
			t.Fatalf("incompatible filters returned %+v: %v", rows, err)
		}
	}
	for _, query := range []ListOptions{
		{Root: root, Operator: "unassigned"}, {Root: root, Metadata: map[string]string{"unknown": "none"}},
	} {
		if rows, err := ListSessions(ctx, nil, query); err != nil || len(rows) != 0 {
			t.Fatalf("missing attribution or metadata matched: %+v, %v", rows, err)
		}
	}
	if _, err := ListSessions(ctx, nil, ListOptions{Root: root, ActorKind: "unrecognized"}); !buserr.HasCode(err, "usage") {
		t.Fatalf("invalid filter returned %v", err)
	}
}
