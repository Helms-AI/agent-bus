//go:build !unix

package spi

import "os"

// File permissions on non-POSIX systems are enforced by the host ACL.
func descriptorOwnedByUser(_ os.FileInfo) bool { return true }
