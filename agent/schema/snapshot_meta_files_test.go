package schema

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/identifier"
)

// TestListSessionMetaFilesAppliesTheListingsEligibility pins the one
// eligibility definition both listings share: the file listing returns the
// id and the directory listing's FileInfo for exactly the entries
// ListSessionMetas would decode, names the refused meta entries without
// decoding them, and leaves a directory named like a meta out of the file
// listing while the forensic listing reports it as a non-regular failure.
func TestListSessionMetaFilesAppliesTheListingsEligibility(t *testing.T) {
	dir := t.TempDir()
	sessionsDir := SessionsDir(dir)
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const (
		validID   = "02wMz5Txv1C3Hut0M8GCeB"
		corruptID = "02wMz5Txv2enqVTitaig6F"
		invalidID = "not-a-session"
	)
	linkID := identifier.MustNewSessionID()
	dirID := identifier.MustNewSessionID()
	if err := SaveSessionMetaWithFS(sessionMetaFS, dir, SessionMeta{ID: validID}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, corruptID+SessionMetaSuffix), []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(t.TempDir(), linkID+SessionMetaSuffix)
	if err := os.WriteFile(linkTarget, []byte(`{"id":"`+linkID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, filepath.Join(sessionsDir, linkID+SessionMetaSuffix)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sessionsDir, dirID+SessionMetaSuffix), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, invalidID+SessionMetaSuffix), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "not-a-meta.txt"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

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
