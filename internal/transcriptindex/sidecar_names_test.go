package transcriptindex

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// sidecarNameFixture builds one committed sidecar beside a one-entry
// transcript and returns the transcript, sidecar dir and open handle.
func sidecarNameFixture(t *testing.T) (string, string, *Index) {
	t.Helper()
	path := writeFixture(t, fixture{
		name:   "sidecar names",
		header: everything().header,
		lines:  []fixtureLine{entryLine(user("hello"))},
	})
	dir := t.TempDir()
	return path, dir, openIndex(t, path, dir)
}

func appendSidecarNameEntry(t *testing.T, path string) {
	t.Helper()
	appendBytes(t, path, encodeEntry(t, 2, user("again")))
}

// TestLoadRejectsUncleanBuildName: load is the last gate before a build name
// from CURRENT is joined into sidecar paths. A name that is not one clean
// component must leave the handle's current build untouched.
func TestLoadRejectsUncleanBuildName(t *testing.T) {
	_, _, x := sidecarNameFixture(t)
	before := x.build
	if err := x.load("../elsewhere"); !errors.Is(err, errCorrupt) {
		t.Fatalf("load with a traversing build name: err = %v, want errCorrupt", err)
	}
	if x.build != before {
		t.Fatalf("load with a rejected name changed the open build to %q, want %q", x.build, before)
	}
}

// TestRefreshRejectsUncleanCurrentName: CURRENT is a persisted name, so it
// must be a single clean path component before refresh uses it to open the
// build's files.
func TestRefreshRejectsUncleanCurrentName(t *testing.T) {
	_, dir, x := sidecarNameFixture(t)
	for _, name := range []string{"", ".", "..", "../escape", "nested/escape", "/absolute"} {
		if err := os.WriteFile(filepath.Join(dir, currentFileName), []byte(name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := x.refresh(); !errors.Is(err, errCorrupt) {
			t.Errorf("refresh with CURRENT %q: err = %v, want errCorrupt", name, err)
		}
	}
}

// TestUpdatesFileNameMustBeOneComponent: a meta.json naming an update log
// outside the build must not be opened, so an ordinary catch-up cannot
// truncate or rewrite a file the sidecar does not own.
func TestUpdatesFileNameMustBeOneComponent(t *testing.T) {
	path, dir, x := sidecarNameFixture(t)
	victim := filepath.Join(t.TempDir(), "victim.bin")
	sentinel := bytes.Repeat([]byte{0x5a}, 8*updateRecordSize)
	if err := os.WriteFile(victim, sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(filepath.Join(dir, x.build), victim)
	if err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "updates_file", strconv.Quote(rel))
	rewriteMetaField(t, dir, "updates", "0")

	if err := x.refresh(); !errors.Is(err, errCorrupt) {
		t.Fatalf("refresh with a traversing updates file: err = %v, want errCorrupt", err)
	}
	appendSidecarNameEntry(t, path)
	catchUp(t, x)

	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("catch-up modified a file outside the sidecar: %d bytes, want the untouched %d-byte sentinel", len(got), len(sentinel))
	}
	if _, err := x.Latest(10); err != nil {
		t.Fatalf("read after the rejected updates name: %v", err)
	}
}

// TestTurnSlotsFileNameMustBeOneComponent: a meta.json naming a turn-slot
// table outside the build must not be opened, so an extension cannot write
// buckets into a file the sidecar does not own.
func TestTurnSlotsFileNameMustBeOneComponent(t *testing.T) {
	path, dir, x := sidecarNameFixture(t)
	victim := filepath.Join(t.TempDir(), "victim.bin")
	sentinel := make([]byte, 4*1024)
	if err := os.WriteFile(victim, sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(filepath.Join(dir, x.build), victim)
	if err != nil {
		t.Fatal(err)
	}
	rewriteMetaField(t, dir, "turn_slots_file", strconv.Quote(rel))
	rewriteMetaField(t, dir, "turn_slots_capacity", "1024")

	if err := x.refresh(); !errors.Is(err, errCorrupt) {
		t.Fatalf("refresh with a traversing turn-slot file: err = %v, want errCorrupt", err)
	}
	appendSidecarNameEntry(t, path)
	catchUp(t, x)

	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("catch-up modified a file outside the sidecar: %d bytes differ from the untouched sentinel", len(got))
	}
	if _, err := x.Latest(10); err != nil {
		t.Fatalf("read after the rejected turn-slot name: %v", err)
	}
}

// TestCurrentNameRedirectingBuildIsRejectedAndRebuilt: a CURRENT pointing at
// another build directory must neither open that build's files nor survive;
// a rebuild replaces the sidecar's own build and pointer.
func TestCurrentNameRedirectingBuildIsRejectedAndRebuilt(t *testing.T) {
	path, dir, x := sidecarNameFixture(t)

	otherDir := t.TempDir()
	other := openIndex(t, path, otherDir)
	otherBuild := filepath.Join(otherDir, other.build)
	before := readBuildFiles(t, otherBuild)
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}

	rel, err := filepath.Rel(dir, otherBuild)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, currentFileName), []byte(rel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	appendSidecarNameEntry(t, path)
	if _, err := x.Latest(10); err != nil {
		t.Fatalf("read with a redirected CURRENT: %v", err)
	}
	catchUp(t, x)

	live, err := liveBuildName(dir)
	if err != nil {
		t.Fatal(err)
	}
	if live == rel || !validSidecarNameForTest(live) {
		t.Fatalf("CURRENT after the rejected redirect = %q, want a rebuilt single-component name", live)
	}
	after := readBuildFiles(t, otherBuild)
	if len(after) != len(before) {
		t.Fatalf("redirected build file count = %d, want %d", len(after), len(before))
	}
	for name, want := range before {
		if got := after[name]; !bytes.Equal(got, want) {
			t.Fatalf("redirected build file %s changed during the rejected read", name)
		}
	}
}

