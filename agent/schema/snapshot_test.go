package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/identifier"
)

// unsafeSessionIDs are the shapes the persistence boundary must refuse. Each
// either escapes <dir>/sessions when joined into a path, collides with another
// session's file, or folds onto another ID under the path- and case-
// canonicalization the write lock keys on.
var unsafeSessionIDs = map[string]string{
	"empty":                  "",
	"dot":                    ".",
	"traversal":              "..",
	"traversal prefix":       "../escaped",
	"traversal segment":      "sessions/../../escaped",
	"forward separator":      "nested/id",
	"backward separator":     "nested\\id",
	"leading separator":      "/absolute",
	"dot in name":            "01TEST.0001",
	"space":                  "01TEST 0001",
	"tab":                    "01TEST\t0001",
	"newline":                "01TEST\n0001",
	"nul":                    "01TEST\x000001",
	"colon":                  "local:01TEST0001",
	"non-ascii sigma":        "01TESTσ0001",
	"non-ascii final sigma":  "01TESTς0001",
	"non-ascii accented":     "01TESTé0001",
	"non-ascii fullwidth":    "01ＴＥＳＴ0001",
	"unicode line separator": "01TEST 0001",
	"glob star":              "01TEST*",
	"tilde path":             "~/01TEST0001",
	"percent encoded slash":  "01TEST%2F0001",
	"windows device con":     "CON",
	"windows device lower":   "nul",
	"windows device mixed":   "Aux",
	"windows device prn":     "PRN",
	"windows device com1":    "COM1",
	"windows device lpt9":    "lpt9",
	"over length":            "0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789",
}

// safeSessionIDs must keep working: real minted IDs plus the terse fixture IDs
// the existing suites persist. Rejecting these would be a behavior break, not a
// hardening.
var safeSessionIDs = []string{
	"02wMz5TxvEMoJEDTDGOTil",
	"01TEST0001",
	"01SESSIONXXXXXXXXXXXXXXXXXX",
	"WORKER",
	"missing",
	"session",
	"child",
	"parent",
	"sess_ended",
	"sess1",
	"th_1",
	"x",
	"-01TEST0001",
	"01TEST0001-",
	"a_b-C9",
	// The longest ID the rule accepts, so an off-by-one in the limit fails here.
	"01234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567",
	// Near-misses for the reserved device names, which are ordinary filenames.
	"COM0",
	"CONSOLE",
	"NULL",
	"COM10",
	"LPT",
}

func TestSessionMetaPersistenceRejectsUnsafeSessionIDs(t *testing.T) {
	t.Parallel()
	operations := []struct {
		name string
		run  func(afero.Fs, string) error
	}{
		{
			name: "save",
			run: func(fs afero.Fs, id string) error {
				return SaveSessionMetaWithFS(fs, "/state", SessionMeta{ID: id})
			},
		},
		{
			name: "append observed by",
			run: func(fs afero.Fs, id string) error {
				return appendSessionObservedByWithFS(fs, "/state", id, "02wMz5TxvCu3kdckfnw0Gh")
			},
		},
		{
			name: "load",
			run: func(fs afero.Fs, id string) error {
				_, err := LoadSessionMetaWithFS(fs, "/state", id)
				return err
			},
		},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			t.Parallel()
			for name, id := range unsafeSessionIDs {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					fs := afero.NewMemMapFs()
					err := operation.run(fs, id)
					if !errors.Is(err, ErrInvalidSessionID) {
						t.Fatalf("%s(%q) error = %v, want ErrInvalidSessionID", operation.name, id, err)
					}
					assertNoFilesWritten(t, fs)
				})
			}
		})
	}
}

