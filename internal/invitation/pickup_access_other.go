//go:build !windows

package invitation

import "os"

func makeCredentials(base *os.Root) error   { return base.Mkdir("credentials", 0700) }
func privateHandle(_ *os.File, _ bool) bool { return true }
