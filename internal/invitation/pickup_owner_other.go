//go:build !unix && !windows

package invitation

import "os"

// Do not consume a one-use claim if native file privacy cannot be established.
func privateCredential(_ os.FileInfo, _ bool) bool { return false }