// TestRefusalDoesNotReadMetadataOutsideTheSidecar: refuseRebuild keeps the
// raw CURRENT token so repair can replace it, but it must not read metadata
// through a name the shared validator rejects.
func TestRefusalDoesNotReadMetadataOutsideTheSidecar(t *testing.T) {
	path, dir, _ := sidecarNameFixture(t)
	sibling := t.TempDir()
	if err := os.WriteFile(filepath.Join(sibling, metaFile), []byte(`{"entries":41}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := filepath.Rel(dir, sibling)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, currentFileName), []byte(raw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	refusing := openRefusing(t, path, dir)
	err = refusing.CatchUp()
	var refusal *RebuildRequiredError
	if !errors.As(err, &refusal) {
		t.Fatalf("refusing catch-up: err = %v, want *RebuildRequiredError", err)
	}
	if refusal.Build != raw {
		t.Fatalf("refusal build = %q, want the raw CURRENT token %q", refusal.Build, raw)
	}
	if refusal.LastEntry != 0 {
		t.Fatalf("refusal last entry = %d, want 0: metadata outside the sidecar was read", refusal.LastEntry)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	repair, err := OpenWithoutCatchUp(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repair.Close() //nolint:errcheck // test handle hygiene
	if err := repair.RebuildIfStillRefused(info.Size(), refusal.Build); err != nil {
		t.Fatalf("repair after the refusal: %v", err)
	}
	live, err := liveBuildName(dir)
	if err != nil {
		t.Fatal(err)
	}
	if live == raw || !validSidecarNameForTest(live) {
		t.Fatalf("CURRENT after repair = %q, want a rebuilt single-component name", live)
	}
}

// TestSidecarNameRejectsSeparatorsAndNUL: updates-file names with a path
// separator or an embedded NUL are corruption, so an ordinary catch-up
// rebuilds the sidecar instead of failing on an ordinary open error. Empty
// metadata names keep their defaults.
func TestSidecarNameRejectsSeparatorsAndNUL(t *testing.T) {
	for _, name := range []string{"/", "bad\x00name", "sub/dir", ".."} {
		t.Run(strconv.Quote(name), func(t *testing.T) {
			_, dir, x := sidecarNameFixture(t)
			rawName, err := json.Marshal(name)
			if err != nil {
				t.Fatal(err)
			}
			rewriteMetaField(t, dir, "updates_file", string(rawName))
			if err := x.refresh(); !errors.Is(err, errCorrupt) {
				t.Fatalf("refresh with updates_file %q: err = %v, want errCorrupt", name, err)
			}
			catchUp(t, x)
			if _, err := x.Latest(10); err != nil {
				t.Fatalf("read after the rebuilt sidecar: %v", err)
			}
		})
	}
	t.Run("empty defaults", func(t *testing.T) {
		_, dir, x := sidecarNameFixture(t)
		rewriteMetaField(t, dir, "updates_file", `""`)
		rewriteMetaField(t, dir, "turn_slots_file", `""`)
		if err := x.refresh(); err != nil {
			t.Fatalf("refresh with empty updates_file and turn_slots_file: %v", err)
		}
		if _, err := x.Latest(10); err != nil {
			t.Fatalf("read with default sidecar names: %v", err)
		}
	})
}

func readBuildFiles(t *testing.T, build string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(build)
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(build, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = data
	}
	return files
}

func validSidecarNameForTest(name string) bool {
	return name != "" && name != "." && name != ".." &&
		filepath.Base(name) == name && filepath.VolumeName(name) == ""
}