// TestSaveSessionMetaRefusesToEscapeSessionsDir states the hole this closes in
// its own terms: a traversal ID must not write outside <dir>/sessions.
func TestSaveSessionMetaRefusesToEscapeSessionsDir(t *testing.T) {
	t.Parallel()
	const victim = "/state/victim.meta.json"
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, victim, []byte(`{"id":"victim"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	err := SaveSessionMetaWithFS(fs, "/state", SessionMeta{ID: "../victim", Name: "clobbered"})
	if !errors.Is(err, ErrInvalidSessionID) {
		t.Fatalf("escaping save error = %v, want ErrInvalidSessionID", err)
	}
	data, readErr := afero.ReadFile(fs, victim)
	if readErr != nil {
		t.Fatalf("the file outside the sessions dir went missing: %v", readErr)
	}
	if string(data) != `{"id":"victim"}` {
		t.Fatalf("a session-meta write reached outside the sessions dir: %s", data)
	}
}

func TestSessionMetaPersistenceAcceptsSafeSessionIDs(t *testing.T) {
	t.Parallel()
	for _, id := range safeSessionIDs {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			fs := afero.NewMemMapFs()
			if err := SaveSessionMetaWithFS(fs, "/state", SessionMeta{ID: id, Name: "kept"}); err != nil {
				t.Fatalf("SaveSessionMetaWithFS(%q): %v", id, err)
			}
			got, err := LoadSessionMetaWithFS(fs, "/state", id)
			if err != nil {
				t.Fatalf("LoadSessionMetaWithFS(%q): %v", id, err)
			}
			if got.Name != "kept" {
				t.Fatalf("meta for %q = %+v", id, got)
			}
			if err := appendSessionObservedByWithFS(fs, "/state", id, "02wMz5TxvCu3kdckfnw0Gh"); err != nil {
				t.Fatalf("appendSessionObservedByWithFS(%q): %v", id, err)
			}
		})
	}
}

// TestLoadSessionMetaStillReportsMissingAsNotExist pins the error shape callers
// already branch on: a well-formed ID with no file on disk stays a not-exist
// error rather than becoming a validation error.
func TestLoadSessionMetaStillReportsMissingAsNotExist(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	_, err := LoadSessionMetaWithFS(fs, "/state", "02wMz5TxvEMoJEDTDGOTil")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing meta error = %v, want os.ErrNotExist", err)
	}
	if errors.Is(err, ErrInvalidSessionID) {
		t.Fatalf("a well-formed but absent ID reported as invalid: %v", err)
	}
}

func assertNoFilesWritten(t *testing.T, fs afero.Fs) {
	t.Helper()
	walkErr := afero.Walk(fs, "/", func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil //nolint:nilerr // an unwalkable entry cannot be a leaked write; keep scanning the rest
		}
		if !info.IsDir() {
			t.Errorf("rejected session ID still wrote %s", path)
		}
		if info.IsDir() && path != "/" {
			t.Errorf("rejected session ID still created directory %s", path)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk: %v", walkErr)
	}
}

// metaFaultFs fails one kind of filesystem call, leaving the rest to the
// wrapped filesystem.
type metaFaultFs struct {
	afero.Fs
	mkdirErr  error
	openErr   error
	createErr error
	writeErr  error
	renameErr error
}

func (fs metaFaultFs) MkdirAll(path string, perm os.FileMode) error {
	if fs.mkdirErr != nil {
		return fs.mkdirErr
	}
	return fs.Fs.MkdirAll(path, perm)
}

func (fs metaFaultFs) Open(name string) (afero.File, error) {
	if fs.openErr != nil {
		return nil, fs.openErr
	}
	return fs.Fs.Open(name)
}

func (fs metaFaultFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if fs.createErr != nil {
		return nil, fs.createErr
	}
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil || fs.writeErr == nil {
		return file, err
	}
	return metaFaultFile{File: file, writeErr: fs.writeErr}, nil
}

func (fs metaFaultFs) Rename(oldname, newname string) error {
	if fs.renameErr != nil {
		return fs.renameErr
	}
	return fs.Fs.Rename(oldname, newname)
}

type metaFaultFile struct {
	afero.File
	writeErr error
}

func (f metaFaultFile) Write([]byte) (int, error) { return 0, f.writeErr }

// sessionsDirNames lists what is in the sessions directory, so a test can see
// that a failed save left neither a partial file nor a temporary one.
func sessionsDirNames(t *testing.T, fs afero.Fs, dir string) []string {
	t.Helper()
	entries, err := afero.ReadDir(fs, SessionsDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A failed save reports the filesystem's error and leaves the saved file whole
// with no temporary file beside it.
func TestSessionMetaSaveFailureKeepsTheSavedFileAndLeavesNoTemporaryFile(t *testing.T) {
	const dir = "/state"
	for name, tc := range map[string]struct {
		fault func(afero.Fs, error) afero.Fs
	}{
		"create temporary file": {fault: func(fs afero.Fs, err error) afero.Fs { return metaFaultFs{Fs: fs, createErr: err} }},
		"write temporary file":  {fault: func(fs afero.Fs, err error) afero.Fs { return metaFaultFs{Fs: fs, writeErr: err} }},
		"rename over the file":  {fault: func(fs afero.Fs, err error) afero.Fs { return metaFaultFs{Fs: fs, renameErr: err} }},
	} {
		t.Run(name, func(t *testing.T) {
			sentinel := errors.New("injected fault")
			base := afero.NewMemMapFs()
			if err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID, Name: "saved"}); err != nil {
				t.Fatal(err)
			}
			namesBefore := sessionsDirNames(t, base, dir)

			err := SaveSessionMetaWithFS(tc.fault(base, sentinel), dir, SessionMeta{ID: powerLossSessionID, Name: "replacement"})
			if !errors.Is(err, sentinel) {
				t.Fatalf("save = %v, want the injected fault", err)
			}
			if names := sessionsDirNames(t, base, dir); !slices.Equal(names, namesBefore) {
				t.Fatalf("sessions directory = %q after the failed save, want %q", names, namesBefore)
			}
			meta, err := LoadSessionMetaWithFS(base, dir, powerLossSessionID)
			if err != nil || meta.Name != "saved" {
				t.Fatalf("saved meta = %q, %v; want the earlier save untouched", meta.Name, err)
			}
		})
	}
}

// A first save that fails leaves no metadata file and no temporary file.
func TestSessionMetaFirstSaveFailureLeavesNoFile(t *testing.T) {
	const dir = "/state"
	sentinel := errors.New("injected fault")
	base := afero.NewMemMapFs()
	err := SaveSessionMetaWithFS(metaFaultFs{Fs: base, renameErr: sentinel}, dir, SessionMeta{ID: powerLossSessionID})
	if !errors.Is(err, sentinel) {
		t.Fatalf("save = %v, want the injected fault", err)
	}
	if names := sessionsDirNames(t, base, dir); len(names) != 0 {
		t.Fatalf("sessions directory = %q, want it empty", names)
	}
}

func TestSessionMetaSaveReportsADirectoryItCannotCreate(t *testing.T) {
	sentinel := errors.New("injected fault")
	base := afero.NewMemMapFs()
	err := SaveSessionMetaWithFS(metaFaultFs{Fs: base, mkdirErr: sentinel}, "/state", SessionMeta{ID: powerLossSessionID})
	if !errors.Is(err, sentinel) {
		t.Fatalf("save = %v, want the injected fault", err)
	}
	if exists, err := afero.Exists(base, SessionsDir("/state")); err != nil || exists {
		t.Fatalf("sessions directory exists = %v, %v; want it never created", exists, err)
	}
}

func TestSessionMetaSaveReportsAnEncodingFailureAndKeepsTheSavedFile(t *testing.T) {
	const dir = "/state"
	base := afero.NewMemMapFs()
	if err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID, Name: "saved"}); err != nil {
		t.Fatal(err)
	}
	namesBefore := sessionsDirNames(t, base, dir)

	sentinel := errors.New("injected fault")
	original := marshalSessionMeta
	marshalSessionMeta = func(any) ([]byte, error) { return nil, sentinel }
	t.Cleanup(func() { marshalSessionMeta = original })

	err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID, Name: "replacement"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("save = %v, want the injected fault", err)
	}
	if names := sessionsDirNames(t, base, dir); !slices.Equal(names, namesBefore) {
		t.Fatalf("sessions directory = %q after the failed save, want %q", names, namesBefore)
	}
	meta, err := LoadSessionMetaWithFS(base, dir, powerLossSessionID)
	if err != nil || meta.Name != "saved" {
		t.Fatalf("saved meta = %q, %v; want the earlier save untouched", meta.Name, err)
	}
}

// A sessions directory that cannot be read is an error, never an empty listing.
func TestListSessionMetasReportsASessionsDirectoryItCannotRead(t *testing.T) {
	const dir = "/state"
	base := afero.NewMemMapFs()
	if err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID}); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("injected fault")
	metas, failures, err := listSessionMetasFSWithErrors(context.Background(), metaFaultFs{Fs: base, openErr: sentinel}, dir)
	if !errors.Is(err, sentinel) {
		t.Fatalf("listing = %v, want the injected fault", err)
	}
	if len(metas) != 0 || len(failures) != 0 {
		t.Fatalf("listing returned metas=%+v failures=%+v with its error", metas, failures)
	}
}

// TestListSessionMetaFilesAppliesTheListingsEligibility pins the one
// eligibility definition both listings share: the file listing returns the
// id and the directory listing's FileInfo for exactly the entries
// ListSessionMetas would decode, names the refused meta entries without
// decoding them, and leaves a directory named like a meta out of the file
// listing while the forensic listing reports it as a non-regular failure.
func TestListSessionMetaFilesAppliesTheListingsEligibility(t *testing.T) {
	const (
		validID   = "02wMz5Txv1C3Hut0M8GCeB"
		corruptID = "02wMz5Txv2enqVTitaig6F"
		invalidID = "not-a-session"
	)
	linkID := identifier.MustNewSessionID()
	dirID := identifier.MustNewSessionID()
	dir := buildSessionMetaTree(t, sessionMetaTree{
		validIDs: []string{validID},
		files: map[string]string{
			corruptID + SessionMetaSuffix: "{ not json",
			invalidID + SessionMetaSuffix: "{}",
			"not-a-meta.txt":              "{}",
		},
		symlinks: map[string]string{
			linkID + SessionMetaSuffix: `{"id":"` + linkID + `"}`,
		},
		dirs: []string{dirID + SessionMetaSuffix},
	})

	files, err := ListSessionMetaFiles(dir)
	if err != nil {
		t.Fatalf("ListSessionMetaFiles: %v", err)
	}
	byID := make(map[string]SessionMetaFile, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	if _, ok := byID[dirID]; ok {
		t.Fatalf("a directory named like a meta was listed: %+v", byID[dirID])
	}
	link, ok := byID[linkID]
	if !ok {
		t.Fatal("the symlinked meta's id is not listed")
	}
	if link.Eligible {
		t.Fatalf("symlinked meta = %+v, want it listed but not eligible", link)
	}
	if link.Info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlinked meta's FileInfo followed the link (mode %v); the listing must Lstat", link.Info.Mode())
	}
	invalid, ok := byID[invalidID]
	if !ok || invalid.Eligible {
		t.Fatalf("invalid-id meta = %+v, present=%v; want it listed but not eligible so the skip report can name it", invalid, ok)
	}

	var gotEligible []string
	for _, f := range files {
		if f.Eligible {
			gotEligible = append(gotEligible, f.ID)
		}
	}
	// Eligibility is the filter, not decode success: the corrupt meta is
	// eligible (so the rebuild decodes it and reports the failure), while the
	// tolerant listing drops it. The decoder listing attempts exactly the
	// eligible files: each one either loads or is named as a failure.
	metas, failures, err := ListSessionMetasWithErrors(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListSessionMetasWithErrors: %v", err)
	}
	attempted := make(map[string]bool, len(metas)+len(failures))
	for _, meta := range metas {
		attempted[meta.ID] = true
	}
	for _, failure := range failures {
		attempted[failure.ID] = true
		if failure.ID == dirID {
			if failure.Error == nil {
				t.Fatalf("directory meta failure %s carries no error", dirID)
			}
			continue
		}
		if _, ok := byID[failure.ID]; !ok {
			t.Fatalf("decoder listing refused %s, which the file listing does not carry", failure.ID)
		}
	}
	if !attempted[dirID] {
		t.Fatalf("decoder listing silently omitted directory meta %s, got %v", dirID, attempted)
	}
	for _, id := range gotEligible {
		if !attempted[id] {
			t.Fatalf("eligible file %s was never decoded, got %v", id, attempted)
		}
	}
	for _, meta := range metas {
		if !byID[meta.ID].Eligible {
			t.Fatalf("decoder listing loaded %s, which the file listing calls ineligible", meta.ID)
		}
	}
	if !attempted[validID] || !attempted[corruptID] || !attempted[linkID] {
		t.Fatalf("fixture not exercised: decoder listing attempted %v", attempted)
	}
	if attempted[invalidID] {
		t.Fatalf("decoder listing attempted the invalid id %s", invalidID)
	}

	// A project with no sessions dir lists as empty, like ListSessionMetas.
	empty, err := ListSessionMetaFiles(filepath.Join(dir, "absent-project"))
	if err != nil || len(empty) != 0 {
		t.Fatalf("absent sessions dir = %v, %v; want none, nil", empty, err)
	}
}

// ListSessionMetas and listSessionMetasFSWithErrors order sessions by
// UpdatedAt descending and break colliding timestamps by ID ascending,
// including across >=13 colliding entries where pdqsort partitions pivots.
func TestListSessionMetasOrdersByUpdatedAtDescendingThenIDAscending(t *testing.T) {
	t.Parallel()
	ids := make([]string, 16)
	for i := range ids {
		ids[i] = identifier.MustNewSessionID()
	}
	sortedIDs := slices.Clone(ids)
	slices.Sort(sortedIDs)

	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	fixedZone := time.FixedZone("plus2", 2*3600)
	// Collide 13 sessions on the middle timestamp (enough to drive pdqsort past
	// its insertion-sort threshold) surrounded by newer, sub-second-newer, and
	// older timestamps, including a non-UTC representation of a colliding instant.
	metas := []SessionMeta{
		{ID: sortedIDs[15], UpdatedAt: base.Add(-10 * time.Second)},
		{ID: sortedIDs[14], UpdatedAt: base},
		{ID: sortedIDs[2], UpdatedAt: base},
		{ID: sortedIDs[11], UpdatedAt: base.In(fixedZone)},
		{ID: sortedIDs[0], UpdatedAt: base.Add(5 * time.Second)},
		{ID: sortedIDs[9], UpdatedAt: base},
		{ID: sortedIDs[5], UpdatedAt: base},
		{ID: sortedIDs[1], UpdatedAt: base.Add(5*time.Second + 500*time.Nanosecond)},
		{ID: sortedIDs[13], UpdatedAt: base},
		{ID: sortedIDs[7], UpdatedAt: base},
		{ID: sortedIDs[3], UpdatedAt: base},
		{ID: sortedIDs[12], UpdatedAt: base},
		{ID: sortedIDs[6], UpdatedAt: base},
		{ID: sortedIDs[10], UpdatedAt: base},
		{ID: sortedIDs[4], UpdatedAt: base},
		{ID: sortedIDs[8], UpdatedAt: base},
	}

	wantOrder := []string{
		sortedIDs[1], // base + 5s + 500ns
		sortedIDs[0], // base + 5s
		// 13 sessions colliding at base, in ascending ID order:
		sortedIDs[2],
		sortedIDs[3],
		sortedIDs[4],
		sortedIDs[5],
		sortedIDs[6],
		sortedIDs[7],
		sortedIDs[8],
		sortedIDs[9],
		sortedIDs[10],
		sortedIDs[11],
		sortedIDs[12],
		sortedIDs[13],
		sortedIDs[14],
		sortedIDs[15], // base - 10s
	}

	mem := afero.NewMemMapFs()
	osDir := t.TempDir()
	for _, meta := range metas {
		if err := SaveSessionMetaWithFS(mem, "/state", meta); err != nil {
			t.Fatalf("SaveSessionMetaWithFS(mem, %s): %v", meta.ID, err)
		}
		if err := SaveSessionMetaWithFS(sessionMetaFS, osDir, meta); err != nil {
			t.Fatalf("SaveSessionMetaWithFS(os, %s): %v", meta.ID, err)
		}
	}

	gotMem, failures, err := listSessionMetasFSWithErrors(context.Background(), mem, "/state")
	if err != nil || len(failures) != 0 {
		t.Fatalf("listSessionMetasFSWithErrors(mem) err=%v failures=%v", err, failures)
	}
	gotOS, err := ListSessionMetas(osDir)
	if err != nil {
		t.Fatalf("ListSessionMetas(os): %v", err)
	}

	for label, got := range map[string][]SessionMeta{"mem": gotMem, "os": gotOS} {
		gotIDs := make([]string, len(got))
		for i, m := range got {
			gotIDs[i] = m.ID
		}
		if !slices.Equal(gotIDs, wantOrder) {
			t.Fatalf("%s order = %v, want %v", label, gotIDs, wantOrder)
		}
	}
}

// listSessionMetasFSWithErrors returns nil for a missing sessions dir and lists saved metas.
func TestListSessionMetasFS_MissingDirAndSingleEntry(t *testing.T) {
	mem := afero.NewMemMapFs()
	metas, failures, err := listSessionMetasFSWithErrors(context.Background(), mem, "/nowhere")
	if err != nil || metas != nil || failures != nil {
		t.Errorf("missing dir should yield (nil,nil,nil), got %v %v %v", metas, failures, err)
	}
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := SaveSessionMetaWithFS(mem, "/state", SessionMeta{ID: sessionID}); err != nil {
		t.Fatal(err)
	}
	metas, failures, err = listSessionMetasFSWithErrors(context.Background(), mem, "/state")
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 1 || metas[0].ID != sessionID {
		t.Errorf("list = %+v, want one meta %s", metas, sessionID)
	}
	if len(failures) != 0 {
		t.Errorf("failures = %+v, want none", failures)
	}
}

func TestListSessionMetas_CleanBreakValidatesFilenameAndMetadataID(t *testing.T) {
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, SessionsSubdir)
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const validID = "02wMz5Txv1C3Hut0M8GCeB"
	const otherValidID = "02wMz5Txv2enqVTitaig6F"
	legacyPath := filepath.Join(sessionsDir, "01LEGACY.meta.json")
	mismatchPath := filepath.Join(sessionsDir, otherValidID+".meta.json")
	validPath := filepath.Join(sessionsDir, validID+".meta.json")
	write := func(path, id string) {
		t.Helper()
		data, err := json.Marshal(SessionMeta{ID: id, UpdatedAt: time.Unix(1, 0)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(legacyPath, validID)
	write(mismatchPath, validID)
	write(validPath, validID)
	oldTime := time.Unix(1_600_000_000, 0)
	for _, path := range []string{legacyPath, mismatchPath} {
		if err := os.Chtimes(path, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	legacyBytes, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	mismatchBytes, err := os.ReadFile(mismatchPath)
	if err != nil {
		t.Fatal(err)
	}

	metas, err := ListSessionMetas(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 1 || metas[0].ID != validID {
		t.Fatalf("metas=%+v, want only matching valid filename/id", metas)
	}
	for path, want := range map[string][]byte{legacyPath: legacyBytes, mismatchPath: mismatchBytes} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("legacy fixture %s was modified", path)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(oldTime) {
			t.Fatalf("legacy fixture %s mtime=%v, want %v", path, info.ModTime(), oldTime)
		}
	}
}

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

// TestListSessionMetasWithErrors_ReportsCorruptMeta proves the forensic
// enumeration surfaces a metadata file that ListSessionMetas silently drops:
// the corrupt file's filename-derived id comes back as a load failure while a
// valid sibling still lists. ListSessionMetas must stay tolerant, so the same
// fixture yields only the valid meta through it.
func TestListSessionMetasWithErrors_ReportsCorruptMeta(t *testing.T) {
	const validID = "02wMz5Txv1C3Hut0M8GCeB"
	const corruptID = "02wMz5Txv2enqVTitaig6F"
	dir := buildSessionMetaTree(t, sessionMetaTree{
		validIDs: []string{validID},
		files:    map[string]string{corruptID + SessionMetaSuffix: "{ not json"},
	})

	metas, failures, err := ListSessionMetasWithErrors(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListSessionMetasWithErrors: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != validID {
		t.Fatalf("metas = %+v, want only the valid meta %s", metas, validID)
	}
	if len(failures) != 1 {
		t.Fatalf("failures = %+v, want exactly the corrupt meta %s", failures, corruptID)
	}
	if failures[0].ID != corruptID {
		t.Errorf("failure id = %q, want %q (filename-derived)", failures[0].ID, corruptID)
	}
	if failures[0].Error == nil {
		t.Error("failure should carry the load error")
	}

	// The tolerant listing is unchanged: the corrupt meta is still skipped.
	metas, err = ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != validID {
		t.Fatalf("ListSessionMetas = %+v, want only the valid meta %s", metas, validID)
	}
}

// TestListSessionMetasWithErrors_ReportsNonRegularMeta proves a valid-id
// .meta.json that is present but not a regular file (a symlink here) is named
// as a load failure instead of silently dropped, while the tolerant listing
// keeps rejecting it and never follows the link.
func TestListSessionMetasWithErrors_ReportsNonRegularMeta(t *testing.T) {
	const sid = "02wMz5Txv1C3Hut0M8GCeB"
	dir := buildSessionMetaTree(t, sessionMetaTree{
		symlinks: map[string]string{sid + SessionMetaSuffix: `{"id":"` + sid + `"}`},
	})

	metas, failures, err := ListSessionMetasWithErrors(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListSessionMetasWithErrors: %v", err)
	}
	if len(metas) != 0 {
		t.Fatalf("metas = %+v, want none (symlinked meta must not load)", metas)
	}
	if len(failures) != 1 || failures[0].ID != sid || failures[0].Error == nil {
		t.Fatalf("failures = %+v, want one naming %s", failures, sid)
	}

	// The tolerant listing still rejects the symlinked meta outright.
	metas, err = ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(metas) != 0 {
		t.Fatalf("ListSessionMetas = %+v, want none", metas)
	}
}

// TestListSessionMetasWithErrors_ReportsDirectoryMeta proves a valid-id
// .meta.json that is a directory is named as a non-regular metadata failure
// by the forensic listing while the hub's file listing still excludes it.
func TestListSessionMetasWithErrors_ReportsDirectoryMeta(t *testing.T) {
	const sid = "02wMz5Txv1C3Hut0M8GCeB"
	dir := buildSessionMetaTree(t, sessionMetaTree{
		dirs: []string{sid + SessionMetaSuffix},
	})

	metas, failures, err := ListSessionMetasWithErrors(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListSessionMetasWithErrors: %v", err)
	}
	if len(metas) != 0 {
		t.Fatalf("metas = %+v, want none for a directory meta", metas)
	}
	if len(failures) != 1 || failures[0].ID != sid || failures[0].Error == nil {
		t.Fatalf("failures = %+v, want one naming %s", failures, sid)
	}

	files, err := ListSessionMetaFiles(dir)
	if err != nil {
		t.Fatalf("ListSessionMetaFiles: %v", err)
	}
	for _, f := range files {
		if f.ID == sid {
			t.Fatalf("file listing included directory meta %s: %+v", sid, f)
		}
	}
}

// A cancelled context stops the meta listing partway through the sessions
// dir instead of reading every remaining meta.
func TestListSessionMetasWithErrorsStopsWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	for range 50 {
		id, err := identifier.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		if err := SaveSessionMetaWithFS(sessionMetaFS, dir, SessionMeta{ID: id}); err != nil {
			t.Fatal(err)
		}
	}

	ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: 10}
	metas, failures, err := ListSessionMetasWithErrors(ctx, dir)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if metas != nil || failures != nil {
		t.Errorf("cancelled listing returned partial data: %d metas, %d failures", len(metas), len(failures))
	}
}

// TestLoadSessionMetaFS_MemMapWrappersRoundTrip asserts readMetaFile reads
// from the in-memory filesystem when the afero.Fs is a ReadOnlyFs or
// BasePathFs wrapping a MemMapFs, not a wrapper over OsFs. The doc comment
// claims in-memory filesystems fall back to afero.ReadFile; the code pre-fix
// contradicted it for wrapper shapes: readMetaFile unwrapped ReadOnlyFs and
// BasePathFs unconditionally and called readFileNoFollowOS (the real
// filesystem), so the read silently hit the OS filesystem instead of the
// in-memory FS, returning a spurious ENOENT. Post-fix the unwrap is
// conditional on the wrapped source being OS-backed; wrappers over MemMapFs
// fall back to afero.ReadFile and the in-memory content comes back.
//
// ReadOnlyFs passes paths through unchanged, so the fixture is written at
// /state/sessions/<id>.meta.json for dir=/state. BasePathFs remaps paths via
// RealPath, so with dir=/ that same path maps to
// /state/sessions/<id>.meta.json in the MemMapFs backing.
func TestLoadSessionMetaFS_MemMapWrappersRoundTrip(t *testing.T) {
	t.Parallel()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	tests := []struct {
		name string
		dir  string
		wrap func(afero.Fs) afero.Fs
	}{
		{
			name: "read_only_fs",
			dir:  "/state",
			wrap: afero.NewReadOnlyFs,
		},
		{
			name: "base_path_fs",
			dir:  "/",
			wrap: func(fs afero.Fs) afero.Fs { return afero.NewBasePathFs(fs, "/state") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mem := afero.NewMemMapFs()
			if err := afero.WriteFile(mem, SessionMetaPath("/state", id),
				[]byte(`{"id":"`+id+`","name":"from-mem"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := loadSessionMetaFS(tc.wrap(mem), tc.dir, id)
			if err != nil {
				t.Fatalf("loadSessionMetaFS through %s(MemMapFs): %v", tc.name, err)
			}
			if got.ID != id {
				t.Fatalf("meta ID = %q, want %q", got.ID, id)
			}
			if got.Name != "from-mem" {
				t.Fatalf("meta Name = %q, want %q (in-memory content did not round-trip)", got.Name, "from-mem")
			}
		})
	}
}

