package hostprovision

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

var errFileTooLarge = errors.New("file exceeds its size bound")

// resolveWriteTarget follows a dotfiles symlink to the file it owns, creates
// the target's parent, and leaves a path whose target does not exist at the
// path itself so a first save lands where the config root expects it.
func resolveWriteTarget(path string) (string, error) {
	target := path
	resolved, err := filepath.EvalSymlinks(path)
	switch {
	case err == nil:
		target = resolved
	case errors.Is(err, fs.ErrNotExist):
		linfo, lerr := os.Lstat(path)
		if lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("dangling symlink %q: target unavailable", path)
		} else if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
			return "", lerr
		}
	default:
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	return target, nil
}
func readFileLimit(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errFileTooLarge
	}
	return data, nil
}
