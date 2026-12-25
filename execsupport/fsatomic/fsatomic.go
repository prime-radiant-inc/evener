// Package fsatomic publishes a file's new contents atomically and durably: a
// reader sees the old file or the complete new one, and once Write returns the
// new contents survive a crash.
package fsatomic

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
)

// ErrPublished marks a Write error that happened after the rename: the new
// contents are already visible at path and only the directory sync that makes
// them durable failed. A caller that treats a failed Write as "nothing
// changed" must check for it, and either reconcile with the published file or
// accept it.
var ErrPublished = errors.New("contents published but not confirmed durable")

// File is an open file or directory of an FS.
type File interface {
	io.WriteCloser
	Sync() error
}

// FS is the filesystem a write goes to, for a store that is given one. An
// afero.Fs is an FS[afero.File].
type FS[F File] interface {
	Open(name string) (F, error)
	OpenFile(name string, flag int, perm os.FileMode) (F, error)
	Chmod(name string, mode os.FileMode) error
	Rename(oldName, newName string) error
	Remove(name string) error
}

type osFS struct{}

func (osFS) Open(name string) (*os.File, error) { return os.Open(name) }
func (osFS) OpenFile(name string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}
func (osFS) Chmod(name string, mode os.FileMode) error { return os.Chmod(name, mode) }
func (osFS) Rename(oldName, newName string) error      { return os.Rename(oldName, newName) }
func (osFS) Remove(name string) error                  { return os.Remove(name) }
func (osFS) Stat(name string) (os.FileInfo, error)     { return os.Stat(name) }
func (osFS) MkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}

// Write publishes data at path with permission perm. It writes a uniquely
// named temp file in path's directory (created exclusively, so a symlink
// planted at a predictable name is never followed), fsyncs it, sets perm
// outright so the process umask has no say, renames it over path, and fsyncs
// the directory so the rename itself is durable; a failure of that last step
// wraps ErrPublished.
//
// The parent directory must exist. Write makes the file durable in that
// directory; a caller that has to create it does so with MkdirAll, which makes
// the directory durable too. A failed write removes its
// temp file; a crash between the create and the rename leaves a stray "<name>.tmp-*" file behind, which
// is the cost of never reusing a name another process could plant.
func Write(path string, data []byte, perm os.FileMode) error {
	return WriteWithDirSync(path, data, perm, SyncDir)
}

// WriteFS is Write on the caller's filesystem, except that perm is minus the
// umask, as for a file the caller creates itself.
func WriteFS[F File](fs FS[F], path string, data []byte, perm os.FileMode) error {
	return write(fs, path, data, perm, true, func(dir string) error { return SyncDirFS(fs, dir) })
}

// WriteWithDirSync is Write with the caller's own directory sync, for a store
// whose tests must fail the sync after the rename deterministically (a real
// filesystem cannot be made to fail one sync of several). A syncDir error
// wraps ErrPublished exactly as a real sync failure does.
func WriteWithDirSync(path string, data []byte, perm os.FileMode, syncDir func(dir string) error) error {
	return write(osFS{}, path, data, perm, false, syncDir)
}

// WriteWithoutSync is Write for derived data a crash may lose because the
// owner rebuilds or replays it (a cache, an index): the same exclusive temp
// file, umask-proof permissions and rename, with no fsync of the file or its
// directory.
func WriteWithoutSync(path string, data []byte, perm os.FileMode) error {
	return write(osFS{}, path, data, perm, false, nil)
}

// createTemp creates a file beside path that did not exist before.
func createTemp[F File](fs FS[F], path string, perm os.FileMode) (temp F, name string, err error) {
	for range 10000 {
		name = path + ".tmp-" + strconv.FormatUint(uint64(rand.Uint32()), 10)
		temp, err = fs.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, os.ErrExist) {
			break
		}
	}
	return temp, name, err
}

