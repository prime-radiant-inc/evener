//go:build unix

package hubcore

import (
	"os"
	"syscall"
)

func sameEffectiveOwner(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	euid := os.Geteuid()
	if euid < 0 {
		return false
	}
	return st.Uid == uint32(euid)
}
