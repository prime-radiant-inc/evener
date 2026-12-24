package hubcore

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// The session-search mirror holds names, prompts and working directories, so
// it must already be owner-only when SQLite first opens it: a mode applied
// after the write leaves it readable for the whole write, or for good if the
// hub dies before the write finishes.
func TestPastIndexMirrorIsOwnerOnlyBeforeSQLiteOpensIt(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "project-x-0123456789")
	writeMeta(t, proj, schema.SessionMeta{
		ID:             "02wMz5TxvLgZ6BB3uYgqz5",
		UpdatedAt:      time.Now(),
		OriginalPrompt: "sensitive prompt",
	})
	dbPath := filepath.Join(root, "index.db.session-search.db")
	idx := NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath)
	var opened int
	idx.openDB = func(driver, dsn string) (*sql.DB, error) {
		info, err := os.Stat(dbPath)
		if err != nil {
			t.Errorf("mirror missing when SQLite opens it: %v", err)
		} else if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("mirror mode when SQLite opens it = %#o, want 0600", got)
		}
		opened++
		return sql.Open(driver, dsn)
	}
	closeOnCleanup(t, idx)
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if opened == 0 {
		t.Fatal("rebuild never opened the mirror")
	}
}
