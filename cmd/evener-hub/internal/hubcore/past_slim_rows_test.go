package hubcore

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// evictedPromptTail appears only past the retained title projection, so a
// search that finds it can only have read the prompt the scan decoded.
const evictedPromptTail = "щёлк-дальний-хвост"

// promptPastTheTitleProjection is long enough that its tail falls outside the
// 200-rune title projection every resident row keeps.
func promptPastTheTitleProjection() string {
	return strings.Repeat("filler words before the interesting part ", 10) + evictedPromptTail
}

// A resident row keeps only the title projection of the prompt: the sidebar
// title bytes stay identical, the detail read still serves the full prompt, and
// the scan's freshly decoded text reaches the mirror instead of being retained.
func TestPastRowRetainsOnlyTheTitleProjectionOfThePrompt(t *testing.T) {
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "slim")
	prompt := promptPastTheTitleProjection()
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	entry, ok := idx.FindIndexed(id)
	if !ok {
		t.Fatalf("FindIndexed(%s) missed the rebuilt session", id)
	}
	if _, ok := reflect.TypeFor[PastRow]().FieldByName("OriginalPrompt"); ok {
		t.Fatal("PastRow still retains the full OriginalPrompt")
	}
	row := entry.Row()
	if want := truncateTitle(prompt); row.PromptPrefix != want {
		t.Fatalf("row PromptPrefix = %q, want the title projection %q", row.PromptPrefix, want)
	}
	if strings.Contains(row.PromptPrefix, evictedPromptTail) {
		t.Fatal("the retained prefix carries text past the title projection")
	}
	if got := nodeTitle(row.Meta(), "session"); got != truncateTitle(prompt) {
		t.Fatalf("sidebar title = %q, want the unchanged title projection %q", got, truncateTitle(prompt))
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != prompt {
		t.Fatalf("mirror prompt = %d bytes, want the %d-byte prompt the scan decoded", len(got), len(prompt))
	}
}

// The retained prefix is bounded per indexed session, so the prompt mass the
// mirror no longer keeps does not come back through the row projection.
func TestSlimRowsBoundTheRetainedPromptPrefix(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "bounded")
	base := time.Unix(1_700_000_000, 0).UTC()
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: strings.Repeat("long prompt line ", 500), UpdatedAt: base,
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	row := idx.Rows()[0]
	if got := len([]rune(row.PromptPrefix)); got > maxTitleRunes {
		t.Fatalf("resident prompt prefix holds %d runes, want at most %d", got, maxTitleRunes)
	}
}

// A query whose words reach the mirror still finds text the row no longer
// carries: the full prompt lives in the mirror, not in the resident row.
func TestSearchFindsTextEvictedFromTheRow(t *testing.T) {
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "evicted")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: promptPastTheTitleProjection(), UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if results := idx.Search(evictedPromptTail, 10, 0); !containsEntryID(results, id) {
		t.Fatalf("Search(%q) did not find the session through the mirror", evictedPromptTail)
	}
}

// A query with a word too short for the mirror stays a resident scan: it reads
// the retained prefix and the other resident fields, never the evicted tail.
func TestShortSearchWordSearchesResidentFieldsOnly(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "short")
	base := time.Unix(1_700_000_000, 0).UTC()
	tailOnly := hubtest.SessionID(t)
	named := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: tailOnly, OriginalPrompt: strings.Repeat("filler words ", 30) + "щщ", UpdatedAt: base,
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: named, Name: "щщ notes", UpdatedAt: base.Add(time.Minute),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	results := idx.Search("щщ", 10, 0)
	if containsEntryID(results, tailOnly) {
		t.Fatal("a short query matched text the resident row does not retain")
	}
	if !containsEntryID(results, named) {
		t.Fatal("a short query did not match a resident name")
	}
}

// A short word joined to operator punctuation stays one literal term. Split
// into its bare core, "C++" would search every row containing the letter "c";
// kept whole, it names text the trigram mirror can match in the full prompt the
// resident row no longer carries.
func TestSearchFindsMixedTokenLiteralBeyondThePrefix(t *testing.T) {
	id := "02wndAAHHGMa0wrkoSTlyg"
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "mixed-token")
	// The first 200 runes carry no "c", so only the mirror holds the query.
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "notes",
		OriginalPrompt: strings.Repeat("a long walk in the park ", 8) + "then open the editor and write C++",
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if results := idx.Search("C++", 10, 0); !containsEntryID(results, id) {
		t.Fatal("a mixed-token literal did not match the prompt text the mirror holds")
	}
}

