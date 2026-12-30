package jobview

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/envvars/userdirs"
)

var lstatJobOutputFile = os.Lstat

// jobOutputOpenRoot anchors the descriptor walk at projects/ so the bucket
// and all directories below it are walked without following symlinks. The
// projects/ directory itself is opened with O_NOFOLLOW. Ancestors above it
// remain trusted so a symlinked home or state root works. Paths outside the
// projects layout use a no-follow open of the leaf.
func jobOutputOpenRoot(path string) string {
	candidate := filepath.Dir(filepath.Clean(path))
	for {
		if stateHome := userdirs.StateHomeForBucketDir(candidate); stateHome != "" {
			return filepath.Join(stateHome, "evener", "projects")
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return ""
		}
		candidate = parent
	}
}

var openJobOutputFile = func(path string) (*os.File, error) {
	before, err := lstatJobOutputFile(path)
	if err != nil {
		return nil, fmt.Errorf("stat job output before open: %w", err)
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("job output %q is not a regular file", path)
	}
	var f *os.File
	if root := jobOutputOpenRoot(path); root != "" {
		f, err = execenv.OpenRegularBeneathRoot(path, root)
	} else {
		f, err = execenv.OpenRegularNoFollow(path)
	}
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat opened job output: %w", err)
	}
	if !os.SameFile(before, after) {
		_ = f.Close()
		return nil, fmt.Errorf("job output %q changed between validation and open", path)
	}
	return f, nil
}

// readOpenedJobOutput runs read on the job output opened through
// openJobOutputFile, reopening once when the output changed during the read.
func readOpenedJobOutput[T any](path string, read func(*os.File) (T, error)) (T, error) {
	for attempt := range 2 {
		f, err := openJobOutputFile(path)
		if err != nil {
			var zero T
			return zero, err
		}
		result, readErr := read(f)
		_ = f.Close()
		if errors.Is(readErr, jobstore.ErrOutputChangedDuringRead) && attempt == 0 {
			continue
		}
		return result, readErr
	}
	panic("unreachable")
}
