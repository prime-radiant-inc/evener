package schema

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/fuzz/fault"
)

const powerLossSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func TestSavedSessionMetaOutlivesAPowerCut(t *testing.T) {
	const dir = "/state"
	fs, err := fault.NewPowerLossFs(dir)
	if err != nil {
		t.Fatal(err)
	}
	saved := []string{}
	for _, name := range []string{"first", "second", "third"} {
		if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: name}); err != nil {
			t.Fatal(err)
		}
		saved = append(saved, name)
		namesKept, namesLost, err := fs.AfterPowerLoss()
		if err != nil {
			t.Fatal(err)
		}
		for cut, after := range map[string]afero.Fs{"names kept": namesKept, "names lost": namesLost} {
			meta, err := LoadSessionMetaWithFS(after, dir, powerLossSessionID)
			if err != nil {
				t.Fatalf("after the %s save, %s: %v", name, cut, err)
			}
			if !slices.Contains(saved, meta.Name) {
				t.Fatalf("after the %s save, %s: name = %q, want one of %q", name, cut, meta.Name, saved)
			}
			if cut == "names kept" && meta.Name != name {
				t.Fatalf("after the %s save, %s: name = %q", name, cut, meta.Name)
			}
		}
	}
}

// A file that cannot be read is never replaced: neither one that a power cut or
// a failing disk damaged, nor intact metadata that names another session or that
// a newer version wrote in a shape this one cannot decode.
func TestUnreadableSessionMetaIsNeverReplaced(t *testing.T) {
	for name, saved := range map[string]string{
		"empty":           "",
		"cut short":       `{"id":"` + powerLossSessionID + `","profile_id":"te`,
		"zeroed":          strings.Repeat("\x00", 64),
		"another session": `{"id":"02wMz5Txv2enqVTitaig6F"}`,
		"another shape":   `{"id":"` + powerLossSessionID + `","turn_count":{"total":3}}`,
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			const dir = "/state"
			path := SessionMetaPath(dir, powerLossSessionID)
			if err := afero.WriteFile(fs, path, []byte(saved), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadSessionMetaWithFS(fs, dir, powerLossSessionID); err == nil {
				t.Fatal("metadata that cannot be read loaded")
			}
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID}); err == nil {
				t.Fatal("save replaced metadata that cannot be read")
			}
			data, err := afero.ReadFile(fs, path)
			if err != nil || string(data) != saved {
				t.Fatalf("file = %q, %v; want it untouched", data, err)
			}
		})
	}
}

// failingDirSyncFs refuses to sync the directory failing.
type failingDirSyncFs struct {
	afero.Fs
	failing string
}

type failingSyncDir struct{ afero.File }

func (failingSyncDir) Sync() error { return syscall.EIO }

func (f *failingDirSyncFs) Open(name string) (afero.File, error) {
	file, err := f.Fs.Open(name)
	if err != nil || f.failing == "" || filepath.Clean(name) != f.failing {
		return file, err
	}
	return failingSyncDir{File: file}, nil
}

// A power cut takes a first save whose directory entry never reached the disk,
// so that save reports the refused sync. A later one leaves the save before it
// at worst, and stands.
func TestSessionMetaSaveReportsARefusedDirectorySyncOnlyTheFirstTime(t *testing.T) {
	const dir = "/state"
	for _, failing := range []string{SessionsDir(dir), dir} {
		t.Run(filepath.Base(failing), func(t *testing.T) {
			fs := &failingDirSyncFs{Fs: afero.NewMemMapFs(), failing: failing}
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: "first"}); !errors.Is(err, fsatomic.ErrPublished) || !errors.Is(err, syscall.EIO) {
				t.Fatalf("first save = %v, want the refused sync reported", err)
			}

			fs = &failingDirSyncFs{Fs: afero.NewMemMapFs()}
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: "first"}); err != nil {
				t.Fatal(err)
			}
			fs.failing = failing
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: "later"}); err != nil {
				t.Fatalf("later save = %v, want it to stand", err)
			}
			if meta, err := LoadSessionMetaWithFS(fs, dir, powerLossSessionID); err != nil || meta.Name != "later" {
				t.Fatalf("saved name = %q, %v; want the later one", meta.Name, err)
			}
		})
	}
}
