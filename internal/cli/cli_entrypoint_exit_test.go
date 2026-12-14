package cli

import (
	"strings"
	"testing"
)

func TestCLIMissingCommandWritesUsageToStderr(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{"HOME": root}
	code, stdout, stderr := runCLITest(t, root, env, "")
	if code != ExitUsage || stdout != "" || !strings.Contains(stderr, "Usage:") || !strings.Contains(stderr, "mcp") {
		t.Fatalf("missing command did not return standard usage: %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
