//go:build unix

package acpinstall

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/identifier"
)

const stageMarker = ".evener-installer"

// The lease identifies its private directory, so a copied or misplaced marker
// cannot authorize deletion. No downloads start before the locked lease is written.
func leaseContents(dir string, st os.FileInfo) string {
	s := st.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("evener-acp-install-v1 %s %d %d\n", filepath.Base(dir), s.Dev, s.Ino)
}

func newStaging(parent string) (string, func(), error) {
	dir, err := os.MkdirTemp(parent, ".install-")
	if err != nil {
		return "", nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		_ = unix.Rmdir(dir)
		return "", nil, err
	}
	marker, err := root.OpenFile(stageMarker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		_ = root.Close()
		_ = unix.Rmdir(dir)
		return "", nil, err
	}
	release := func() { _ = removeStage(root, dir); _ = root.Close(); _ = marker.Close() }
	st, err := root.Stat(".")
	if err == nil {
		err = unix.Flock(int(marker.Fd()), unix.LOCK_EX)
	}
	if err == nil {
		_, err = marker.WriteString(leaseContents(dir, st))
	}
	if err != nil {
		release()
		return "", nil, err
	}
	return filepath.Join(dir, "work"), release, nil
}

// RecoverStaging reclaims abandoned installer work. Missing or unrecognized
// leases (including pre-lease staging directories) are left alone.
func RecoverStaging(stateDir string) error {
	parent, err := harnessDir(stateDir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	result := err
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), ".install-") {
			if err := recoverStage(filepath.Join(parent, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, err)
			}
		}
	}
	return result
}

func recoverStage(dir string) error {
	marker, err := identifier.OpenRegularNoFollow(filepath.Join(dir, stageMarker))
	if err != nil {
		return nil
	}
	defer func() { _ = marker.Close() }()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	st, err := root.Stat(".")
	if err != nil {
		return err
	}
	want := leaseContents(dir, st)
	data, err := io.ReadAll(io.LimitReader(marker, int64(len(want)+1)))
	if err != nil || string(data) != want {
		return err
	}
	if err := unix.Flock(int(marker.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	locked, _ := marker.Stat()
	current, _ := root.Lstat(stageMarker)
	if !os.SameFile(locked, current) {
		return nil
	}
	return removeStage(root, dir)
}

func removeStage(root *os.Root, dir string) error {
	if err := root.RemoveAll("work"); err != nil {
		return err
	}
	if err := root.Remove(stageMarker); err != nil {
		return err
	}
	if err := unix.Rmdir(dir); !errors.Is(err, unix.ENOTEMPTY) {
		return err
	}
	return nil
}
