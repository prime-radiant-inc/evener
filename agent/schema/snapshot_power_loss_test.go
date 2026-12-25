package schema

import (
	"errors"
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

// A file that cannot be read is never replaced: neither one that a power cut or
// a failing disk damaged, nor intact metadata that names another session or that
// a newer version wrote in a shape this one cannot decode. Only the first is
// reported as damaged.
func TestUnreadableSessionMetaIsNeverReplaced(t *testing.T) {
	for name, saved := range map[string]struct {
		content string
		damaged bool
	}{
		"empty":           {content: "", damaged: true},
		"cut short":       {content: `{"id":"` + powerLossSessionID + `","profile_id":"te`, damaged: true},
		"zeroed":          {content: strings.Repeat("\x00", 64), damaged: true},
		"another session": {content: `{"id":"02wMz5Txv2enqVTitaig6F"}`},
		"another shape":   {content: `{"id":"` + powerLossSessionID + `","turn_count":{"total":3}}`},
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			const dir = "/state"
			path := SessionMetaPath(dir, powerLossSessionID)
			if err := afero.WriteFile(fs, path, []byte(saved.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadSessionMetaWithFS(fs, dir, powerLossSessionID); err == nil || errors.Is(err, errSessionMetaDamaged) != saved.damaged {
				t.Fatalf("load error = %v, want a refusal that reports damage: %v", err, saved.damaged)
			}
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID}); err == nil {
				t.Fatal("save replaced metadata that cannot be read")
			}
			data, err := afero.ReadFile(fs, path)
			if err != nil || string(data) != saved.content {
				t.Fatalf("file = %q, %v; want it untouched", data, err)
			}
		})
	}
}
