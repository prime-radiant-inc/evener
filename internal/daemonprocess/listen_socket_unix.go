//go:build linux || darwin

package daemonprocess

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func privateFallbackRoot() string {
	return fmt.Sprintf("/tmp/evr-%d", os.Geteuid())
}

func statUID(info os.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

func isOwnerOnlyDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.Mode().IsDir() || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	uid, ok := statUID(info)
	return ok && uid == os.Geteuid()
}

func ensurePrivateSocketRoot(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.Mode().IsDir() {
		return fmt.Errorf("socket root %s is not a directory", dir)
	}
	uid, ok := statUID(info)
	if !ok || uid != os.Geteuid() {
		return fmt.Errorf("socket root %s is not owned by uid %d", dir, os.Geteuid())
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.Mode().IsDir() || info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("socket root %s is not owner-only", dir)
		}
		if uid, ok = statUID(info); !ok || uid != os.Geteuid() {
			return fmt.Errorf("socket root %s is not owned by uid %d", dir, os.Geteuid())
		}
	}
	return nil
}

func acquirePrivateSocketLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func tryLockExistingFile(path string) (f *os.File, locked bool, missing bool) {
	file, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, true
	}
	if err != nil {
		return nil, false, false
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, false, false
	}
	return file, true, false
}

func releasePrivateSocketLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}
