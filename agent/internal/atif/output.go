package atif

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// WriteFile replaces only the output name. Truncating its inode could destroy
// a different session's history through a hard link or a swapped symlink.
func WriteFile(path string, data []byte) error {
	if strings.HasSuffix(strings.ToLower(filepath.Base(path)), schema.SessionTranscriptSuffix) {
		return fmt.Errorf("cannot export ATIF over a transcript: %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	dst, err := os.Lstat(path)
	if os.IsNotExist(err) {
		// Only new exports take the process umask.
		return fsatomic.WriteFS(afero.NewOsFs(), path, data, 0o644)
	}
	if err != nil {
		return fmt.Errorf("inspect ATIF output: %w", err)
	}
	if !dst.Mode().IsRegular() {
		return fmt.Errorf("ATIF output must be a regular file: %s", path)
	}
	// Rename checks the directory's permissions, not the saved trajectory's.
	probe, err := os.OpenFile(path, os.O_WRONLY|probeFlags, 0)
	if err != nil {
		return fmt.Errorf("open ATIF output: %w", err)
	}
	opened, err := probe.Stat()
	if closeErr := probe.Close(); closeErr != nil {
		return closeErr
	}
	if err != nil {
		return err
	}
	if !os.SameFile(dst, opened) {
		return fmt.Errorf("ATIF output changed: %s", path)
	}
	return fsatomic.Write(path, data, opened.Mode().Perm())
}