// SaveSessionMetaWithFS round-trips through an in-memory fs and surfaces a mkdir
// failure on a read-only fs.
func TestSaveSessionMetaWithFS(t *testing.T) {
	mem := afero.NewMemMapFs()
	meta := SessionMeta{ID: "01SESSIONXXXXXXXXXXXXXXXXXX"}
	if err := SaveSessionMetaWithFS(mem, "/state", meta); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := loadSessionMetaFS(mem, "/state", meta.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.ID != meta.ID {
		t.Errorf("round-trip ID = %q, want %q", got.ID, meta.ID)
	}

	// Read-only fs → MkdirAll fails → save surfaces an error.
	ro := afero.NewReadOnlyFs(afero.NewMemMapFs())
	if err := SaveSessionMetaWithFS(ro, "/state", meta); err == nil {
		t.Fatal("save on a read-only fs should error")
	}
}

func richObservedByMeta(id string) SessionMeta {
	loopDetection := true
	return SessionMeta{
		ID:         id,
		ProfileID:  "profile-rich",
		Model:      "provider/model-rich",
		CheapModel: "provider/model-cheap",
		Config: ConfigSnapshot{
			MaxToolRoundsPerInput:  17,
			ToolOutputLimits:       map[string]ToolOutputLimit{"shell": {MaxChars: 4321}},
			SkillsDirs:             []string{"/skills/a", "/skills/b"},
			EnableLoopDetection:    &loopDetection,
			ShareTasksWithChildren: true,
		},
		EnvInfo: EnvironmentInfo{
			WorkingDir:            "/worktree",
			Platform:              "test-os",
			Today:                 "2026-08-01",
			IsGitRepo:             true,
			GitBranch:             "wip/test",
			GitRecentCommitTitles: []string{"one", "two"},
		},
		CreatedAt:          time.Unix(100, 0).UTC(),
		UpdatedAt:          time.Unix(200, 0).UTC(),
		TurnCount:          7,
		AcceptedInputTurns: 6,
		LastInputTokens:    1234,
		Name:               "rich worker",
		NameSource:         "prompt",
		OriginalPrompt:     "preserve every ordinary field",
		IsSubagent:         true,
		Origin:             "test",
		Goal: &GoalSnapshot{
			Objective: "finish",
			Status:    "active",
		},
		PinnedNote:      "keep this",
		ObservedBy:      []string{"observer_existing"},
		WorktreePath:    "/worktree",
		WorktreeManaged: true,
		CumulativeUsage: CumulativeUsage{
			InputTokens:  101,
			OutputTokens: 202,
			TotalTokens:  303,
		},
		WorkMillis: 404,
	}
}

func TestSaveSessionMetaPreservesObservedBy(t *testing.T) {
	dir := t.TempDir()
	const worker = "02wMz5TxvEMoJEDTDGOTil"
	const observer = "02wMz5TxvCu3kdckfnw0Gh"
	if err := SaveSessionMeta(dir, SessionMeta{ID: worker, ObservedBy: []string{observer}}); err != nil {
		t.Fatal(err)
	}
	if err := SaveSessionMeta(dir, SessionMeta{ID: worker, Name: "new", TurnCount: 2}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSessionMeta(dir, worker)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "new" || got.TurnCount != 2 || len(got.ObservedBy) != 1 || got.ObservedBy[0] != observer {
		t.Fatalf("meta = %+v", got)
	}
}

func TestAppendSessionObservedByPreservesFieldsAndDeduplicates(t *testing.T) {
	dir := t.TempDir()
	const worker = "02wMz5TxvEMoJEDTDGOTil"
	seeded := richObservedByMeta(worker)
	if err := SaveSessionMeta(dir, seeded); err != nil {
		t.Fatal(err)
	}
	for _, observer := range []string{"observer_a", "observer_b", "observer_a", "observer_existing"} {
		if err := AppendSessionObservedBy(dir, worker, observer); err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadSessionMeta(dir, worker)
	if err != nil {
		t.Fatal(err)
	}
	want := seeded
	want.ObservedBy = []string{"observer_existing", "observer_a", "observer_b"}
	// Initial save plus four appends: Revision increments once per save.
	want.Revision = 5
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("meta after observer appends\n got: %#v\nwant: %#v", got, want)
	}
}

type blockingRenameFS struct {
	afero.Fs
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingRenameFS(fs afero.Fs) *blockingRenameFS {
	return &blockingRenameFS{
		Fs:      fs,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func (fs *blockingRenameFS) Rename(oldname, newname string) error {
	fs.entered <- struct{}{}
	<-fs.release
	return fs.Fs.Rename(oldname, newname)
}

func (fs *blockingRenameFS) releaseRename() {
	fs.once.Do(func() { close(fs.release) })
}

func TestSessionMetaWritesSerializeObserverAppend(t *testing.T) {
	mem := afero.NewMemMapFs()
	const (
		dir      = "/state"
		worker   = "02wMz5TxvEMoJEDTDGOTil"
		observer = "observer_new"
	)
	seeded := richObservedByMeta(worker)
	if err := SaveSessionMetaWithFS(mem, dir, seeded); err != nil {
		t.Fatal(err)
	}

	saveFS := newBlockingRenameFS(mem)
	appendFS := newBlockingRenameFS(mem)
	t.Cleanup(saveFS.releaseRename)
	t.Cleanup(appendFS.releaseRename)

	saved := seeded
	saved.Name = "saved while observer waits"
	saved.TurnCount = 9
	saved.LastInputTokens = 9876
	saved.ObservedBy = nil
	saveDone := make(chan error, 1)
	go func() { saveDone <- SaveSessionMetaWithFS(saveFS, dir, saved) }()
	<-saveFS.entered
	if lock := sessionMetaWriteLock(worker); lock.TryLock() {
		lock.Unlock()
		t.Fatal("whole-meta save reached rename without holding the session's meta write lock")
	}

	appendDone := make(chan error, 1)
	go func() { appendDone <- appendSessionObservedByWithFS(appendFS, dir, worker, observer) }()
	saveFS.releaseRename()
	if err := <-saveDone; err != nil {
		t.Fatalf("whole-meta save: %v", err)
	}

	<-appendFS.entered
	if lock := sessionMetaWriteLock(worker); lock.TryLock() {
		lock.Unlock()
		t.Fatal("observer append reached rename without holding the session's meta write lock")
	}
	appendFS.releaseRename()
	if err := <-appendDone; err != nil {
		t.Fatalf("observer append: %v", err)
	}

	got, err := LoadSessionMetaWithFS(mem, dir, worker)
	if err != nil {
		t.Fatal(err)
	}
	want := saved
	want.ObservedBy = []string{"observer_existing", observer}
	// Seeded save, whole-meta save, then the observer append: Revision increments
	// once per save.
	want.Revision = 3
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("serialized meta\n got: %#v\nwant: %#v", got, want)
	}
}

const powerLossSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func TestSavedSessionMetaOutlivesAPowerCut(t *testing.T) {
	// The project is new: only the state root was there before.
	const dir = "/state/projects/one"
	fs, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	saved := []string{}
	for _, name := range []string{"first", "second", "third"} {
		if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: name}); err != nil {
			t.Fatal(err)
		}
		saved = append(saved, name)
		for cut, after := range fs.AfterPowerLoss() {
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
			if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: powerLossSessionID, Name: "first"}); !errors.Is(err, syscall.EIO) {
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

// sessionMetaWriteLock's contract, stated as the invariant it exists to keep:
// a session-meta write is a read-modify-write of one session's persisted
// ObservedBy set followed by a non-atomic temp-file write and rename, all
// against paths keyed by the session ID. Concurrent writers for the SAME
// session ID must therefore exclude each other; writers for DIFFERENT session
// IDs touch disjoint files and must not.

// These three inspect package-global lock state with TryLock, so they must not
// run in parallel with anything else in the package that takes a meta write
// lock: another test holding the stripe under inspection would decide the
// result. Go resumes t.Parallel tests only once the sequential ones finish, so
// staying sequential is the isolation.

func TestSessionMetaWriteLockExcludesSameSession(t *testing.T) {
	const id = "02wMz5TxvEMoJEDTDGOTil"
	lock := sessionMetaWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	second := sessionMetaWriteLock(id)
	if second.TryLock() {
		second.Unlock()
		t.Fatalf("two writers for session %s acquired the meta write lock at once", id)
	}
}

func TestSessionMetaWriteLockIsolatesDistinctSessions(t *testing.T) {
	const (
		first  = "02wMz5TxvEMoJEDTDGOTil"
		second = "02wMz5TxvCu3kdckfnw0Gh"
	)
	// Two unrelated IDs can always land on one stripe by chance, and that is a
	// fixture problem, not the failure this test is looking for. Say which.
	if sessionMetaWriteLock(first) == sessionMetaWriteLock(second) {
		t.Fatalf("fixture: session IDs %s and %s hash to the same stripe; pick a different pair", first, second)
	}
	lock := sessionMetaWriteLock(first)
	lock.Lock()
	defer lock.Unlock()
	other := sessionMetaWriteLock(second)
	if !other.TryLock() {
		t.Fatalf("a write for session %s blocked behind an unrelated write for %s", second, first)
	}
	other.Unlock()
}

// TestSessionMetaWriteLockSharesLockAcrossAliasingIDs pins the shard key to a
// case-folded session ID: two IDs that name one meta file must share a lock even
// when they are not the same string, and ValidateSessionID admits IDs that
// differ only in case. Path-shaped aliases are no longer this function's problem
// — ValidateSessionID refuses separators and "." outright, so none can reach it.
func TestSessionMetaWriteLockSharesLockAcrossAliasingIDs(t *testing.T) {
	for _, aliases := range [][2]string{
		{"02wMz5TxvEMoJEDTDGOTil", "02wMz5TxvEMoJEDTDGOTIL"},
		{"WORKER", "worker"},
	} {
		if sessionMetaWriteLock(aliases[0]) != sessionMetaWriteLock(aliases[1]) {
			t.Errorf("session IDs %q and %q name one meta file but mapped to different write locks", aliases[0], aliases[1])
		}
	}
}

// TestConcurrentSaveSessionMetaUnionsObservedBy is the black-box guard on the
// same-session invariant: every writer contributes one observer, and the
// read-modify-write union must lose none of them. Sharding more finely than
// per-session ID (or dropping the lock) drops observers here.
func TestConcurrentSaveSessionMetaUnionsObservedBy(t *testing.T) {
	t.Parallel()
	const (
		worker  = "02wMz5TxvEMoJEDTDGOTil"
		writers = 16
	)
	dir := t.TempDir()
	fs := afero.NewOsFs()
	if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: worker}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Go(func() {
			meta := SessionMeta{ID: worker, ObservedBy: []string{fmt.Sprintf("observer_%02d", i)}}
			if err := SaveSessionMetaWithFS(fs, dir, meta); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent save: %v", err)
	}

	got, err := LoadSessionMetaWithFS(fs, dir, worker)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool, len(got.ObservedBy))
	for _, observer := range got.ObservedBy {
		seen[observer] = true
	}
	for i := range writers {
		want := fmt.Sprintf("observer_%02d", i)
		if !seen[want] {
			t.Fatalf("observer %s lost by a concurrent save; ObservedBy = %q", want, got.ObservedBy)
		}
	}
}

// TestConcurrentAppendSessionObservedByUnionsAll covers the other writer of the
// same read-modify-write: the observer-append path.
func TestConcurrentAppendSessionObservedByUnionsAll(t *testing.T) {
	t.Parallel()
	const (
		worker    = "02wMz5TxvEMoJEDTDGOTil"
		observers = 16
	)
	dir := t.TempDir()
	fs := afero.NewOsFs()
	if err := SaveSessionMetaWithFS(fs, dir, SessionMeta{ID: worker}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, observers)
	for i := range observers {
		wg.Go(func() {
			if err := appendSessionObservedByWithFS(fs, dir, worker, fmt.Sprintf("observer_%02d", i)); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent observer append: %v", err)
	}

	got, err := LoadSessionMetaWithFS(fs, dir, worker)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ObservedBy) != observers {
		t.Fatalf("ObservedBy = %q, want %d distinct observers", got.ObservedBy, observers)
	}
}

// TestConcurrentSaveSessionMetaDistinctSessions proves the sharded lock still
// leaves every unrelated session's file intact when many are written at once.
func TestConcurrentSaveSessionMetaDistinctSessions(t *testing.T) {
	t.Parallel()
	ids := []string{
		"02wMz5TxvEMoJEDTDGOTil",
		"02wMz5TxvCu3kdckfnw0Gh",
		"02wMz5TxvCu3kdckfnw0Gi",
		"02wMz5TxvCu3kdckfnw0Gj",
		"02wMz5TxvCu3kdckfnw0Gk",
		"02wMz5TxvCu3kdckfnw0Gl",
		"02wMz5TxvCu3kdckfnw0Gm",
		"02wMz5TxvCu3kdckfnw0Gn",
	}
	dir := t.TempDir()
	fs := afero.NewOsFs()

	var wg sync.WaitGroup
	errs := make(chan error, len(ids))
	for _, id := range ids {
		wg.Go(func() {
			meta := SessionMeta{ID: id, Name: "session " + id, ObservedBy: []string{"observer_" + id}}
			if err := SaveSessionMetaWithFS(fs, dir, meta); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent save: %v", err)
	}

	for _, id := range ids {
		got, err := LoadSessionMetaWithFS(fs, dir, id)
		if err != nil {
			t.Fatalf("load %s: %v", id, err)
		}
		if got.Name != "session "+id || len(got.ObservedBy) != 1 || got.ObservedBy[0] != "observer_"+id {
			t.Fatalf("meta for %s crossed with another session: %+v", id, got)
		}
	}
}

// BenchmarkSaveSessionMetaContention measures the cost of a session-meta write
// when many distinct sessions save at once — the production shape the write
// lock's granularity governs. It deliberately uses the OS filesystem: an
// afero.MemMapFs serializes every operation behind its own filesystem-wide
// mutex and would hide the write lock's contribution entirely.
func BenchmarkSaveSessionMetaContention(b *testing.B) {
	dir := b.TempDir()
	fs := afero.NewOsFs()
	var next atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := fmt.Sprintf("02wMz5TxvEMoJEDTDG%04d", next.Add(1))
		meta := SessionMeta{ID: id, Name: "bench"}
		for pb.Next() {
			if err := SaveSessionMetaWithFS(fs, dir, meta); err != nil {
				b.Fatal(err)
			}
		}
	})
}
