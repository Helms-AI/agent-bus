package identity

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHarnessDiscoveryFallsBackToExistingConfigurationDirectories(t *testing.T) {
	home := t.TempDir()
	codex := filepath.Join(home, ".codex")
	if err := os.Mkdir(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	claude := t.TempDir()
	unavailable := filepath.Join(home, "missing")
	env := map[string]string{
		"HOME": home, "HARNESS_SPI_HOME": t.TempDir(), "CLAUDE_CONFIG_DIR": claude,
		"GEMINI_CLI_HOME": unavailable,
	}
	discovered := DetectHarnessesWithSPI(t.Context(), env, "workspace", home)
	if !slices.Equal(discovered.DetectedIDs, []string{"claude", "codex"}) {
		t.Fatalf("discovery from isolated configuration directories: %v", discovered.DetectedIDs)
	}
	for id, want := range map[string]string{"codex": codex, "claude": claude} {
		got := discovered.Harnesses[id]
		if !got.Detected || got.ConfigDir == nil || *got.ConfigDir != want || got.Adapter == nil || *got.Adapter != id {
			t.Fatalf("unexpected discovery for %s: %+v", id, got)
		}
	}
	if adapter := ResolveHarnessAdapterWithSPI(t.Context(), "codex-cli", env); adapter == nil || adapter.ID != "codex" {
		t.Fatalf("built-in alias was lost: %+v", adapter)
	}
	if adapter := ResolveHarnessAdapterWithSPI(t.Context(), "not-installed", env); adapter != nil {
		t.Fatalf("unknown harness resolved: %+v", adapter)
	}
}

func TestLaunchIdentitySeparatesExplicitHarnessSessionAndFolderFallback(t *testing.T) {
	repository := filepath.Join(t.TempDir(), "Example Repo")
	if err := os.MkdirAll(filepath.Join(repository, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(repository, "Nested Folder")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		cwd  string
		want LaunchIdentityResult
	}{
		{
			name: "explicit host and session override ambient session",
			env: map[string]string{
				"AGENT_BUS_HOST": "codex-cli", "AGENT_BUS_SESSION_ID": "selected",
				"CODEX_THREAD_ID": "background",
			},
			cwd:  nested,
			want: LaunchIdentityResult{Host: "codex", SessionID: "selected", Alias: "example-repo-codex"},
		},
		{
			name: "detected title and session",
			env: map[string]string{
				"CLAUDE_CODE_SESSION_ID": "native", "CLAUDE_CODE_SESSION_NAME": " Review ++ Draft! ",
			},
			want: LaunchIdentityResult{Host: "claude", SessionID: "native", Title: " Review ++ Draft! ", Alias: "review-draft"},
		},
		{
			name: "workspace when no harness or directory",
			env:  map[string]string{},
			want: LaunchIdentityResult{Host: "cli", Alias: "workspace-cli", Standalone: true},
		},
		{
			name: "folder when no git ancestor",
			env:  map[string]string{},
			cwd:  filepath.Join(t.TempDir(), "Offline Project"),
			want: LaunchIdentityResult{Host: "cli", Alias: "offline-project-cli", Standalone: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := LaunchIdentity(LaunchOptions{Env: tc.env, CWD: tc.cwd})
			if *got != tc.want {
				t.Fatalf("launch identity: got %+v, want %+v", *got, tc.want)
			}
		})
	}
}
