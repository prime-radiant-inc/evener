package hostops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// StoreWriteFaults are the fault-injection seams of WriteStoreFileAtomic.
// Each seam, when set, replaces or interrupts one step of the write so a
// test can drive that step's failure window deterministically; production
// callers pass the zero value.
type StoreWriteFaults struct {
	// BeforeRename fires between the temp write and the rename; its failure
	// aborts with the old contents still authoritative.
	BeforeRename func() error
	// AfterRename fires after the rename published the new contents and the
	// directory sync; its failure is reported with renamed=true.
	AfterRename func() error
	// SyncDir, when set, replaces every directory sync — the per-level
	// parent syncs of the durable directory creation as well as the
	// post-rename directory sync, the one failure point at which the write
	// has already replaced the store file, so a test can drive the
	// post-rename path deterministically.
	SyncDir func(afero.Fs, string) error
}

// WriteStoreFileAtomic durably publishes data as the store file at path,
// replacing what is there. subject names the store in wrapped step errors
// ("deletion state", "hostops store"); syncBoundary caps which directories
// the pre-rename durability syncs may open — parent entries are synced for
// directories at or below it, and empty means the walk's full scope (the
// hostops store's existing behavior), so a caller whose state root can sit
// beneath a directory it may not read passes that root. The write creates every missing
// directory level with each level's parent entry synced, preserves an
// existing owner-only owner-readable mode stricter than the temp default,
// and refuses to replace a target that is not a regular file: the
// fail-closed kind rule — a path swapped for a link or a fifo since it was
// last read is refused, not silently replaced. renamed reports whether the
// rename published the new contents; a failure after the rename is wrapped
// in postRenameError and reported with renamed=true. An unsupported sync
// (fsatomic.SyncUnsupported) is tolerated.
func WriteStoreFileAtomic(fs afero.Fs, path, subject, syncBoundary string, data []byte, faults StoreWriteFaults) (renamed bool, err error) {
	dir := filepath.Dir(path)
	sync := syncDirFS
	if faults.SyncDir != nil {
		sync = faults.SyncDir
	}
	if err := ensureStoreDir(fs, dir, syncBoundary, sync); err != nil {
		return false, fmt.Errorf("%s: %w", subject, err)
	}
	temp, err := afero.TempFile(fs, dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, fmt.Errorf("create temp %s: %w", subject, err)
	}
	tempPath := temp.Name()
	defer func() {
		if temp != nil {
			_ = temp.Close()
		}
		if !renamed {
			_ = fs.Remove(tempPath)
		}
	}()
	if _, err := temp.Write(data); err != nil {
		return false, fmt.Errorf("write temp %s: %w", subject, err)
	}
	// The temp file is created 0600; when the file it replaces already
	// carried a stricter owner-only, owner-readable mode, that mode is what
	// the replacement lands with — applied before the sync below, so the
	// mode the replacement carries is covered by the fsync the write
	// already pays for.
	if perm, ok := preservedMode(fs, path); ok {
		if err := fs.Chmod(tempPath, perm); err != nil {
			return false, fmt.Errorf("preserve %s mode: %w", subject, err)
		}
	}
	if err := temp.Sync(); err != nil && !fsatomic.SyncUnsupported(err) {
		return false, fmt.Errorf("sync temp %s: %w", subject, err)
	}
	if err := temp.Close(); err != nil {
		return false, fmt.Errorf("close temp %s: %w", subject, err)
	}
	temp = nil
	if faults.BeforeRename != nil {
		if err := faults.BeforeRename(); err != nil {
			return false, err
		}
	}
	// The fail-closed kind rule runs again immediately before the rename: a
	// path that was a regular file when it was opened can be swapped for a
	// link or a fifo since, and the rename would replace it instead of
	// refusing. The gap between this check and the rename cannot be closed
	// on the afero seam — there is no portable
	// rename-onto-a-regular-file-only — so this narrows the window to that
	// gap and makes every non-racy case refuse.
	kind, err := lstat(fs, path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("stat %s: %w", subject, err)
	default:
		if err := rejectNonStoreFileKind(path, kind); err != nil {
			return false, err
		}
	}
	if err := fs.Rename(tempPath, path); err != nil {
		return false, fmt.Errorf("rename %s: %w", subject, err)
	}
	renamed = true
	if err := sync(fs, dir); err != nil {
		return true, &postRenameError{err: err}
	}
	if faults.AfterRename != nil {
		if err := faults.AfterRename(); err != nil {
			return true, &postRenameError{err: err}
		}
	}
	return true, nil
}

// atOrBelowDir reports whether path is dir itself or a descendant of it,
// comparing cleaned paths.
func atOrBelowDir(path, dir string) bool {
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}
