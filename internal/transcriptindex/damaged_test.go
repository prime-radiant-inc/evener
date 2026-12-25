package transcriptindex

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
)

// indexReads are the reads a handle answers, by what they return.
func indexReads(positions []appwire.ThreadItemPosition) map[string]func(*Index) error {
	return map[string]func(*Index) error{
		"latest items": func(x *Index) error { _, err := x.Latest(40); return err },
		"outline":      func(x *Index) error { _, err := x.Outline(40, 1<<20); return err },
		"older outline": func(x *Index) error {
			_, err := x.OutlineBefore(positions[len(positions)-1], 40, 1<<20)
			return err
		},
		"outline changes": func(x *Index) error { _, _, err := x.OutlineSince(0, 40, 1<<20); return err },
		"changes":         func(x *Index) error { _, err := x.ChangedSince(0); return err },
		"bodies":          func(x *Index) error { _, _, err := x.CandidatesAt(positions); return err },
		"turns": func(x *Index) error {
			_, err := x.ResolveTurnWindow(appwire.ThreadTurnWindow{Latest: 100})
			return err
		},
		"totals": func(x *Index) error {
			_, _, err := x.DerivedTotals(0)
			if errors.Is(err, ErrDerivedTotalsUnavailable) {
				return nil // the caller derives them from the transcript
			}
			return err
		},
	}
}

// spoil overwrites bytes of a file in place, as a bad disk block would.
func spoil(t testing.TB, path string, offset, count int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := offset; i < min(offset+count, len(data)); i++ {
		data[i] = byte(i*37 + 11)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A damaged sidecar is derived data: whichever read meets the damage asks for
// the rebuild that ends it, and the transcript stays as it was.
func TestADamagedIndexIsRebuiltFromTheTranscript(t *testing.T) {
	t.Parallel()
	for _, fx := range fixtures() {
		if len(fx.lines) > 30 {
			continue // the fixtures joined, whose shapes are here one by one
		}
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			path := writeFixture(t, fx)
			whole, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			built := t.TempDir()
			x := openIndex(t, path, built)
			catchUp(t, x)
			var positions []appwire.ThreadItemPosition
			for _, c := range referenceCandidates(t, path) {
				positions = append(positions, c.Position)
			}
			build, reads := x.build, indexReads(positions)
			for _, file := range []string{itemsFile, turnsFile} {
				data, err := os.ReadFile(filepath.Join(built, build, file))
				if err != nil {
					t.Fatal(err)
				}
				// Out of step with the records, so that every field is hit.
				for offset := 0; offset < len(data); offset += 98 {
					for name, read := range reads {
						dir := filepath.Join(t.TempDir(), "sidecar")
						if err := os.CopyFS(dir, os.DirFS(built)); err != nil {
							t.Fatal(err)
						}
						spoil(t, filepath.Join(dir, build, file), offset, 42)
						reader := openRefusing(t, path, dir)
						err := reader.CatchUp()
						if err == nil {
							err = read(reader)
						}
						if err == nil {
							continue // this read does not meet the damage
						}
						if !errors.Is(err, ErrRebuildRequired) {
							t.Errorf("%s with %s damaged at %d: %v", name, file, offset, err)
							continue
						}
						repairIndex(t, path, dir)
						if err := reader.CatchUp(); err != nil {
							t.Fatalf("%s with %s damaged at %d, after the repair: %v", name, file, offset, err)
						}
						assertAllCandidates(t, reader, path)
						_ = reader.Close()
					}
				}
			}
			// A handle that may rebuild answers the read itself.
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, offset := range []int{0, 42} {
				for name, read := range reads {
					dir := filepath.Join(t.TempDir(), "sidecar")
					if err := os.CopyFS(dir, os.DirFS(built)); err != nil {
						t.Fatal(err)
					}
					spoil(t, filepath.Join(dir, build, itemsFile), offset, 42)
					owner := openIndex(t, path, dir)
					if err := owner.ReadAt(info.Size(), func(s *Snapshot) error { return read(s.index) }); err != nil {
						t.Errorf("%s with items damaged at %d through a handle that may rebuild: %v", name, offset, err)
					}
					_ = owner.Close()
				}
			}
			if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, whole) {
				t.Fatalf("the transcript changed (%v)", err)
			}
		})
	}
}
