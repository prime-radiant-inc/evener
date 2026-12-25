package transcriptindex

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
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

// storedStrings is every string x's records name, and which of them are call
// ids.
func storedStrings(t testing.TB, x *Index) (refs, calls []strRef) {
	t.Helper()
	read := func(ref strRef) []byte {
		data, err := x.strings.get(ref)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for slot := range x.turns.n {
		record, err := x.turnRecordAt(slot)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, record.ID, record.Model)
	}
	for slot := range x.items.n {
		data, err := x.items.read(slot, 1)
		if err != nil {
			t.Fatal(err)
		}
		record := decodeItem(data)
		contributors, err := decodeContributors(read(record.Middle))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range append(contributors, record.Opener, record.Completer) {
			refs = append(refs, c.Name)
		}
		context, err := decodeContextEntries(read(record.Context))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range context {
			refs = append(refs, c.TurnID)
		}
		refs = append(refs, record.Call, record.Middle, record.Context)
		calls = append(calls, record.Call)
	}
	for _, list := range []*[]strRef{&refs, &calls} {
		*list = slices.DeleteFunc(*list, func(ref strRef) bool { return ref.Len == 0 })
		slices.SortFunc(*list, func(a, b strRef) int { return cmp.Compare(a.Off, b.Off) })
		*list = slices.Compact(*list)
	}
	return refs, calls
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
				for _, file := range []string{itemsFile, turnsFile, updatesFile, outlinesFile} {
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
			// check has every read answer as before, when exact, or ask for the
			// rebuild that lets it.
			check := func(where string, damage func(build string), exact bool) {
				t.Helper()
				damaged := func() string {
					dir := filepath.Join(t.TempDir(), "sidecar")
					if err := os.CopyFS(dir, os.DirFS(built)); err != nil {
						t.Fatal(err)
					}
					damage(filepath.Join(dir, build))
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
						if exact && got != reference[name] {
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
					return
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
			files := readFiles()
			recordSizes := map[string]int{itemsFile: itemRecordSize, turnsFile: turnRecordSize, updatesFile: updateRecordSize, outlinesFile: 1}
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
						check(fmt.Sprintf("the bytes %d to %d of %s lost (%d before)", from, offset+sector, file, len(damage.before)), func(build string) {
							loseBytes(t, filepath.Join(build, file), damage.before, from, offset+sector)
						}, damage.blank)
					}
				}
			}
			refs, calls := storedStrings(t, x)
			for _, ref := range refs {
				for _, from := range []int{int(ref.Off), int(ref.Off) + int(ref.Len)/2} {
					check(fmt.Sprintf("the strings from byte %d on lost", from), func(build string) {
						loseBytes(t, filepath.Join(build, stringsFile), nil, from, int(x.strings.n))
					}, true)
				}
			}
			for _, size := range []uint64{0, x.strings.n - 1} {
				check(fmt.Sprintf("the strings cut at byte %d", size), func(build string) {
					if err := os.Truncate(filepath.Join(build, stringsFile), int64(size)); err != nil {
						t.Fatal(err)
					}
				}, true)
			}
			for _, ref := range calls {
				check(fmt.Sprintf("another call id at byte %d of the strings", ref.Off), func(build string) {
					name := filepath.Join(build, stringsFile)
					data, err := os.ReadFile(name)
					if err != nil {
						t.Fatal(err)
					}
					data[ref.Off] ^= 1
					if err := os.WriteFile(name, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}, true)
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

	t.Run("a strings file that lost its end", func(t *testing.T) {
		path, lines := writeHeaderOnly(t, everything())
		appendBytes(t, path, joinLines(lines[:len(lines)/2]))
		dir := t.TempDir()
		x := openIndex(t, path, dir)
		if err := os.Truncate(filepath.Join(dir, x.build, stringsFile), int64(x.strings.n/2)); err != nil {
			t.Fatal(err)
		}
		appendBytes(t, path, joinLines(lines[len(lines)/2:]))
		reopen(t, path, dir, x.build)
	})

	t.Run("texts of any turn and call", func(t *testing.T) {
		for _, fx := range fixtures() {
			if len(fx.lines) > 30 {
				continue // the fixtures joined, whose shapes are here one by one
			}
			header, lines := fx.encode(t)
			for cut := range lines {
				path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
				if err := os.WriteFile(path, slices.Concat(header, joinLines(lines[:cut])), 0o600); err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				x := openIndex(t, path, dir)
				catchUp(t, x)
				loseBytes(t, filepath.Join(dir, x.build, stringsFile), nil, 0, int(x.strings.n))
				appendBytes(t, path, joinLines(lines[cut:]))
				var positions []appwire.ThreadItemPosition
				for _, c := range referenceCandidates(t, path) {
					positions = append(positions, c.Position)
				}
				grown := openIndex(t, path, dir)
				if err := grown.ReadAt(int64(len(header)+len(joinLines(lines))), func(s *Snapshot) error {
					_, _, err := s.index.CandidatesAt(positions)
					return err
				}); err != nil {
					t.Fatalf("%s, grown by %d of %d lines: %v", fx.name, len(lines)-cut, len(lines), err)
				}
				assertAllCandidates(t, grown, path)
			}
		}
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

// namedCalls is a session whose results name their tools, so an extension never
// needs a full build.
func namedCalls(count int) fixture {
	fx := fixture{name: "named calls", header: everything().header}
	for i := range count {
		id := fmt.Sprintf("call_%d", i)
		fx.lines = append(fx.lines,
			entryLine(user("question")),
			entryLine(assistant(text("on it"), call(id, "shell", `{"command":"ls"}`))),
			entryLine(results(result(id, "shell", "done"))))
	}
	return fx
}

// The count of string bytes is optional both ways: a writer that does not know
// it leaves it out, and an index without it goes on without that one check.
func TestAnIndexWhoseStringsWereNotCountedGoesOn(t *testing.T) {
	const field = "string_bytes"
	path, lines := writeHeaderOnly(t, namedCalls(3))
	dir := t.TempDir()
	third := len(lines) / 3
	appendBytes(t, path, joinLines(lines[:third]))
	x := openIndex(t, path, dir)
	build, metaPath := x.build, filepath.Join(dir, x.build, metaFile)
	readMetaFields := func() map[string]json.RawMessage {
		data, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	if string(readMetaFields()[field]) != strconv.FormatUint(x.strings.n, 10) {
		t.Fatalf("counted string bytes = %s, want %d", readMetaFields()[field], x.strings.n)
	}

	// The other writer extends the index and publishes a meta of its own.
	appendBytes(t, path, joinLines(lines[third:2*third]))
	catchUp(t, x)
	fields := readMetaFields()
	delete(fields, field)
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	reader := openRefusing(t, path, dir)
	catchUp(t, reader)
	assertAllCandidates(t, reader, path)

	appendBytes(t, path, joinLines(lines[2*third:]))
	y := openIndex(t, path, dir)
	if y.build != build {
		t.Fatal("the index was rebuilt")
	}
	assertAllWindows(t, y, path)
	if string(readMetaFields()[field]) != strconv.FormatUint(y.strings.n, 10) {
		t.Fatalf("counted string bytes = %s, want %d", readMetaFields()[field], y.strings.n)
	}
}

// A strings file that ends a few bytes before its last record's strings do is
// noticed before the session goes on: the next strings would take the place of
// the lost ones, and an accepted answer would lose the mark that says so.
func TestAStringsFileAFewBytesShortKeepsTheAcceptedMark(t *testing.T) {
	fx := newFormatFixture(t, "communicate echoes")
	fx.lines = append(slices.Clone(fx.lines[:4]), fx.lines[len(fx.lines)-1])
	fx.lines[2].turn.Communicate.EndTurn = true
	fx.lines[3].turn.Message.Content[0].ToolResult.ToolState = json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
	path, lines := writeHeaderOnly(t, fx)
	appendBytes(t, path, joinLines(lines[:4]))
	sound := t.TempDir()
	x := openIndex(t, path, sound)
	appendBytes(t, path, lines[4])
	for short := range int64(16) {
		dir := filepath.Join(t.TempDir(), "sidecar")
		if err := os.CopyFS(dir, os.DirFS(sound)); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(filepath.Join(dir, x.build, stringsFile), int64(x.strings.n)-short); err != nil {
			t.Fatal(err)
		}
		y := openIndex(t, path, dir)
		if rebuilt := y.build != x.build; rebuilt != (short > 0) {
			t.Errorf("%d bytes short: rebuilt = %t", short, rebuilt)
		}
		window, err := y.Latest(20)
		if err != nil {
			t.Fatal(err)
		}
		accepted := slices.ContainsFunc(window.Candidates, func(c appitempaging.TranscriptItemCandidate) bool {
			obs := c.Item.Observation
			return c.Item.Type == "agentMessage" && obs != nil && obs.TerminalAccepted != nil && *obs.TerminalAccepted
		})
		if !accepted {
			t.Errorf("%d bytes short: the answer lost its accepted mark", short)
		}
	}
}

// Strings past the count are what an interrupted extension left. They are no
// damage: the next extension takes the index up where the count ends.
func TestStringsAnInterruptedExtensionLeftAreCutBack(t *testing.T) {
	path, lines := writeHeaderOnly(t, namedCalls(2))
	first := len(lines) / 2
	appendBytes(t, path, joinLines(lines[:first]))
	dir, soundDir := t.TempDir(), t.TempDir()
	x, sound := openIndex(t, path, dir), openIndex(t, path, soundDir)
	build, counted := x.build, x.strings.n
	appendBytes(t, path, joinLines(lines[first:]))
	catchUp(t, sound)

	simulateKill(t)
	if err := x.CatchUp(); err == nil {
		t.Fatal("the extension was not killed")
	}
	testKillAfterRecordWrites = nil
	size := func(dir, build string) int64 {
		info, err := os.Stat(filepath.Join(dir, build, stringsFile))
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	if size(dir, build) <= int64(counted) {
		t.Fatal("the killed extension left no strings")
	}

	y := openIndex(t, path, dir)
	if y.build != build {
		t.Fatal("the index was rebuilt")
	}
	if got, want := size(dir, build), size(soundDir, sound.build); got != want {
		t.Fatalf("the strings file holds %d bytes, want %d as without the interruption", got, want)
	}
	assertAllWindows(t, y, path)
}

// Wherever an extension is interrupted, the committed records it had rewritten
// in place still find the strings they name.
func TestAnInterruptedExtensionLeavesNoRecordWithoutItsStrings(t *testing.T) {
	for _, fx := range fixtures() {
		if len(fx.lines) > 30 {
			continue // the fixtures joined, whose shapes are here one by one
		}
		t.Run(fx.name, func(t *testing.T) {
			path, lines := writeHeaderOnly(t, fx)
			for _, line := range lines {
				dir := t.TempDir()
				x := openIndex(t, path, dir)
				_ = x.Close()
				appendBytes(t, path, line)
				simulateKill(t)
				if killed, err := Open(path, dir); err == nil {
					_ = killed.Close()
				}
				testKillAfterRecordWrites = nil
				y := openIndex(t, path, dir)
				assertAllCandidates(t, y, path)
			}
		})
	}
}

// A sound index is never taken for a damaged one, whatever the transcript holds
// and wherever its reader joined it: a rebuild would not change a thing, and
// every read would ask for the next.
func TestASoundIndexIsNeverTakenForADamagedOne(t *testing.T) {
	t.Parallel()
	header := everything().header
	shapes := append(fixtures(), communicateOnlyFixtures()...)
	shapes = append(shapes, namedResults(), namedCalls(3), preludeFixture(),
		inheritedCommunicateFixture("communicate"), quietYieldFixture(false), quietYieldFixture(true),
		fixture{name: "legacy, texts of any bytes", header: header, lines: []fixtureLine{
			entryLine(user("question")),
			entryLine(assistant(text("on it"), call("call\x00RAW", "sh\x00RAWell", `{"command":"ls"}`), call("callRAW\x00", "shRAW\x00ell", `{"command":"ls"}`))),
			entryLine(results(result("callRAW\x00", "", "done"))),
			entryLine(results(result("call\x00RAW", "", "done"))),
		}},
		fixture{name: "texts of any bytes", header: header, lines: []fixtureLine{
			entryLine(opens("turn\x00RAW", schema.TurnSpanExecution, withModel(user("question"), "gpt\x00RAW"))),
			entryLine(inTurn("turn\x00RAW", withModel(assistant(text("on it"), call("call\x00RAW", "sh\x00RAWell", `{"command":"ls"}`), call("told\x00RAW", "communicate", `{"content":"told"}`)), "gpt\x00RAW"))),
			entryLine(communicated("turn\x00RAW", "told\x00RAW", "told")),
			entryLine(inTurn("turn\x00RAW", results(result("call\x00RAW", "", "done"), result("told\x00RAW", "", "accepted")))),
		}},
	)
	for _, fx := range shapes {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			header, lines := fx.encode(t)
			for i := range lines {
				// A provider's bytes need not be valid UTF-8.
				lines[i] = bytes.ReplaceAll(lines[i], []byte("RAW"), []byte("\xff\xc3"))
			}
			path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
			if err := os.WriteFile(path, header, 0o600); err != nil {
				t.Fatal(err)
			}
			dir, length := t.TempDir(), len(header)
			step := 1 + len(lines)/30
			for from := 0; from < len(lines); from += step {
				more := joinLines(lines[from:min(from+step, len(lines))])
				appendBytes(t, path, more)
				catchUp(t, openIndex(t, path, dir))
				// The reference does not show an inherited message that still
				// waits for its result, so it is only asked after the last line.
				rebuilt := allCandidates(t, openIndex(t, path, t.TempDir()))
				var positions []appwire.ThreadItemPosition
				for _, c := range rebuilt {
					positions = append(positions, c.Position)
				}
				if len(positions) > 0 {
					for name, read := range indexReads(positions, int64(length)) {
						reader := openRefusing(t, path, dir)
						catchUp(t, reader)
						if _, err := read(reader); err != nil && !errors.Is(err, ErrDerivedTotalsUnavailable) {
							t.Errorf("%s after line %d: %v", name, from, err)
						}
					}
				}
				reader := openRefusing(t, path, dir)
				catchUp(t, reader)
				if got := allCandidates(t, reader); !reflect.DeepEqual(got, rebuilt) {
					t.Fatalf("after line %d the index holds\n%s\na rebuilt one\n%s", from, dump(got), dump(rebuilt))
				}
				length += len(more)
			}
			reader := openRefusing(t, path, dir)
			catchUp(t, reader)
			assertAllCandidates(t, reader, path)
		})
	}
}
