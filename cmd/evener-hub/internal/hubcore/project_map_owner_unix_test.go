//go:build unix

package hubcore

import (
	"os"
	"syscall"
	"testing"
)

type syntheticOwnerFileInfo struct {
	os.FileInfo
	sys any
}

func (f syntheticOwnerFileInfo) Sys() any { return f.sys }

func TestSameEffectiveOwnerRejectsMismatchedUID(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	euid := uint32(os.Geteuid())
	if !sameEffectiveOwner(syntheticOwnerFileInfo{FileInfo: info, sys: &syscall.Stat_t{Uid: euid}}) {
		t.Fatalf("sameEffectiveOwner rejected effective UID %d", euid)
	}
	if sameEffectiveOwner(syntheticOwnerFileInfo{FileInfo: info, sys: &syscall.Stat_t{Uid: euid + 1}}) {
		t.Fatalf("sameEffectiveOwner accepted mismatched UID %d (euid=%d)", euid+1, euid)
	}
	if sameEffectiveOwner(syntheticOwnerFileInfo{FileInfo: info, sys: nil}) {
		t.Fatal("sameEffectiveOwner accepted FileInfo without *syscall.Stat_t")
	}
	if sameEffectiveOwner(nil) {
		t.Fatal("sameEffectiveOwner accepted nil FileInfo")
	}
}
