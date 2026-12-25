package transcriptindex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

// indexReads are the reads a handle answers, by what they return.
func indexReads(positions []appwire.ThreadItemPosition, half int64) map[string]func(*Index) (any, error) {
	return map[string]func(*Index) (any, error){
		"latest items": func(x *Index) (any, error) { return x.Latest(40) },
		"outline":      func(x *Index) (any, error) { return x.Outline(40, 1<<20) },
		"older outline": func(x *Index) (any, error) {
			return x.OutlineBefore(positions[len(positions)-1], 40, 1<<20)
		},
		"outline changes": func(x *Index) (any, error) {
			window, turns, err := x.OutlineSince(0, 40, 1<<20)
			return []any{window, turns}, err
		},
		"changes":       func(x *Index) (any, error) { return x.ChangedSince(0) },
		"later changes": func(x *Index) (any, error) { return x.ChangedSince(half) },
		"bodies": func(x *Index) (any, error) {
			found, missing, err := x.CandidatesAt(positions)
			return []any{found, missing}, err
		},
		"turns": func(x *Index) (any, error) {
			return x.ResolveTurnWindow(appwire.ThreadTurnWindow{Latest: 100})
		},
		"totals": func(x *Index) (any, error) {
			usage, failed, err := x.DerivedTotals(0)
			return []any{usage, failed}, err
		},
	}
}

// sector is the smallest piece of a file that a disk writes whole.
const sector = 512

// loseBytes leaves the file at path as a power cut can leave it, for the index
// syncs none of its writes: the bytes hold what stood there before, zeros where
// nothing did.
func loseBytes(t testing.TB, path string, before []byte, from, to int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := from; i < min(to, len(data)); i++ {
		data[i] = 0
		if i < len(before) {
			data[i] = before[i]
		}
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
			header, lines := fx.encode(t)
			path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
			half := slices.Concat(header, joinLines(lines[:len(lines)/2]))
			if err := os.WriteFile(path, half, 0o600); err != nil {
				t.Fatal(err)
			}
			built := t.TempDir()
			x := openIndex(t, path, built)
			catchUp(t, x)
			readFiles := func() map[string][]byte {
				files := map[string][]byte{}
				for _, file := range []string{itemsFile, turnsFile, updatesFile} {
					data, err := os.ReadFile(filepath.Join(built, x.build, file))
					if err != nil {
						t.Fatal(err)
					}
					files[file] = data
				}
				return files
			}
			earlier := readFiles()
			appendBytes(t, path, joinLines(lines[len(lines)/2:]))
			catchUp(t, x)
			whole, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var positions []appwire.ThreadItemPosition
			for _, c := range referenceCandidates(t, path) {
				positions = append(positions, c.Position)
			}
			build, reads := x.build, indexReads(positions, int64(len(half)))
			answer := func(reader *Index, name string) (string, error) {
				value, err := reads[name](reader)
				if err != nil {
					return "", err
				}
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				// A rebuild names the index anew.
				return strings.ReplaceAll(string(data), reader.meta.Incarnation, "incarnation"), nil
			}
			reference := map[string]string{}
			for name := range reads {
				if reference[name], err = answer(x, name); err != nil && !errors.Is(err, ErrDerivedTotalsUnavailable) {
					t.Fatal(err)
				}
			}
			files := readFiles()
			recordSizes := map[string]int{itemsFile: itemRecordSize, turnsFile: turnRecordSize, updatesFile: updateRecordSize}
			for _, file := range slices.Sorted(maps.Keys(files)) {
				data := files[file]
				for _, damage := range []struct {
					before []byte
					// blank starts the loss where a record starts. A record
					// that kept its start, or an earlier version of itself, can
					// read as a sound one.
					blank bool
				}{{nil, true}, {nil, false}, {earlier[file], false}} {
					for offset := 0; offset < len(data); offset += sector {
						from := offset
						if damage.blank {
							from -= offset % recordSizes[file]
						}
						where := fmt.Sprintf("the bytes %d to %d of %s lost (%d before)", from, offset+sector, file, len(damage.before))
						damaged := func() string {
							dir := filepath.Join(t.TempDir(), "sidecar")
							if err := os.CopyFS(dir, os.DirFS(built)); err != nil {
								t.Fatal(err)
							}
							loseBytes(t, filepath.Join(dir, build, file), damage.before, from, offset+sector)
							return dir
						}
						dir := damaged()
						var refused *Index
						var refusedRead string
						for _, name := range slices.Sorted(maps.Keys(reads)) {
							reader := openRefusing(t, path, dir)
							var got string
							err := reader.CatchUp()
							if err == nil {
								got, err = answer(reader, name)
							}
							if err == nil {
								if damage.blank && got != reference[name] {
									t.Errorf("%s with %s answers\n%s\nwant\n%s", name, where, got, reference[name])
								}
								continue
							}
							if errors.Is(err, ErrDerivedTotalsUnavailable) {
								continue // the caller derives them from the transcript
							}
							if !errors.Is(err, ErrRebuildRequired) {
								t.Errorf("%s with %s: %v", name, where, err)
							}
							refused, refusedRead = reader, name
						}
						if refused == nil {
							continue
						}
						// The full build a refused read asks for.
						repair, err := OpenWithoutCatchUp(path, dir)
						if err != nil {
							t.Fatal(err)
						}
						if err := repair.RebuildAtLeast(int64(len(whole))); err != nil {
							t.Fatal(err)
						}
						_ = repair.Close()
						if err := refused.CatchUp(); err != nil {
							t.Fatalf("after the repair of %s: %v", where, err)
						}
						assertAllCandidates(t, refused, path)
						// A handle that may rebuild answers the read itself.
						owner := openIndex(t, path, damaged())
						var got string
						if err := owner.ReadAt(int64(len(whole)), func(s *Snapshot) (err error) {
							got, err = answer(s.index, refusedRead)
							return err
						}); err != nil || got != reference[refusedRead] {
							t.Errorf("a handle that may rebuild, asked for %s with %s: %s, %v", refusedRead, where, got, err)
						}
					}
				}
			}
			if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, whole) {
				t.Fatalf("the transcript changed (%v)", err)
			}
		})
	}
}

