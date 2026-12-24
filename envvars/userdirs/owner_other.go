//go:build !unix

package userdirs

import "os"

// ownedByCurrentUser admits every root where POSIX ownership is unavailable.
func ownedByCurrentUser(os.FileInfo) bool { return true }
