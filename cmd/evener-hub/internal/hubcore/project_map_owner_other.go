//go:build !unix

package hubcore

import "os"

func sameEffectiveOwner(os.FileInfo) bool { return true }
