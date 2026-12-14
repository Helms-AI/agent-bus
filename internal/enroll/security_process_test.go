//go:build unix

package enroll

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSecurityHelperSeparatesExitStatusFromLaunchFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)

	missing := defaultSecurityRun(nil, "")
	if missing.Status != -1 || missing.Stdout != "" || !errors.Is(missing.Err, exec.ErrNotFound) {
		t.Fatalf("missing helper returned %+v", missing)
	}

	helper := `#!/bin/sh
case "$1" in
    copy) IFS= read -r value; printf '%s' "$value" ;;
    missing) printf '%s' 'fixture diagnostic'; exit 44 ;;
    *) exit 3 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "security"), []byte(helper), 0o700); err != nil {
		t.Fatal(err)
	}
	got := defaultSecurityRun([]string{"copy"}, "fixture input\n")
	if got.Status != 0 || got.Stdout != "fixture input" || got.Err != nil {
		t.Fatalf("helper did not return its stdin fixture: %+v", got)
	}
	got = defaultSecurityRun([]string{"missing"}, "")
	if got.Status != 44 || got.Stdout != "fixture diagnostic" || got.Err != nil {
		t.Fatalf("helper exit was treated as a launch failure: %+v", got)
	}
}
