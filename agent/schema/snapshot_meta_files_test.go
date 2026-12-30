package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/identifier"
)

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
func TestCov_ListSessionMetasFS(t *testing.T) {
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
