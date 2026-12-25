package userdirs

import (
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"primeradiant.com/evener/execsupport/fsatomic"
)

var warnLooseStateRoot sync.Once

// PrepareStateDir creates dir owner-only when it is missing, before Evener
// keeps state in it. When dir is, or is a project bucket in, Evener's own
// default state root, an existing root is tightened to 0700; its contents keep
// their modes, since the root alone decides who can reach them. Any other
// existing directory was chosen by the user, who may share it, so it keeps its
// mode.
//
// A mode is never a reason to stop: a root that cannot be tightened (another
// owner, a filesystem without modes) is used as it is, and a dir that cannot
// be created is reported by the caller that goes on to write there. An empty
// dir belongs to an unpersisted session and is ignored.
func PrepareStateDir(dir string) {
	if dir == "" {
		return
	}
	_ = fsatomic.MkdirAll(dir, 0o700)
	root := dir
	if home := StateHomeForBucketDir(dir); home != "" {
		root = filepath.Join(home, "evener")
	}
	info, err := os.Stat(root)
	if err != nil || info.Mode().Perm()&0o077 == 0 || !isDefaultStateRoot(info) {
		return
	}
	if err := os.Chmod(root, info.Mode().Perm()&0o700); err != nil {
		warnLooseStateRoot.Do(func() {
			slog.Warn("state root left accessible to other accounts", "error", err)
		})
	}
}

func isDefaultStateRoot(info os.FileInfo) bool {
	root, err := DefaultStateRoot()
	if err != nil {
		return false
	}
	defaultInfo, err := os.Stat(root)
	return err == nil && os.SameFile(info, defaultInfo)
}
