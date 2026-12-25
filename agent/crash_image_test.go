package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// copyCrashImage copies a running session's state directory as it stands. A
// file that is gone before it is read was a temporary one.
func copyCrashImage(t *testing.T, stateDir, image string) {
	t.Helper()
	if err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		rel, err := filepath.Rel(stateDir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(image, rel), 0o700)
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(image, rel), data, 0o600)
	}); err != nil {
		t.Errorf("copy the crash image: %v", err)
	}
}
