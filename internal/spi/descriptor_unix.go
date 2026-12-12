//go:build unix

package spi

import (
	"os"
	"syscall"
)

func descriptorOwnedByUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}
