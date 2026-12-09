//go:build !unix

package codemode

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"

	"primeradiant.com/evener/execsupport/fsatomic"
)

var (
	otherGCLocksMu sync.Mutex
	otherGCLocks   = make(map[string]*sync.RWMutex)
)

func confinedTargetDir(wsRoot string, subdirs []string, create bool) (string, error) {
	cur := wsRoot
	if create {
		if err := os.MkdirAll(cur, 0o700); err != nil {
			return "", err
		}
	}
	info, err := os.Lstat(cur)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", ErrSymlinkRefused
	}
	if !info.IsDir() {
		return "", ErrNonRegularFile
	}
	for _, sub := range subdirs {
		cur = filepath.Join(cur, sub)
		if create {
			if err := os.Mkdir(cur, 0o700); err != nil && !os.IsExist(err) {
				return "", err
			}
		}
		info, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", ErrSymlinkRefused
		}
		if !info.IsDir() {
			return "", ErrNonRegularFile
		}
	}
	return cur, nil
}

func checkRegularOrAbsent(path string) (bool, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, 0, ErrSymlinkRefused
	}
	if !info.Mode().IsRegular() {
		return false, 0, ErrNonRegularFile
	}
	return true, info.Size(), nil
}

func confinedStatBlob(wsRoot string, hash string) (bool, int64, error) {
	dir, err := confinedTargetDir(wsRoot, []string{"blobs"}, false)
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	return checkRegularOrAbsent(filepath.Join(dir, hash))
}

func confinedHasRegularFile(wsRoot string, subdirs []string, name string) (bool, error) {
	dir, err := confinedTargetDir(wsRoot, subdirs, false)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	exists, _, err := checkRegularOrAbsent(filepath.Join(dir, name))
	return exists, err
}

func confinedReadRegularFile(wsRoot string, subdirs []string, name string, maxBytes int64) ([]byte, error) {
	dir, err := confinedTargetDir(wsRoot, subdirs, false)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	exists, size, err := checkRegularOrAbsent(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, os.ErrNotExist
	}
	if maxBytes > 0 && size > maxBytes {
		return nil, ErrBlobQuotaExceeded
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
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
	dir, err := confinedTargetDir(wsRoot, subdirs, true)
	if err != nil {
		return err
	}
	finalPath := filepath.Join(dir, name)
	if _, _, err := checkRegularOrAbsent(finalPath); err != nil {
		return err
	}
	return fsatomic.Write(finalPath, data, 0o600)
}

func confinedWriteBlobStream(wsRoot string, r io.Reader, maxBytes int64, sessionQuota int64, exemptHashes map[string]struct{}) (string, int64, bool, error) {
	dir, err := confinedTargetDir(wsRoot, []string{"blobs"}, true)
	if err != nil {
		return "", 0, false, err
	}
	tmpPath := filepath.Join(dir, ".tmp-"+randomTempSuffix())
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, false, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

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
	finalPath := filepath.Join(dir, sha256Hex)
	exists, existingSize, err := checkRegularOrAbsent(finalPath)
	if err != nil {
		return "", 0, false, err
	}
	netAdded := written
	if exists {
		netAdded = max(written-existingSize, 0)
	}
	if netAdded > 0 {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return "", 0, false, err
		}
		var totalUnreferenced int64
		for _, e := range entries {
			if validateBlobHash(e.Name()) != nil {
				continue
			}
			if _, exempt := exemptHashes[e.Name()]; exempt {
				continue
			}
			_, sz, err := checkRegularOrAbsent(filepath.Join(dir, e.Name()))
			if err != nil {
				return "", 0, false, err
			}
			totalUnreferenced += sz
		}
		if totalUnreferenced+netAdded > sessionQuota {
			return "", 0, false, ErrBlobQuotaExceeded
		}
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		return "", 0, false, err
	}
	cleanupTmp = false
	return sha256Hex, written, !exists, nil
}

func confinedListGenerationFiles(wsRoot string) ([]string, error) {
	return confinedListDirFiles(wsRoot, []string{"generations"})
}

func confinedListBlobFiles(wsRoot string) ([]string, error) {
	return confinedListDirFiles(wsRoot, []string{"blobs"})
}

func confinedListDirFiles(wsRoot string, subdirs []string) ([]string, error) {
	dir, err := confinedTargetDir(wsRoot, subdirs, false)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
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
	dir, err := confinedTargetDir(wsRoot, subdirs, false)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func lockWorkspaceGC(wsRoot string, exclusive bool) (func(), error) {
	return lockWorkspaceGCWithCreate(wsRoot, exclusive, exclusive)
}

func lockWorkspaceGCExisting(wsRoot string, exclusive bool) (func(), error) {
	return lockWorkspaceGCWithCreate(wsRoot, exclusive, false)
}

func lockWorkspaceGCWithCreate(wsRoot string, exclusive, create bool) (func(), error) {
	if _, err := confinedTargetDir(wsRoot, nil, create); err != nil {
		return nil, err
	}
	key := filepath.Clean(wsRoot)
	otherGCLocksMu.Lock()
	mu := otherGCLocks[key]
	if mu == nil {
		mu = &sync.RWMutex{}
		otherGCLocks[key] = mu
	}
	otherGCLocksMu.Unlock()
	if exclusive {
		mu.Lock()
		return mu.Unlock, nil
	}
	mu.RLock()
	return mu.RUnlock, nil
}
