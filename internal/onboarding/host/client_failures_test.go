//go:build unix

package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostRoomPreparationValidatesEveryTransition(t *testing.T) {
	c := example(t)
	c.Owner, c.Room, c.LocalAgents = "owner", "review", []string{"worker"}
	for _, id := range c.local() {
		if err := privateDir(c.file("profiles", id), true); err != nil {
			t.Fatal(err)
		}
	}
	// Local stand-in for the executable used by client.call. Only public room
	// descriptions and member statuses cross this fixture's subprocess boundary.
	const script = `#!/bin/sh
set -eu
mode=$(cat ../../mode)
if [ "$1" = "--as-operator" ]; then shift 3; fi
case "$1 $2" in
"room create")
    [ "$mode" != create-fail ]
    ;;
"room show")
    case "$mode" in
    show-fail) exit 1 ;;
    show-malformed) printf 'not-json' ;;
    wrong-room) printf '{"name":"other","owner":"owner","state":"open","private":true}' ;;
    wrong-owner) printf '{"name":"review","owner":"other","state":"open","private":true}' ;;
    archived) printf '{"name":"review","owner":"owner","state":"archived","private":true}' ;;
    public) printf '{"name":"review","owner":"owner","state":"open","private":false}' ;;
    *) printf '{"name":"review","owner":"owner","state":"open","private":true}' ;;
    esac
    ;;
"room members")
    case "$mode" in
    roster-fail) exit 1 ;;
    roster-malformed) printf 'not-json'; exit 0 ;;
    esac
    if [ ! -e ../../roster-checked ]; then
        : > ../../roster-checked
        printf '[{"address":"owner","status":"member"},{"address":"left","status":"left"}]'
    else
        case "$mode" in
        final-fail) exit 1 ;;
        local-unconfirmed) printf '[{"address":"owner","status":"member"},{"address":"guest","status":"invited"}]' ;;
        guest-unconfirmed) printf '[{"address":"owner","status":"member"},{"address":"worker","status":"member"}]' ;;
        *) printf '[{"address":"owner","status":"member"},{"address":"worker","status":"member"},{"address":"guest","status":"invited"}]' ;;
        esac
    fi
    ;;
"room invite")
    printf '%s\n' "$@" > ../../invite-args
    [ "$mode" != invite-fail ]
    ;;
"room join")
    [ "$mode" != join-fail ]
    ;;
*) exit 1 ;;
esac
`
	executable := filepath.Join(t.TempDir(), "fixture-client")
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cl := client{config: c, binary: executable}
	for _, tc := range []struct {
		mode, listing, want string
	}{
		{"invalid-listing", "invalid", "cannot list rooms"},
		{"create-fail", "[]", "cannot create private room"},
		{"show-fail", "[]", "must be private"},
		{"show-malformed", "[]", "must be private"},
		{"wrong-room", "[]", "must be private"},
		{"wrong-owner", "[]", "must be private"},
		{"archived", "[]", "must be private"},
		{"public", "[]", "must be private"},
		{"roster-fail", "[]", "cannot verify room roster"},
		{"roster-malformed", "[]", "cannot verify room roster"},
		{"invite-fail", "[]", "room invitation failed"},
		{"join-fail", "[]", "local agent could not join"},
		{"final-fail", "[]", "cannot verify room roster"},
		{"local-unconfirmed", "[]", "local room membership unconfirmed"},
		{"guest-unconfirmed", "[]", "guest invitation unconfirmed"},
		{"ready", `[{"name":"review"}]`, ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			_ = os.Remove(c.file("roster-checked"))
			_ = os.Remove(c.file("invite-args"))
			if err := os.WriteFile(c.file("mode"), []byte(tc.mode), 0o600); err != nil {
				t.Fatal(err)
			}
			err := cl.ensureRoom(t.Context(), []byte(tc.listing), []string{"guest", "left"})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected %q, got %v", tc.want, err)
				}
				return
			}
			// The fixture's final response leaves the former guest out, so pass
			// only new guests to activation. The captured first invitation proves
			// that a previous member is never re-invited implicitly.
			if err == nil || !strings.Contains(err.Error(), "guest invitation unconfirmed") {
				t.Fatalf("missing prior member was silently treated as invited: %v", err)
			}
			actual, err := os.ReadFile(c.file("invite-args"))
			if err != nil || string(actual) != "room\ninvite\nreview\nworker\nguest\n--json\n" {
				t.Fatalf("unexpected invite command: %q, %v", actual, err)
			}
		})
	}
	if err := os.Remove(c.file("roster-checked")); err != nil {
		t.Fatal(err)
	}
	if err := cl.ensureRoom(t.Context(), []byte(`[{"name":"review"}]`), []string{"guest"}); err != nil {
		t.Fatalf("healthy room would not start: %v", err)
	}
}