// The literal never degrades to its bare core: a row that carries only the
// letter "c" is not an answer to "C++". A short query on its own still takes
// the resident scan.
func TestSearchMixedTokenLiteralExcludesBareCoreMatches(t *testing.T) {
	id := "02wndAAHNKa4MpYkPKdQXv"
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "bare-core")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "c notes", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if results := idx.Search("C++", 10, 0); containsEntryID(results, id) {
		t.Fatal("a bare core letter matched a mixed-token literal")
	}
	if results := idx.Search("c", 10, 0); !containsEntryID(results, id) {
		t.Fatal("the resident scan no longer finds the short query it is asked for")
	}
}

// A list separator ends a mixed token: "C++, Rust" asks for both C++ and Rust,
// even though the C++ token carries a trailing separator. A row carrying only
// the bare core and the second word is not an answer, with or without a space
// after the separator.
func TestSearchListSeparatedMixedTokenTerms(t *testing.T) {
	found := "02wndAAHZT134awjb4wjgP"
	bareCore := "02wndAAHfXERvo4Kgg3ora"
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "comma-token")
	writeMeta(t, project, schema.SessionMeta{
		ID: found, Name: "Port C++ to Rust", OriginalPrompt: "rewrite the tool in C++",
		UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: bareCore, Name: "c notes Rust", UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	for _, query := range []string{"C++, Rust", "C++,Rust", "C++; Rust", "C++: Rust", "C++. Rust", "C++! Rust", "C++? Rust", "C++...", "C++... Rust", "C++?!", "C++?! Rust"} {
		results := idx.Search(query, 10, 0)
		if !containsEntryID(results, found) {
			t.Fatalf("Search(%q) did not find the session through its C++ and Rust text", query)
		}
		if containsEntryID(results, bareCore) {
			t.Fatalf("Search(%q) admitted a row carrying only the bare core", query)
		}
	}
}

// Internal punctuation stays part of the literal, so queries like a decimal
// percentage still reach the mirror text the resident row no longer carries.
func TestSearchDecimalLiteralBeyondThePrefix(t *testing.T) {
	idx, id := searchContractIndex(t, hubtest.SessionID(t), strings.Repeat("a long walk in the park ", 8)+"gain 3.5% over the baseline")
	if results := idx.Search("3.5%", 10, 0); !containsEntryID(results, id) {
		t.Fatal("Search(\"3.5%\") did not find the prompt text the mirror holds")
	}
}

// Trimming trailing punctuation can drop a mixed-token literal below the
// trigram minimum. Match the normalized term in the full mirrored text as
// well as the resident fields, once each in index order and conjunctively.
func TestSearchRetainsOriginalLiteralMatchesAfterTrim(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	tailPeriod := hubtest.SessionID(t)
	tailCode := hubtest.SessionID(t)
	residentOnly := hubtest.SessionID(t)
	both := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "trimmed-literal")
	writeMeta(t, project, schema.SessionMeta{
		ID: tailPeriod, Name: "notes",
		OriginalPrompt: strings.Repeat("a long walk in the park ", 10) + "write F#.",
		UpdatedAt:      base.Add(3 * time.Minute),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: tailCode, Name: "notes two",
		OriginalPrompt: strings.Repeat("a long walk in the park ", 10) + "use F# code",
		UpdatedAt:      base.Add(2 * time.Minute),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: residentOnly, Name: "F# notes", UpdatedAt: base.Add(time.Minute),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: both, Name: "F#.", UpdatedAt: base,
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	want := []string{tailPeriod, tailCode, residentOnly, both}
	for _, query := range []string{"F#", "F#.", "F#..."} {
		results := idx.Search(query, 10, 0)
		if len(results) != len(want) {
			t.Fatalf("Search(%q) returned %d results, want %d", query, len(results), len(want))
		}
		for i, wantID := range want {
			if got := results[i].Row().ID; got != wantID {
				t.Fatalf("Search(%q) result %d = %s, want %s", query, i, got, wantID)
			}
		}
		if got := idx.SearchAdmitted(query, 10, nil); len(got) != len(want) {
			t.Fatalf("SearchAdmitted(%q) returned %d results, want %d", query, len(got), len(want))
		}
		if got := idx.MatchIDs(want, query); len(got) != len(want) || !got[tailPeriod] || !got[tailCode] || !got[residentOnly] || !got[both] {
			t.Fatalf("MatchIDs(%q) = %v, want all four sessions", query, got)
		}
	}
	for _, query := range []string{"F# code", "F#. code", "F#... code"} {
		if got := idx.Search(query, 10, 0); len(got) != 1 || got[0].Row().ID != tailCode {
			t.Fatalf("Search(%q) returned %d results, want only %s", query, len(got), tailCode)
		}
		if got := idx.SearchAdmitted(query, 10, nil); len(got) != 1 || got[0].Row().ID != tailCode {
			t.Fatalf("SearchAdmitted(%q) returned %d results, want only %s", query, len(got), tailCode)
		}
		if got := idx.MatchIDs(want, query); len(got) != 1 || !got[tailCode] {
			t.Fatalf("MatchIDs(%q) = %v, want only %s", query, got, tailCode)
		}
	}
}

// The mirror holds the full prompt, name, working directory, and ID, so a
// trimmed literal it can answer directly must not run a resident scan.
func TestTrimmedLiteralQueryUsesMirrorWithoutResidentScan(t *testing.T) {
	idx, id := searchContractIndex(t, hubtest.SessionID(t), strings.Repeat("a long walk in the park ", 10)+"use F# code")
	scans := 0
	idx.SetResidentScanProbeForTest(func() { scans++ })
	for _, query := range []string{"F#", "F#.", "F#..."} {
		if results := idx.Search(query, 10, 0); !containsEntryID(results, id) {
			t.Fatalf("Search(%q) did not find the short code literal in the mirror prompt", query)
		}
		if scans != 0 {
			t.Fatalf("Search(%q) ran %d resident comparisons after a mirror answer, want 0", query, scans)
		}
		scans = 0
		if got := idx.SearchAdmitted(query, 10, nil); !containsEntryID(got, id) {
			t.Fatalf("SearchAdmitted(%q) did not find the short code literal in the mirror prompt", query)
		}
		if scans != 0 {
			t.Fatalf("SearchAdmitted(%q) ran %d resident comparisons after a mirror answer, want 0", query, scans)
		}
		scans = 0
		if !idx.MatchIDs([]string{id}, query)[id] {
			t.Fatalf("MatchIDs(%q) did not find the short code literal in the mirror prompt", query)
		}
		if scans != 0 {
			t.Fatalf("MatchIDs(%q) ran %d resident comparisons after a mirror answer, want 0", query, scans)
		}
		scans = 0
	}
}

func TestFTSDeltaStatusRescanDoesNotReadIndividualPrompts(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "status")
	ids := []string{hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)}
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))

	// Count real SQLite queries inside each writer transaction without injecting faults.
	initErrorDriver()
	resetErrorCounters()
	t.Cleanup(resetErrorCounters)
	idx.openDB = func(_, dsn string) (*sql.DB, error) { return sql.Open(errorDriverName, dsn) }

	for _, endedAt := range []time.Time{{}, time.Unix(1_700_000_000, 0).UTC()} {
		for _, id := range ids {
			writeMeta(t, project, schema.SessionMeta{
				ID: id, OriginalPrompt: promptPastTheTitleProjection(), LastTurnEndedAt: endedAt,
			})
		}
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		hits, ok := idx.searchFTS(evictedPromptTail)
		if !ok || len(hits) != len(ids) {
			t.Fatalf("mirror available=%v, prompt tail matches=%d, want %d", ok, len(hits), len(ids))
		}
		for _, hit := range hits {
			if !hit.Row().LastTurnEndedAt.Equal(endedAt) {
				t.Fatalf("session %s last turn ended at %v, want %v", hit.Row().ID, hit.Row().LastTurnEndedAt, endedAt)
			}
		}
	}
	if got := errorQueryCount.Load(); got != 2 {
		t.Errorf("status-only rescan issued %d queries, want only the row count and publication token", got)
	}
}

// Compaction rewrites OriginalPrompt under an unchanged title projection. A
// scan that decodes the fresh text must refresh the mirrored prompt even when
// the row projection compares equal; otherwise removed text keeps matching.
func TestFTSDeltaRefreshesACompactedPromptBeyondThePrefix(t *testing.T) {
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "compacted")
	header := strings.Repeat("header words ", 20)
	dbPath := filepath.Join(t.TempDir(), "index.db")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "первый-щвост", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	// The new tail changes the meta's size, so the next scan decodes it.
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "второй-щвост-длиннее",
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
	})
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("second Rebuild: %v", err)
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != header+"второй-щвост-длиннее" {
		t.Fatalf("mirror prompt = %q, want the freshly decoded prompt", got)
	}
	if results := idx.Search("второй-щвост", 10, 0); !containsEntryID(results, id) {
		t.Fatal("search does not find the freshly compacted prompt text")
	}
	if results := idx.Search("первый-щвост", 10, 0); containsEntryID(results, id) {
		t.Fatal("search still answers text the compaction removed")
	}
}
