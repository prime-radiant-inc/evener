//go:build unix

package codemode

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func openConfinedDir(wsRoot string, subdirs []string, create bool) (int, error) {
	if create {
		if err := os.MkdirAll(filepath.Dir(wsRoot), 0o700); err != nil {
			return -1, err
		}
		if err := os.Mkdir(wsRoot, 0o700); err != nil && !os.IsExist(err) {
			return -1, err
		}
	}

	curFd, err := unix.Open(wsRoot, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, mapOpenErr(err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(curFd, &st); err != nil {
		_ = unix.Close(curFd)
		return -1, err
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFDIR {
		_ = unix.Close(curFd)
		return -1, ErrNonRegularFile
	}

	for _, sub := range subdirs {
		if create {
			if err := unix.Mkdirat(curFd, sub, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				_ = unix.Close(curFd)
				return -1, err
			}
		}
		nextFd, err := unix.Openat(curFd, sub, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = unix.Close(curFd)
			return -1, mapOpenErr(err)
		}
		if err := unix.Fstat(nextFd, &st); err != nil {
			_ = unix.Close(nextFd)
			_ = unix.Close(curFd)
			return -1, err
		}
		if (st.Mode & unix.S_IFMT) != unix.S_IFDIR {
			_ = unix.Close(nextFd)
			_ = unix.Close(curFd)
			return -1, ErrNonRegularFile
		}
		_ = unix.Close(curFd)
		curFd = nextFd
	}
	return curFd, nil
}

func mapOpenErr(err error) error {
	if errors.Is(err, unix.ELOOP) {
		return fmt.Errorf("%w: %w", ErrSymlinkRefused, err)
	}
	if errors.Is(err, unix.ENOENT) {
		return os.ErrNotExist
	}
	return err
}

func confinedStatEntry(dirFd int, name string) (exists bool, size int64, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, 0, nil
		}
		return false, 0, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return false, 0, ErrSymlinkRefused
	case unix.S_IFREG:
		return true, st.Size, nil
	default:
		return false, 0, ErrNonRegularFile
	}
}

func confinedStatBlob(wsRoot string, hash string) (bool, int64, error) {
	dirFd, err := openConfinedDir(wsRoot, []string{"blobs"}, false)
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	defer func() { _ = unix.Close(dirFd) }()

	return confinedStatEntry(dirFd, hash)
}

func confinedHasRegularFile(wsRoot string, subdirs []string, name string) (bool, error) {
	dirFd, err := openConfinedDir(wsRoot, subdirs, false)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = unix.Close(dirFd) }()

	exists, _, err := confinedStatEntry(dirFd, name)
	return exists, err
}

func confinedReadRegularFile(wsRoot string, subdirs []string, name string, maxBytes int64) ([]byte, error) {
	dirFd, err := openConfinedDir(wsRoot, subdirs, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFd) }()

	fd, err := unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, mapOpenErr(err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, ErrNonRegularFile
	}
	if maxBytes > 0 && st.Size > maxBytes {
		_ = unix.Close(fd)
		return nil, ErrBlobQuotaExceeded
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()

	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, ErrBlobQuotaExceeded
		}
		return data, nil
	}
	return io.ReadAll(f)
}

func confinedWriteRegularFileAtomic(wsRoot string, subdirs []string, name string, data []byte) error {
	dirFd, err := openConfinedDir(wsRoot, subdirs, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFd) }()

	// Refuse writing over a planted symlink or non-regular entry.
	if _, _, err := confinedStatEntry(dirFd, name); err != nil {
		return err
	}

	tmpName := ".tmp-" + randomTempSuffix()
	fd, err := unix.Openat(dirFd, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return mapOpenErr(err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = unix.Unlinkat(dirFd, tmpName, 0)
		}
	}()

	f := os.NewFile(uintptr(fd), tmpName)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	if err := unix.Renameat(dirFd, tmpName, dirFd, name); err != nil {
		return err
	}
	cleanupTmp = false
	return unix.Fsync(dirFd)
}

