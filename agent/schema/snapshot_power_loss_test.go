package schema

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

const powerLossSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func TestSavedSessionMetaOutlivesAPowerCut(t *testing.T) {
	fs := fault.NewPowerLossFs()
	const dir = "/state"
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

// damagedSessionMetas are the contents a power cut or a failing disk leaves in
// a metadata file.
var damagedSessionMetas = map[string][]byte{
	"empty":     {},
	"cut short": []byte(`{"id":"` + powerLossSessionID + `","profile_id":"te`),
	"zeroed":    make([]byte, 64),
}

// keptDamagedMetas returns the contents of the files kept beside the session's
// metadata file.
func keptDamagedMetas(t *testing.T, fs afero.Fs, dir, id string) [][]byte {
	t.Helper()
	infos, err := afero.ReadDir(fs, SessionsDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	var kept [][]byte
	for _, info := range infos {
		if !strings.HasPrefix(info.Name(), id+SessionMetaDamagedSuffix) {
			continue
		}
		data, err := afero.ReadFile(fs, filepath.Join(SessionsDir(dir), info.Name()))
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, data)
	}
	return kept
}

func TestSavingOverDamagedSessionMetaKeepsTheDamagedFile(t *testing.T) {
	for name, damaged := range damagedSessionMetas {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			const dir = "/state"
			if err := afero.WriteFile(fs, SessionMetaPath(dir, powerLossSessionID), damaged, 0o644); err != nil {
				t.Fatal(err)
			}

			for _, saved := range []string{"first", "second"} {
				if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: saved}); err != nil {
					t.Fatalf("%s save over the damaged file: %v", saved, err)
				}
				meta, err := LoadSessionMetaWithFS(fs, dir, powerLossSessionID)
				if err != nil || meta.Name != saved {
					t.Fatalf("load after the %s save = %q, %v", saved, meta.Name, err)
				}
			}

			kept := keptDamagedMetas(t, fs, dir, powerLossSessionID)
			if len(kept) != 1 || !bytes.Equal(kept[0], damaged) {
				t.Fatalf("kept damaged files = %q, want one holding %q", kept, damaged)
			}
			listed, unreadable, err := listSessionMetasFSWithErrors(context.Background(), fs, dir)
			if err != nil || len(listed) != 1 || len(unreadable) != 0 {
				t.Fatalf("listed sessions = %+v, unreadable %+v, %v; want the saved one alone", listed, unreadable, err)
			}
		})
	}
}

func TestEveryDamagedSessionMetaIsKept(t *testing.T) {
	fs := afero.NewMemMapFs()
	const dir = "/state"
	for _, damaged := range []string{"{", "", "{"} {
		if err := afero.WriteFile(fs, SessionMetaPath(dir, powerLossSessionID), []byte(damaged), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID}); err != nil {
			t.Fatal(err)
		}
	}
	var kept []string
	for _, data := range keptDamagedMetas(t, fs, dir, powerLossSessionID) {
		kept = append(kept, string(data))
	}
	slices.Sort(kept)
	if !slices.Equal(kept, []string{"", "{"}) {
		t.Fatalf("kept damaged contents = %q, want each distinct content once", kept)
	}
}

// Metadata that decodes but names another session, or that a newer version
// wrote in a shape this one cannot decode, is intact: it is not this build's to
// replace.
func TestIntactSessionMetaIsNeverReplaced(t *testing.T) {
	for name, content := range map[string]string{
		"another session": `{"id":"02wMz5Txv2enqVTitaig6F"}`,
		"another shape":   `{"id":"` + powerLossSessionID + `","turn_count":{"total":3}}`,
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			const dir = "/state"
			path := SessionMetaPath(dir, powerLossSessionID)
			if err := afero.WriteFile(fs, path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadSessionMetaWithFS(fs, dir, powerLossSessionID); err == nil || errors.Is(err, ErrSessionMetaDamaged) {
				t.Fatalf("load error = %v, want a refusal that is not damage", err)
			}
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID}); err == nil {
				t.Fatal("save replaced intact metadata")
			}
			data, err := afero.ReadFile(fs, path)
			if err != nil || string(data) != content {
				t.Fatalf("file = %q, %v; want it untouched", data, err)
			}
		})
	}
}
