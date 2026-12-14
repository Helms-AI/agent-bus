package enroll

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestOpenCredentialStoreSelectionIsScopedToExplicitRuntime(t *testing.T) {
	home := t.TempDir()
	privateDir := filepath.Join(home, "private")
	for _, tc := range []struct {
		name, platform, store, expected string
		available                       bool
	}{
		{"explicit file on darwin", "darwin", "file", "file", true},
		{"automatic keychain when available", "darwin", "", "keychain", true},
		{"automatic file when helper unavailable", "darwin", "", "file", false},
		{"non-darwin automatic file", "linux", "", "file", true},
		{"explicit keychain", "linux", "keychain", "keychain", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"HOME": home, "AGENT_BUS_CREDENTIAL_DIR": "~/private", "AGENT_BUS_CREDENTIAL_STORE": tc.store}
			calls := 0
			store, err := OpenStore(OpenStoreOptions{
				Platform: tc.platform, Env: env, Home: home, Account: "fixture",
				Run: func(args []string, stdin string) CommandResult {
					calls++
					if len(args) != 1 || args[0] != "help" || stdin != "" {
						t.Fatal("credential backend selection performed an unexpected helper action")
					}
					if tc.available {
						return CommandResult{Status: 0}
					}
					return CommandResult{Status: 1, Err: os.ErrNotExist}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			switch concrete := store.(type) {
			case *FileStore:
				if tc.expected != "file" || concrete.Dir != privateDir {
					t.Fatalf("wrong private directory: %q", concrete.Dir)
				}
			case *KeychainStore:
				if tc.expected != "keychain" || !strings.Contains(concrete.Describe(), "keychain") {
					t.Fatal("wrong keychain backend")
				}
			default:
				t.Fatalf("unsupported backend %T", store)
			}
			wantProbe := tc.platform == "darwin" && tc.store == ""
			if (calls > 0) != wantProbe {
				t.Fatalf("helper discovery calls: %d, want probe=%t", calls, wantProbe)
			}
		})
	}
	if _, err := OpenStore(OpenStoreOptions{Type: "unknown", Env: map[string]string{}}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unknown backend: %v", err)
	}
	if got := CredentialDir(map[string]string{"HOME": home}); got != filepath.Join(home, ".local", "state", "agent-bus", "credentials") {
		t.Fatalf("default credential directory: %q", got)
	}
	if got := CredentialDir(map[string]string{"HOME": home, "XDG_STATE_HOME": "~/state"}); got != filepath.Join(home, "state", "agent-bus", "credentials") {
		t.Fatalf("XDG credential directory: %q", got)
	}
}

func TestFileCredentialStoreHealthAndDeletion(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "private")
	store, err := NewFileStore(dir, home)
	if err != nil {
		t.Fatal(err)
	}
	if health := store.Health(); health["ok"] != true || health["exists"] != false {
		t.Fatalf("health before first write: %v", health)
	}
	const key = "fixture/value"
	if err := store.Set(key, "fixture-data"); err != nil {
		t.Fatal(err)
	}
	if health := store.Health(); health["ok"] != true || health["exists"] != true {
		t.Fatalf("health after first write: %v", health)
	}
	if err := store.Delete(key); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(key); err != nil {
		t.Fatalf("repeat deletion failed: %v", err)
	}
	if _, found, err := store.Get(key); found || err != nil {
		t.Fatalf("deleted value remained accessible: exists=%t, %v", found, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if health := store.Health(); health["ok"] != false || health["code"] != "insecure_permissions" {
			t.Fatalf("incorrect health for shared directory: %v", health)
		}
	}
	env := &EnvStore{Env: map[string]string{}}
	if err := env.Delete(key); !buserr.HasCode(err, "store_readonly") {
		t.Fatalf("environment store accepted deletion: %v", err)
	}
	if health := env.Health(); health["ok"] != true || !strings.Contains(env.Describe(), "env") {
		t.Fatalf("environment store health: %v", health)
	}
}