func confinedWriteBlobStream(wsRoot string, r io.Reader, maxBytes int64, sessionQuota int64, exemptHashes map[string]struct{}) (string, int64, bool, error) {
	dirFd, err := openConfinedDir(wsRoot, []string{"blobs"}, true)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = unix.Close(dirFd) }()

	tmpName := ".tmp-" + randomTempSuffix()
	fd, err := unix.Openat(dirFd, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", 0, false, mapOpenErr(err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = unix.Unlinkat(dirFd, tmpName, 0)
		}
	}()

	f := os.NewFile(uintptr(fd), tmpName)
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), io.LimitReader(r, maxBytes+1))
	if copyErr != nil {
		_ = f.Close()
		return "", 0, false, copyErr
	}
	if written > maxBytes {
		_ = f.Close()
		return "", 0, false, ErrBlobQuotaExceeded
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", 0, false, err
	}
	if err := f.Close(); err != nil {
		return "", 0, false, err
	}

	sha256Hex := hex.EncodeToString(hasher.Sum(nil))
	exists, existingSize, err := confinedStatEntry(dirFd, sha256Hex)
	if err != nil {
		return "", 0, false, err
	}

	netAdded := written
	if exists {
		netAdded = max(written-existingSize, 0)
	}
	if netAdded > 0 {
		totalUnreferenced, err := confinedSumBlobBytesInDir(dirFd, exemptHashes)
		if err != nil {
			return "", 0, false, err
		}
		if totalUnreferenced+netAdded > sessionQuota {
			return "", 0, false, ErrBlobQuotaExceeded
		}
	}

	if err := unix.Renameat(dirFd, tmpName, dirFd, sha256Hex); err != nil {
		return "", 0, false, err
	}
	cleanupTmp = false
	if err := unix.Fsync(dirFd); err != nil {
		return "", 0, false, err
	}
	return sha256Hex, written, !exists, nil
}

func confinedListGenerationFiles(wsRoot string) ([]string, error) {
	return confinedListDirFiles(wsRoot, []string{"generations"})
}

func confinedListBlobFiles(wsRoot string) ([]string, error) {
	return confinedListDirFiles(wsRoot, []string{"blobs"})
}

func confinedListDirFiles(wsRoot string, subdirs []string) ([]string, error) {
	dirFd, err := openConfinedDir(wsRoot, subdirs, false)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	dirFile := os.NewFile(uintptr(dirFd), subdirs[len(subdirs)-1])
	defer func() { _ = dirFile.Close() }()
	return dirFile.Readdirnames(-1)
}

func confinedDeleteGenerations(wsRoot string, names []string) error {
	return confinedUnlinkFiles(wsRoot, []string{"generations"}, names)
}

func confinedDeleteBlobs(wsRoot string, hashes []string) error {
	return confinedUnlinkFiles(wsRoot, []string{"blobs"}, hashes)
}

func confinedUnlinkFiles(wsRoot string, subdirs []string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	dirFd, err := openConfinedDir(wsRoot, subdirs, false)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = unix.Close(dirFd) }()
	removed := false
	for _, name := range names {
		if err := unix.Unlinkat(dirFd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
		removed = true
	}
	if removed {
		return unix.Fsync(dirFd)
	}
	return nil
}

func confinedSumBlobBytesInDir(dirFd int, exemptHashes map[string]struct{}) (int64, error) {
	dupFd, err := unix.FcntlInt(uintptr(dirFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	dirFile := os.NewFile(uintptr(dupFd), "blobs")
	defer func() { _ = dirFile.Close() }()

	if _, err := dirFile.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	names, err := dirFile.Readdirnames(-1)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, name := range names {
		if validateBlobHash(name) != nil {
			continue
		}
		if _, exempt := exemptHashes[name]; exempt {
			continue
		}
		_, size, err := confinedStatEntry(dirFd, name)
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

func lockWorkspaceGC(wsRoot string, exclusive bool) (func(), error) {
	return lockWorkspaceGCWithCreate(wsRoot, exclusive, exclusive)
}

func lockWorkspaceGCExisting(wsRoot string, exclusive bool) (func(), error) {
	return lockWorkspaceGCWithCreate(wsRoot, exclusive, false)
}

func lockWorkspaceGCWithCreate(wsRoot string, exclusive, create bool) (func(), error) {
	dirFd, err := openConfinedDir(wsRoot, nil, create)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFd) }()

	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_CLOEXEC
	lockFd, err := unix.Openat(dirFd, ".gc.lock", flags|unix.O_CREAT, 0o600)
	if errors.Is(err, unix.ENOENT) {
		// On Darwin, O_CREAT can report ENOENT when another caller creates the lock first.
		lockFd, err = unix.Openat(dirFd, ".gc.lock", flags, 0)
	}
	if err != nil {
		return nil, mapOpenErr(err)
	}
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	for {
		err = unix.Flock(lockFd, how)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = unix.Close(lockFd)
		return nil, err
	}
	return func() {
		_ = unix.Flock(lockFd, unix.LOCK_UN)
		_ = unix.Close(lockFd)
	}, nil
}
