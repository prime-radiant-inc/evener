package hubcore

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// admissionAuthorityIndex indexes one session under a fresh projects root and
// returns the index, the mirror's db path, and the session id, so a test can
// then make the mirror disagree with the retained row.
func admissionAuthorityIndex(t *testing.T, prompt string) (*PastIndex, string, string) {
	t.Helper()
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "admission")
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID:             id,
		OriginalPrompt: prompt,
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	return idx, dbPath, id
}

// rewriteMirroredPrompt replaces the prompt text the mirror holds for id,
// leaving the retained row untouched. The mirror is the search contract, so
// both Search and the admission paths must follow the mirror.
func rewriteMirroredPrompt(t *testing.T, dbPath, id, prompt string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE past_sessions_fts SET original_prompt = ? WHERE id = ?`, prompt, id); err != nil { //nolint:noctx // local file DB
		t.Fatalf("rewrite mirrored prompt for %s: %v", id, err)
	}
}

// SearchAdmitted must answer with the mirror's match set, like Search: a row
// whose retained fields match the query but whose mirrored text no longer does
// is not a match. The Cyrillic term cannot be a substring of a session id, so a
// resident comparison is the only way the row could be admitted.
func TestSearchAdmittedTreatsAHealthyMirrorAnswerAsAuthoritative(t *testing.T) {
	const residentOnly = "щвострезидент"
	idx, dbPath, id := admissionAuthorityIndex(t, residentOnly)
	rewriteMirroredPrompt(t, dbPath, id, "щвостзеркало")

	if got := idx.Search(residentOnly, 10, 0); len(got) != 0 {
		t.Fatalf("Search returned %d rows for text only the retained row carries; the mirror must be the contract first", len(got))
	}
	residentScans := 0
	idx.SetResidentScanProbeForTest(func() { residentScans++ })
	got := idx.SearchAdmitted(residentOnly, 10, nil)
	if len(got) != 0 {
		t.Errorf("SearchAdmitted returned %d rows for text only the retained row carries, want 0: a healthy mirror answer is authoritative", len(got))
	}
	if residentScans != 0 {
		t.Errorf("SearchAdmitted ran %d resident comparisons after a healthy mirror answer, want 0", residentScans)
	}
}

// MatchIDs answers the same contract Search declares: on a healthy mirror the
// mirror's matches are the answer, with no resident comparison.
func TestMatchIDsTreatsAHealthyMirrorAnswerAsAuthoritative(t *testing.T) {
	const residentOnly = "щвострезидент"
	idx, dbPath, id := admissionAuthorityIndex(t, residentOnly)
	rewriteMirroredPrompt(t, dbPath, id, "щвостзеркало")

	residentScans := 0
	idx.SetResidentScanProbeForTest(func() { residentScans++ })
	if idx.MatchIDs([]string{id}, residentOnly)[id] {
		t.Error("MatchIDs marked a row whose only match is in the retained row; a healthy mirror answer is authoritative")
	}
	if residentScans != 0 {
		t.Errorf("MatchIDs ran %d resident comparisons after a healthy mirror answer, want 0", residentScans)
	}
}

// A term shorter than a trigram produces no mirror token, so it keeps the
// resident fallback: the retained fields still answer, and the resident
// comparison still runs.
func TestShortTermQueriesStillRecheckResidentFields(t *testing.T) {
	idx, _, id := admissionAuthorityIndex(t, "grab the ladder")

	residentScans := 0
	idx.SetResidentScanProbeForTest(func() { residentScans++ })
	if got := idx.SearchAdmitted("ab", 10, nil); !containsEntryID(got, id) {
		t.Fatal("SearchAdmitted did not find a short term in the retained row")
	}
	if residentScans == 0 {
		t.Fatal("SearchAdmitted did not run a resident comparison for a short term")
	}

	residentScans = 0
	if !idx.MatchIDs([]string{id}, "ab")[id] {
		t.Fatal("MatchIDs did not find a short term in the retained row")
	}
	if residentScans == 0 {
		t.Fatal("MatchIDs did not run a resident comparison for a short term")
	}
}

// Without a mirror every query takes the resident fallback, whatever the
// query's length.
func TestAdmissionFallsBackWithoutAMirror(t *testing.T) {
	const prompt = "щвострезидент"
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "admission-memory")
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID:             id,
		OriginalPrompt: prompt,
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(root, "*")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	residentScans := 0
	idx.SetResidentScanProbeForTest(func() { residentScans++ })
	if got := idx.SearchAdmitted(prompt, 10, nil); !containsEntryID(got, id) {
		t.Fatal("SearchAdmitted did not fall back to the retained row without a mirror")
	}
	if residentScans == 0 {
		t.Fatal("SearchAdmitted did not run a resident comparison without a mirror")
	}

	residentScans = 0
	if !idx.MatchIDs([]string{id}, prompt)[id] {
		t.Fatal("MatchIDs did not fall back to the retained row without a mirror")
	}
	if residentScans == 0 {
		t.Fatal("MatchIDs did not run a resident comparison without a mirror")
	}
}

// admit runs over the whole match set before the limit cuts, and the page
// keeps Search's index order.
func TestSearchAdmittedAppliesAdmitBeforeTheLimit(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "admission-limit")
	base := time.Unix(1_700_000_000, 0).UTC()
	ids := make([]string, 0, 3)
	for i := range 3 {
		id := hubtest.SessionID(t)
		ids = append(ids, id)
		writeMeta(t, project, schema.SessionMeta{
			ID:             id,
			OriginalPrompt: "quokka sighting",
			UpdatedAt:      base.Add(time.Duration(i) * time.Minute),
		})
	}
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	want := idx.Search("quokka", 3, 0)
	got := idx.SearchAdmitted("quokka", 3, nil)
	if len(got) != len(want) {
		t.Fatalf("SearchAdmitted returned %d matches, Search returned %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Row().ID != want[i].Row().ID {
			t.Fatalf("SearchAdmitted match %d = %s, Search's index order has %s", i, got[i].Row().ID, want[i].Row().ID)
		}
	}

	oldest := ids[0]
	page := idx.SearchAdmitted("quokka", 1, func(e PastEntry) bool {
		return e.Row().ID == oldest
	})
	if len(page) != 1 || page[0].Row().ID != oldest {
		t.Fatalf("SearchAdmitted(page of 1) returned %d rows, want only the oldest in-scope match: admit must run over the whole match set before the limit", len(page))
	}
}