// write publishes data at path; umasked leaves perm to the process umask, and a
// nil syncDir leaves out every sync.
func write[F File](fs FS[F], path string, data []byte, perm os.FileMode, umasked bool, syncDir func(dir string) error) error {
	dir := filepath.Dir(path)
	tempPerm := os.FileMode(0o600)
	if umasked {
		tempPerm = perm
	}
	temp, tempPath, err := createTemp(fs, path, tempPerm)
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	published := false
	defer func() {
		if !published {
			_ = fs.Remove(tempPath)
		}
	}()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if !umasked {
		if err := fs.Chmod(tempPath, perm); err != nil {
			_ = temp.Close()
			return fmt.Errorf("chmod temp file for %s: %w", path, err)
		}
	}
	if syncDir != nil {
		if err := temp.Sync(); err != nil && !SyncUnsupported(err) {
			_ = temp.Close()
			return fmt.Errorf("sync temp file for %s: %w", path, err)
		}
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temp file for %s: %w", path, err)
	}
	if err := fs.Rename(tempPath, path); err != nil {
		return fmt.Errorf("rename temp file over %s: %w", path, err)
	}
	published = true
	if syncDir == nil {
		return nil
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("%w: %w", ErrPublished, err)
	}
	return nil
}

// Remove deletes the file at path and syncs its directory so the deletion is
// durable. A file that is already gone is not an error, but its directory is
// still synced: the earlier attempt may have removed it and failed to sync.
func Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	if err := SyncDir(filepath.Dir(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SyncDir flushes dir's entries so a rename or removal inside it survives a
// crash. A filesystem that cannot sync directories at all is tolerated.
func SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		// Windows cannot flush a directory through a handle; NTFS journals
		// the rename itself.
		return nil
	}
	return SyncDirFS(osFS{}, dir)
}

// SyncDirFS is SyncDir on the caller's filesystem.
func SyncDirFS[F File](fs interface{ Open(name string) (F, error) }, dir string) error {
	d, err := fs.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", dir, err)
	}
	if err := d.Sync(); err != nil && !SyncUnsupported(err) {
		_ = d.Close()
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("close directory %s: %w", dir, err)
	}
	return nil
}

// DirFS is the filesystem MkdirAllFS creates directories on. An afero.Fs is a
// DirFS[afero.File].
type DirFS[F File] interface {
	Open(name string) (F, error)
	Stat(name string) (os.FileInfo, error)
	MkdirAll(path string, perm os.FileMode) error
	Remove(name string) error
}

// MkdirAll is os.MkdirAll that also syncs the name of every directory it
// creates in that directory's parent, so a file synced into dir later is still
// found after a crash. Whoever creates a directory syncs its name: one that is
// there already costs a stat and no sync.
//
// A refused sync is an error, and the created directories go again, so that the
// next call starts over. A parent this user may not read cannot be synced; that
// is tolerated, like a filesystem that cannot sync directories.
func MkdirAll(dir string, perm os.FileMode) error {
	return MkdirAllFS(osFS{}, dir, perm)
}

// MkdirAllFS is MkdirAll on the caller's filesystem.
func MkdirAllFS[F File](fs DirFS[F], dir string, perm os.FileMode) error {
	var created []string
	for level := filepath.Clean(dir); ; level = filepath.Dir(level) {
		info, err := fs.Stat(level)
		if err == nil && info.IsDir() && len(created) == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// A root that is not there has no parent to go on to.
		if err == nil || level == filepath.Dir(level) {
			break
		}
		created = append(created, level)
	}
	if err := fs.MkdirAll(dir, perm); err != nil {
		return err
	}
	for _, level := range created {
		err := SyncDirFS(fs, filepath.Dir(level))
		if err == nil || errors.Is(err, os.ErrPermission) {
			continue
		}
		for _, level := range created {
			_ = fs.Remove(level)
		}
		return fmt.Errorf("create directory %s: %w", level, err)
	}
	return nil
}

// SyncUnsupported reports whether a file or directory Sync failed because the
// filesystem cannot sync it at all: the operation is not implemented (ENOSYS),
// not supported (ENOTSUP), unknown to the driver (ENOTTY, reported for a full
// sync on exFAT under macOS), or rejected outright (EINVAL, which some
// filesystems answer a directory sync with). The atomic-rename idiom tolerates
// exactly these failures: failing the whole store because the filesystem has
// no sync would turn a durability nicety into a hard outage. Every other sync
// failure is a real one the caller reports.
func SyncUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOTTY) ||
		errors.Is(err, syscall.EINVAL)
}
