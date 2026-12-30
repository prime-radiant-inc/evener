package hubcore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

// modelessFs is a mounted filesystem that stores files but rejects mode changes.
type modelessFs struct{ afero.Fs }

func (modelessFs) Chmod(string, os.FileMode) error { return errors.New("chmod not supported") }

func TestPrepareSQLiteIndexAcceptsAFilesystemWithoutModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	if err := prepareSQLiteIndexFS(modelessFs{afero.NewOsFs()}, path); err != nil {
		t.Fatalf("prepareSQLiteIndexFS: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
