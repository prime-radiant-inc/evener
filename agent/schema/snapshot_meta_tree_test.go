package schema

import (
	"os"
	"path/filepath"
	"testing"
)

type sessionMetaTree struct {
	validIDs []string
	files    map[string]string
	symlinks map[string]string
	dirs     []string
}

// buildSessionMetaTree creates a temp project directory with a sessions
// directory holding the tree's valid metas, regular files, symlinked metas,
// and directories. Valid metas are saved through the production writer; the
// other entries are written directly, with each symlink's content placed in
// a target file in its own temp dir.
func buildSessionMetaTree(t *testing.T, tree sessionMetaTree) string {
	t.Helper()
	dir := t.TempDir()
	sessionsDir := SessionsDir(dir)
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range tree.validIDs {
		if err := SaveSessionMetaWithFS(sessionMetaFS, dir, SessionMeta{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range tree.files {
		if err := os.WriteFile(filepath.Join(sessionsDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range tree.symlinks {
		target := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(sessionsDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range tree.dirs {
		if err := os.Mkdir(filepath.Join(sessionsDir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
