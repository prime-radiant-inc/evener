//go:build linux || darwin

package hostlock

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type otherOwnerLockInfo struct {
	os.FileInfo
	uid uint32
}

func (f otherOwnerLockInfo) Sys() any { return &syscall.Stat_t{Uid: f.uid} }
func TestEndpointIsHeldRejectsOtherOwner(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if lockOwnedByCurrentUser(otherOwnerLockInfo{FileInfo: info, uid: uint32(os.Geteuid()) + 1}) {
		t.Fatal("accepted another OS user")
	}
}

func TestAcquireLockCreatesOwnerOnlyLockAndRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "evener")
	path := filepath.Join(root, "hub.lock")
	release, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	defer release()
	for p, want := range map[string]os.FileMode{root: 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("%s mode = %#o, want %#o", p, got, want)
		}
	}
}
