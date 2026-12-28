//go:build !windows

package invitation

import "os"

func makeCredentials(base *os.Root) error   { return base.Mkdir("credentials", 0700) }
func privateHandle(_ *os.File, _ bool) bool { return true }

func reserveCredential(dir *os.Root, name string) (*os.File, error) {
	return dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}