// A live session's index is opened again for every read, so a handle that
// meets damage while it covers new entries has to end it itself: a mark for the
// next catch-up would be closed with the handle.
func TestOpeningADamagedIndexThatHasToGrowRebuildsIt(t *testing.T) {
	blank := func(t *testing.T, path string, slot uint64, size int64) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		clear(data[int64(slot)*size : (int64(slot)+1)*size])
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func(t *testing.T, path, dir, build string) {
		t.Helper()
		x := openIndex(t, path, dir)
		if x.build == build {
			t.Error("the damaged build is still the live one")
		}
		assertAllWindows(t, x, path)
	}

	t.Run("item records counted after an interrupted extension", func(t *testing.T) {
		fx := everything()
		path, lines := writeHeaderOnly(t, fx)
		_, second := firstInPlaceUpdatePair(t, fx)
		appendBytes(t, path, joinLines(lines[:second]))
		dir := t.TempDir()
		x := openIndex(t, path, dir)
		if x.meta.Items == 0 {
			t.Fatal("no committed item to damage")
		}
		build := x.build
		appendBytes(t, path, lines[second])
		simulateKill(t)
		if err := x.CatchUp(); err == nil || x.build != build {
			t.Fatalf("the extension of build %q was not killed: %v", build, err)
		}
		testKillAfterRecordWrites = nil
		appendBytes(t, path, joinLines(lines[second+1:]))
		blank(t, filepath.Join(dir, build, itemsFile), 0, itemRecordSize)
		reopen(t, path, dir, build)
	})

	t.Run("update records kept by a cut of the log", func(t *testing.T) {
		previous := updateLogRecords
		updateLogRecords = 4
		t.Cleanup(func() { updateLogRecords = previous })
		path, lines := writeHeaderOnly(t, everything())
		x := openIndex(t, path, t.TempDir())
		for _, line := range lines {
			sound, damaged := filepath.Join(t.TempDir(), "sidecar"), filepath.Join(t.TempDir(), "sidecar")
			for _, dir := range []string{sound, damaged} {
				if err := os.CopyFS(dir, os.DirFS(x.dir)); err != nil {
					t.Fatal(err)
				}
			}
			build, log, updates := x.build, x.updatesName, x.meta.Updates
			appendBytes(t, path, line)
			catchUp(t, x)
			// A handle that opens the sound copy has to cut the log as well:
			// an entry that needs a full build reads no record back.
			if y := openIndex(t, path, sound); y.build != build || y.updatesName == log {
				continue
			}
			blank(t, filepath.Join(damaged, build, log), updates-1, updateRecordSize)
			reopen(t, path, damaged, build)
			return
		}
		t.Fatal("no entry made the index cut its update log")
	})
}
