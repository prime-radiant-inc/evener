package hubcore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// searchContractIndex writes one session under a fresh projects root, builds
// the index, and returns it with the session id.
func searchContractIndex(t *testing.T, id, prompt string) (*PastIndex, string) {
	t.Helper()
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "search")
	writeMeta(t, project, schema.SessionMeta{
		ID:             id,
		OriginalPrompt: prompt,
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	return idx, id
}

// ftsStoredPrompt reads the prompt text the mirror holds for one session.
func ftsStoredPrompt(t *testing.T, dbPath, id string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	var prompt string
	if err := db.QueryRow(`SELECT original_prompt FROM past_sessions_fts WHERE id = ?`, id).Scan(&prompt); err != nil { //nolint:noctx
		t.Fatalf("read mirrored prompt for %s: %v", id, err)
	}
	return prompt
}

func containsEntryID(entries []PastEntry, id string) bool {
	for _, entry := range entries {
		if entry.Row().ID == id {
			return true
		}
	}
	return false
}

func TestFTSQueryWork(t *testing.T) {
	idx, id := searchContractIndex(t, hubtest.SessionID(t), "probe")
	db, err := idx.readHandle()
	if err != nil {
		t.Fatal(err)
	}
	// Inspect SQLite's program rather than timing a scan on a small fixture.
	check := func(query, unwanted string, args ...any) {
		t.Helper()
		rows, err := db.QueryContext(t.Context(), "EXPLAIN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var op string
			var skip any
			if err := rows.Scan(&skip, &op, &skip, &skip, &skip, &skip, &skip, &skip); err != nil {
				t.Fatal(err)
			}
			if op == unwanted {
				t.Errorf("%s uses %s", query, op)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	check(countPastSessionsFTS, "VNext")
	check(deletePastSessionsFTS(1), "VNext", id)
	check(matchPastSessionsFTS, "SorterOpen", pastFTSQuery("probe"))
}

func TestFTSReplacementsFollowSessionAcrossRankChanges(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "search")
	a := schema.SessionMeta{ID: hubtest.SessionID(t), OriginalPrompt: "needle alpha", UpdatedAt: time.Unix(1, 0)}
	b := schema.SessionMeta{ID: hubtest.SessionID(t), OriginalPrompt: "needle bravo", UpdatedAt: time.Unix(2, 0)}
	writeMeta(t, project, a)
	writeMeta(t, project, b)
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertOrder := func() {
		t.Helper()
		hits, ok := idx.searchFTS("needle")
		if !ok || len(hits) != 2 || hits[0].Row().ID != a.ID || hits[1].Row().ID != b.ID {
			t.Fatalf("want newest first after rank shift, got %v (available=%t)", hits, ok)
		}
	}
	a.UpdatedAt = time.Unix(3, 0)
	idx.UpdateMeta(a.ID, a)
	assertOrder()
	for _, prompt := range []string{"needle charlie", "needle delta"} {
		old := a.OriginalPrompt
		a.OriginalPrompt = prompt
		idx.UpdateMeta(a.ID, a)
		assertOrder()
		if hits, ok := idx.searchFTS(old); !ok || len(hits) != 0 {
			t.Fatalf("superseded prompt: %d hits (available=%t)", len(hits), ok)
		}
	}
	// A missing unrelated row must invalidate even a current owner/seq token.
	db, err := idx.readHandle()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM past_sessions_fts WHERE id = ?`, b.ID); err != nil {
		t.Fatal(err)
	}
	a.Name = "renamed"
	idx.UpdateMeta(a.ID, a)
	assertOrder()
}

// The trigram tokenizer indexes each 3-rune sequence, so a quoted phrase
// matches its text anywhere inside a field. A word shorter than a trigram has
// no token at all; the query then leaves the whole search to the resident-row
// scan rather than silently dropping that word from an AND.
func TestPastFTSQueryRendersWordsAsTrigramPhrases(t *testing.T) {
	cases := []struct {
		query string
		want  string
	}{
		{"foo", `"foo"`},
		{"Foo Bar", `"foo" AND "bar"`},
		{"auth-service", `"auth" AND "service"`},
		{"work/repo", `"work/repo"`},
		{"site work/repo", `"site" AND "work/repo"`},
		{"{ }", `"{ }"`},
		{" ui quick", ""},
		{"ui", ""},
		{"", ""},
		{"!==", `"!=="`},
		{"!=", ""},
		{"C++", `"c++"`},
		{"g++", `"g++"`},
		{"c++ tutorial", `"c++" AND "tutorial"`},
		{"f#", ""},
		{"C#", ""},
		{"ui-flicker", ""},
		{"UI, settings", ""},
		{"C++, Rust", `"c++" AND "rust"`},
		{"C++,Rust", `"c++" AND "rust"`},
		{"C++; Rust", `"c++" AND "rust"`},
		{"C++: Rust", `"c++" AND "rust"`},
		{"C++. Rust", `"c++" AND "rust"`},
		{"C++! Rust", `"c++" AND "rust"`},
		{"C++? Rust", `"c++" AND "rust"`},
		{"C++.", `"c++"`},
		{"3.5%", `"3.5%"`},
		{"$1.99", `"$1.99"`},
		{"C#8.0", `"c#8.0"`},
		{"a!=b", `"a!=b"`},
		{"C++17.5", `"c++17.5"`},
		{"/work/repo.", `"/work/repo"`},
		{"/work/repo.txt!", `"/work/repo.txt"`},
		{"/work/repo/.", `"/work/repo/."`},
		{"/work/repo/..", `"/work/repo/.."`},
		{"/work/repo/..?", `"/work/repo/..?"`},
		{"./...", `"./..."`},
		{"/work/repo/...!", `"/work/repo/...!"`},
		{"/work/repo/...", `"/work/repo/..."`},
		{"run ./...!", `"run" AND "./...!"`},
		{"./...!", `"./...!"`},
		{"../...?", `"../...?"`},
		{"!==.", `"!==."`},
		{"{ }.", `"{ }."`},
		{"...", `"..."`},
		{".+?", `".+?"`},
		{"src/file.?", `"src/file.?"`},
		{"C++?", `"c++"`},
		{"foo.", `"foo"`},
		{"foo!", `"foo"`},
		{"foo?", `"foo"`},
		{"3.5%.", `"3.5%"`},
		{"{ } !", `"{ }"`},
		{"C++... Rust", `"c++" AND "rust"`},
		{"C++...", `"c++"`},
		{"foo...", `"foo"`},
		{"3.5%...", `"3.5%"`},
		{"C++?!", `"c++"`},
		{"C++?! Rust", `"c++" AND "rust"`},
		{"foo?!", `"foo"`},
	}
	for _, tc := range cases {
		if got := pastFTSQuery(tc.query); got != tc.want {
			t.Errorf("pastFTSQuery(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}

// The trigram mirror matches a substring inside a word: "thor" finds
// "authorization", where the token-prefix index could not. This goes through
// searchFTS directly so the assertion cannot be satisfied by the resident-row
// scan.
func TestFTSMatchesASubstringInsideAWord(t *testing.T) {
	idx, id := searchContractIndex(t, hubtest.SessionID(t), "authorization token refresh")
	results, ok := idx.searchFTS("thor")
	if !ok {
		t.Fatal("FTS unavailable for a trigram query")
	}
	if !containsEntryID(results, id) {
		t.Fatalf("FTS did not find %q inside %q (results: %d)", "thor", "authorization token refresh", len(results))
	}
}

// A slash term names a path fragment, so the trigram mirror keeps it as one
// literal phrase. Splitting it into words would make "work/repo" match
// "/work/monorepo", whose path contains both words but not the fragment.
func TestSearchKeepsASlashTermLiteral(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "slash")
	repo := hubtest.SessionID(t)
	monorepo := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: repo, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/repo"}, OriginalPrompt: "first session",
		UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: monorepo, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/monorepo"}, OriginalPrompt: "second session",
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	for _, query := range []string{"work/repo", "/work/repo."} {
		results := idx.Search(query, 10, 0)
		if !containsEntryID(results, repo) {
			t.Fatalf("Search(%q) did not find its session", query)
		}
		if containsEntryID(results, monorepo) {
			t.Fatalf("Search(%q) matched a longer path with the same words", query)
		}
	}
}

// All three dots belong to the Go recursive package selector, so "./..." must
// stay intact instead of trimming to "./.." and matching a parent directory.
// Trailing punctuation after the selector stays attached to that literal.
func TestSearchPreservesRecursivePackageSelector(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "selector")
	recursive := hubtest.SessionID(t)
	punctuated := hubtest.SessionID(t)
	parent := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: recursive, OriginalPrompt: "go test ./...", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: punctuated, OriginalPrompt: "go test ./...!", UpdatedAt: time.Unix(1_700_000_050, 0).UTC(),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: parent, OriginalPrompt: "go test ./../pkg", UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	for _, query := range []string{"go test ./...", "./..."} {
		results := idx.Search(query, 10, 0)
		if !containsEntryID(results, recursive) {
			t.Fatalf("Search(%q) did not find the recursive package session", query)
		}
		if containsEntryID(results, parent) {
			t.Fatalf("Search(%q) matched a parent-directory command", query)
		}
	}
	results := idx.Search("./...!", 10, 0)
	if !containsEntryID(results, punctuated) {
		t.Fatal("Search(\"./...!\") did not find the punctuated selector literal")
	}
	if containsEntryID(results, recursive) || containsEntryID(results, parent) {
		t.Fatal("Search(\"./...!\") broadened the punctuated selector literal")
	}
}

// Whitespace inside a punctuation-only query does not make it two terms.
// "{ }" describes an empty block, so it must match that literal text and not a
// prompt that happens to contain each brace somewhere.
func TestSearchKeepsAPunctuationQueryContiguous(t *testing.T) {
	idx, id := searchContractIndex(t, hubtest.SessionID(t), "Explain { value }")
	if results := idx.Search("{ value }", 10, 0); !containsEntryID(results, id) {
		t.Fatal("the literal punctuation phrase did not match")
	}
	if results := idx.Search("{ }", 10, 0); containsEntryID(results, id) {
		t.Fatal("an empty block matched a prompt with text between the braces")
	}
}

// Sentence punctuation after punctuation-only literals stays attached, except
// whitespace-separated punctuation is dropped without leaving a trailing space.
func TestSearchKeepsAttachedPunctuationLiterals(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		query  string
		want   bool
	}{
		{"code punctuation not broadened", "assert value !== expected", "!==.", false},
		{"code punctuation literal", "assert value !==. expected", "!==.", true},
		{"brace punctuation not broadened", "Explain { } as an empty block", "{ }.", false},
		{"brace punctuation literal", "Explain { }. as an empty block", "{ }.", true},
		{"standalone dots", "wait ... done", "...", true},
		{"space-separated brace punctuation", "Explain an empty block { }", "{ } !", true},
		{"lazy plus not broadened", "regex .+ greedy", ".+?", false},
		{"lazy plus literal", "regex .+? lazy", ".+?", true},
		{"glob question not broadened", "glob src/file here", "src/file.?", false},
		{"glob question literal", "glob src/file.? here", "src/file.?", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, id := searchContractIndex(t, hubtest.SessionID(t), tc.prompt)
			if got := containsEntryID(idx.Search(tc.query, 10, 0), id); got != tc.want {
				t.Fatalf("Search(%q) found = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

// Trailing sentence punctuation trims only after a word, digit, or recognized
// code-token ending; other code punctuation stays part of the literal.
func TestPastSearchTermsPreserveCodePunctuation(t *testing.T) {
	cases := []struct {
		query string
		want  string
	}{
		{`\?`, `\?`},
		{`.*?`, `.*?`},
		{`.+?`, `.+?`},
		{`src/file.?`, `src/file.?`},
		{`rc=$?`, `rc=$?`},
		{`rc=$?.`, `rc=$?.`},
		{`$!`, `$!`},
		{`!==.`, `!==.`},
		{`{ }.`, `{ }.`},
		{`C++?`, `c++`},
		{`3.5%.`, `3.5%`},
		{`C#.`, `c#`},
		{`foo.`, `foo`},
		{`foo!`, `foo`},
		{`foo?`, `foo`},
		{`C++?!`, `c++`},
		{`foo?!`, `foo`},
		{`C++...`, `c++`},
		{`F#...`, `f#`},
		{`C#...`, `c#`},
		{`foo...`, `foo`},
		{`3.5%...`, `3.5%`},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			got := pastSearchTerms(searchFold(tc.query))
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("pastSearchTerms(%q) = %q, want [%q]", tc.query, got, tc.want)
			}
		})
	}
}

// Shell status variables keep their final punctuation as part of the literal,
// including sentence punctuation that follows them.
func TestSearchPreservesShellStatusPunctuation(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "shell-status")
	literal := hubtest.SessionID(t)
	plain := hubtest.SessionID(t)
	status := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: literal, OriginalPrompt: "run rc=$?. and wait for $!. now",
		UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: plain, OriginalPrompt: "run rc=$? and wait for $! now",
		UpdatedAt: time.Unix(1_700_000_050, 0).UTC(),
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: status, OriginalPrompt: "run rc=$status and wait for $x now",
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	for _, query := range []string{"rc=$?.", "$!."} {
		results := idx.Search(query, 10, 0)
		if !containsEntryID(results, literal) {
			t.Fatalf("Search(%q) did not find the shell variable literal", query)
		}
		if containsEntryID(results, plain) {
			t.Fatalf("Search(%q) broadened the shell variable literal without sentence punctuation", query)
		}
		if containsEntryID(results, status) {
			t.Fatalf("Search(%q) matched the degraded variable prefix", query)
		}
	}
}

// The mirror folds Latin diacritics through remove_diacritics, so a saved
// accent keeps its text while a plain-ASCII search still finds it.
func TestFTSFoldsDiacritics(t *testing.T) {
	idx, id := searchContractIndex(t, hubtest.SessionID(t), "Réconciliation of accounts")
	results, ok := idx.searchFTS("reconciliation")
	if !ok {
		t.Fatal("FTS unavailable for a diacritic query")
	}
	if !containsEntryID(results, id) {
		t.Fatalf("FTS did not fold the diacritic (results: %d)", len(results))
	}
}

// Folded text is recomposed before comparison: NFD leaves Hangul syllables
// decomposed, so the two-syllable query 의사 would otherwise match a prefix of
// 의상.
func TestSearchFoldRecomposesHangulSyllables(t *testing.T) {
	doctor := norm.NFD.String("의사")
	costume := norm.NFD.String("의상")
	if got := searchFold(doctor); got != norm.NFC.String("의사") {
		t.Fatalf("searchFold(%q) = %q, want the NFC syllable", doctor, got)
	}
	if strings.Contains(searchFold(costume), searchFold(doctor)) {
		t.Fatal("a decomposed 의사 became a substring prefix of 의상")
	}
}

// The mirror's stored text must be folded the way the query is: a decomposed
// (NFD) prompt has to match its composed (NFC) spelling. Three syllables keep
// the term long enough for the mirror; two-syllable terms take the resident
// fallback, so they cannot pin the mirror's insert-side folding.
func TestFTSFindsComposedHangulInDecomposedStoredText(t *testing.T) {
	decomposed := norm.NFD.String("의사상")
	composed := norm.NFC.String("의사상")
	if decomposed == composed {
		t.Fatal("fixture spellings are identical; the test cannot exercise folding")
	}
	idx, id := searchContractIndex(t, hubtest.SessionID(t), decomposed)
	if results := idx.Search(composed, 10, 0); !containsEntryID(results, id) {
		t.Fatal("FTS did not fold the decomposed Hangul stored in the mirror")
	}
	// A rename upserts the raw name through the delta path, which must fold it
	// the same way a full rebuild does.
	renamed := norm.NFD.String("회의록")
	idx.UpdateMeta(id, schema.SessionMeta{
		ID: id, Name: renamed, OriginalPrompt: decomposed,
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
	})
	if results := idx.Search(norm.NFC.String("회의록"), 10, 0); !containsEntryID(results, id) {
		t.Fatal("FTS did not fold a decomposed name written by the delta path")
	}
}

// A query made only of characters the word splitter discards yields no words,
// but the trigram mirror still indexes those characters. Three or more of them
// go to the mirror as one escaped literal so prompt text stays reachable.
func TestFTSMatchesAPunctuationOnlyQueryBeyondTheTitlePrefix(t *testing.T) {
	prompt := strings.Repeat("filler words before the interesting part ", 40) + ` !== "quoted"`
	idx, id := searchContractIndex(t, hubtest.SessionID(t), prompt)
	results, ok := idx.searchFTS("!==")
	if !ok {
		t.Fatal("FTS unavailable for a punctuation-only query")
	}
	if !containsEntryID(results, id) {
		t.Fatalf("FTS did not find the punctuation-only query (results: %d)", len(results))
	}
}

// An update that rewrites only the tail of a prompt keeps the leading text
// unchanged; the delta must refresh the mirror's prompt so the new tail is
// searchable and removed text is not.
func TestFTSDeltaRefreshesAPromptBeyondAnUnchangedPrefix(t *testing.T) {
	header := strings.Repeat("header ", 40)
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "refresh")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "первый-щвост", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	idx.UpdateMeta(id, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "второй-щвост", UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
	})
	// The row keeps only the unchanged title projection; the rewrite is
	// visible through the mirror's full prompt.
	if got := ftsStoredPrompt(t, dbPath, id); got != header+"второй-щвост" {
		t.Fatalf("mirror prompt = %q, want the rewritten prompt", got)
	}
	results, ok := idx.searchFTS("второй-щвост")
	if !ok || !containsEntryID(results, id) {
		t.Fatalf("the mirror did not pick up the rewritten tail (ok=%v results=%d)", ok, len(results))
	}
	if results, ok := idx.searchFTS("первый-щвост"); ok && containsEntryID(results, id) {
		t.Fatal("the mirror still answers text the rewrite removed")
	}
}

func TestFTSDeferredRefreshTracksThePromptActuallyMirrored(t *testing.T) {
	for _, path := range []string{"delta", "repair", "prefix"} {
		t.Run(path, func(t *testing.T) {
			header := strings.Repeat("header ", 40)
			idx, id := searchContractIndex(t, hubtest.SessionID(t), header+"старый")
			entry, ok := idx.FindIndexed(id)
			if !ok {
				t.Fatal("missing initial session")
			}
			meta := schema.SessionMeta{ID: id, OriginalPrompt: header + "первый"}
			writeMeta(t, entry.StateDir, meta)
			idx.RefreshStatus(id)
			// Disk changes after the roster read but before search decodes the prompt.
			want := header + "второй"
			writeMeta(t, entry.StateDir, schema.SessionMeta{ID: id, OriginalPrompt: want})
			switch path {
			case "repair":
				if err := os.Remove(idx.dbPath); err != nil {
					t.Fatal(err)
				}
			case "prefix":
				if err := os.Remove(schema.SessionMetaPath(entry.StateDir, id)); err != nil {
					t.Fatal(err)
				}
				want = entry.row.PromptPrefix
			}
			idx.ensureFTSFresh()
			if got := ftsStoredPrompt(t, idx.dbPath, id); got != want {
				t.Fatalf("intermediate prompt = %q, want %q", got, want)
			}
			if path == "prefix" {
				// A recreated file starts at revision 1; the roster already saw 2.
				writeMeta(t, entry.StateDir, meta)
			}
			writeMeta(t, entry.StateDir, meta)
			idx.RefreshStatus(id)
			current, stale := idx.Search("первый", 1, 0), idx.Search("второй", 1, 0)
			if !containsEntryID(current, id) || len(stale) != 0 {
				t.Fatalf("restored prompt hits = %d, stale hits = %d; want 1, 0", len(current), len(stale))
			}
		})
	}
}

func TestFTSSearchWaiterReusesCurrentPublication(t *testing.T) {
	for _, waiter := range []string{"search", "prefix", "update"} {
		t.Run(waiter, func(t *testing.T) {
			header := strings.Repeat("header ", 40)
			idx, id := searchContractIndex(t, hubtest.SessionID(t), header+"старый")
			entry, ok := idx.FindIndexed(id)
			if !ok {
				t.Fatal("missing initial session")
			}
			writeMeta(t, entry.StateDir, schema.SessionMeta{ID: id, OriginalPrompt: header + "первый"})
			idx.RefreshStatus(id)

			// Let a competing search finish publishing after the waiter has
			// captured the same generation but before it takes the writer lock.
			seq := idx.lastSeq
			before := pastBeforePublishFTS
			defer func() { pastBeforePublishFTS = before }()
			var first, second []PastEntry
			pastBeforePublishFTS = func() {
				pastBeforePublishFTS = before
				if waiter == "prefix" {
					path := schema.SessionMetaPath(entry.StateDir, id)
					if err := os.Rename(path, path+".away"); err != nil {
						t.Fatal(err)
					}
					first = idx.Search("header", 1, 0)
					if err := os.Rename(path+".away", path); err != nil {
						t.Fatal(err)
					}
					if got := ftsStoredPrompt(t, idx.dbPath, id); got != entry.row.PromptPrefix {
						t.Fatalf("intermediate prompt = %q, want only the prefix", got)
					}
					return
				}
				first = idx.Search("первый", 1, 0)
			}
			if waiter != "update" {
				second = idx.Search("первый", 1, 0)
				if writes := idx.lastSeq - seq; waiter == "search" && writes != 1 {
					t.Errorf("two searches of one generation committed %d publications, want 1", writes)
				}
			} else {
				// The update supplies a full prompt the search could not read from disk.
				idx.UpdateMeta(id, schema.SessionMeta{ID: id, Revision: 3, OriginalPrompt: header + "второй"})
				second = idx.Search("второй", 1, 0)
			}
			if !containsEntryID(first, id) || !containsEntryID(second, id) {
				t.Fatalf("search hits = %d, %d; want 1, 1", len(first), len(second))
			}
		})
	}
}

func TestFTSRefreshOneReusesCommittedDeltaDuringOverlap(t *testing.T) {
	for _, order := range []string{"serial", "overlap", "failed", "skipped"} {
		t.Run(order, func(t *testing.T) {
			root := t.TempDir()
			project := hubtest.ProjectDir(t, root, "overlap")
			first, second, untouched := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
			header := strings.Repeat("header ", 40)
			for _, id := range []string{first, second, untouched} {
				writeMeta(t, project, schema.SessionMeta{ID: id, OriginalPrompt: header + "старый"})
			}
			idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
			if _, err := idx.RebuildContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			decodes := countRebuildDecodes(t)
			writeMeta(t, project, schema.SessionMeta{ID: first, OriginalPrompt: header + "первый"})
			writeMeta(t, project, schema.SessionMeta{ID: second, OriginalPrompt: header + "второй"})
			if order == "serial" {
				idx.RefreshOne(first)
			} else {
				// The first writer holds ftsMu. Let the second install its row
				// before SQLite commits, then inspect the intermediate mirror.
				writing, installed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				open := idx.openDB
				idx.openDB = func(driver, dsn string) (*sql.DB, error) {
					idx.openDB = open
					close(writing)
					<-installed
					if order == "failed" {
						dsn = project // SQLite cannot open a directory as a database.
					}
					return open(driver, dsn)
				}
				go func() {
					defer close(done)
					idx.RefreshOne(first)
				}()
				select {
				case <-writing:
				case <-done:
					t.Fatal("first refresh did not attempt a write")
				}
				before := pastBeforePublishFTS
				defer func() { pastBeforePublishFTS = before }()
				pastBeforePublishFTS = func() {
					pastBeforePublishFTS = before
					close(installed)
					<-done
					want := header + "первый"
					if order == "failed" {
						want = header + "старый"
					}
					if got := ftsStoredPrompt(t, idx.dbPath, first); got != want {
						t.Fatalf("intermediate prompt = %q, want %q", got, want)
					}
					if _, ok := idx.searchFTS("старый"); ok {
						t.Fatal("search accepted a superseded mirror")
					}
					if order == "skipped" {
						// Supersede the second publisher without supplying its prompt.
						idx.RefreshOne(first)
					}
				}
			}
			idx.RefreshOne(second)
			for term, id := range map[string]string{"первый": first, "второй": second, "старый": untouched} {
				if hits, ok := idx.searchFTS(term); !ok || len(hits) != 1 || !containsEntryID(hits, id) {
					t.Errorf("search %q: available=%v hits=%d, want only %s", term, ok, len(hits), id)
				}
			}
			// Only the skipped publisher's prompt is missing. A failed commit
			// instead needs both prompts absent from the last refresh.
			want := map[string]int64{"skipped": 1, "failed": 2}[order]
			if n := decodes.Load(); n != want {
				t.Errorf("two refreshes of three sessions reloaded %d metadata files, want %d", n, want)
			}
		})
	}
}

func TestFTSDoesNotJoinOldMatchesToARenamedRow(t *testing.T) {
	for _, path := range []string{"search", "admission", "candidates"} {
		t.Run(path, func(t *testing.T) {
			idx, id := searchContractIndex(t, hubtest.SessionID(t), "")
			meta := schema.SessionMeta{ID: id, Name: "старый", Revision: 2, UpdatedAt: time.Unix(1_700_000_100, 0)}
			idx.UpdateMeta(id, meta)
			old := meta.Name
			// Pin the query to its original WAL snapshot, then commit a rename
			// on the normal writer before the caller assembles the matches.
			open := idx.openDB
			idx.openDB = func(driver, dsn string) (*sql.DB, error) {
				idx.openDB = open
				db, err := open(driver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				if _, err := db.ExecContext(t.Context(), `BEGIN`); err != nil {
					t.Fatal(err)
				}
				var found string
				if err := db.QueryRowContext(t.Context(), `SELECT id FROM past_sessions_fts WHERE past_sessions_fts MATCH ?`, old).Scan(&found); err != nil || found != id {
					t.Fatalf("original match = %q, err = %v", found, err)
				}
				meta.Name = "новый"
				meta.Revision++
				idx.UpdateMeta(id, meta)
				return db, nil
			}
			var hits int
			switch path {
			case "search":
				hits = len(idx.Search(old, 1, 0))
			case "admission":
				hits = len(idx.SearchAdmitted(old, 1, nil))
			case "candidates":
				hits = len(idx.MatchIDs([]string{id}, old))
			}
			if hits != 0 {
				t.Errorf("old name matched %d renamed rows", hits)
			}
			if err := idx.Close(); err != nil {
				t.Fatal(err)
			}
			if results, ok := idx.searchFTS(meta.Name); meta.Name == old || !ok || !containsEntryID(results, id) {
				t.Fatal("rename did not immediately publish the new name")
			}
		})
	}
}

// A repair rebuild with no mirrored row to reuse must recover the full prompt
// from the session's meta and keep the mirror complete.
func TestFTSRepairReadsTheNewestPrompt(t *testing.T) {
	prompt := strings.Repeat("filler words before the interesting part ", 40) + "needle-beyond-prefix"
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "repair")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	changed := strings.Repeat("filler words before the interesting part ", 40) + "needle-after-repair"
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: changed,
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
	})
	idx.mu.Lock()
	idx.fts = false
	idx.mu.Unlock()
	// Drop the mirrored row: with no stored text to reuse, the repair has to
	// decode the meta that the post-scan write changed.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open mirror: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM past_sessions_fts`); err != nil { //nolint:noctx
		_ = db.Close()
		t.Fatalf("clear mirror row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close mirror: %v", err)
	}
	if !containsEntryID(idx.Search("needle-after-repair", 10, 0), id) {
		t.Fatal("repair did not read the prompt saved after the last scan")
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != changed {
		t.Fatalf("repair rewrote the mirrored prompt to %q, want the newest %d-byte prompt", got, len(changed))
	}
}

// A mid-process repair has no fresh scan text for the row: a compaction can
// rewrite the prompt after the last scan, leaving the mirror's stored copy
// behind. The repair must re-read the metadata rather than trust that copy, or
// text the compaction removed stays searchable after the repair.
func TestFTSRepairRereadsTheMetadataInsteadOfTheMirror(t *testing.T) {
	header := strings.Repeat("filler words before the interesting part ", 40)
	prompt := header + "старыйщвост"
	changed := header + "новыйщвост"
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "repair-reread")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: changed,
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
	})
	previous := loadSessionMetaForRebuild
	var rereads atomic.Int32
	loadSessionMetaForRebuild = func(stateDir, sessionID string) (schema.SessionMeta, error) {
		rereads.Add(1)
		return previous(stateDir, sessionID)
	}
	t.Cleanup(func() { loadSessionMetaForRebuild = previous })
	idx.mu.Lock()
	idx.fts = false
	idx.mu.Unlock()
	if results := idx.Search("новыйщвост", 10, 0); !containsEntryID(results, id) {
		t.Fatal("repair kept the mirror's stored text; the newest prompt is not searchable")
	}
	if results := idx.Search("старыйщвост", 10, 0); containsEntryID(results, id) {
		t.Fatal("repair still serves text the compaction removed")
	}
	if got := rereads.Load(); got == 0 {
		t.Fatal("repair did not re-read the session metadata it no longer trusts")
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != changed {
		t.Fatalf("mirror prompt = %q, want the reread prompt", got)
	}
}

// A publish that fails after the scan decoded a compacted prompt must not leave
// the pre-compaction text in the mirror through the repair that follows: the
// repair has no fresh scan text for the row and must re-read its metadata.
func TestFTSRepairAfterAFailedPublishReadsTheNewestPrompt(t *testing.T) {
	header := strings.Repeat("filler words before the interesting part ", 40)
	prompt := header + "прежнийщвост"
	changed := header + "свежийщвост"
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "repair-failed-publish")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: changed,
		UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
	})
	// Break the next publish, then rebuild over the rewritten meta: the write
	// loses its SQLite handle, publishFTS drops the baseline and marks the
	// mirror stale.
	origOpen := idx.openDB
	idx.mu.Lock()
	idx.openDB = func(_, _ string) (*sql.DB, error) { return nil, errors.New("db unavailable") }
	idx.mu.Unlock()
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	idx.mu.Lock()
	idx.openDB = origOpen
	markedStale := !idx.fts
	idx.mu.Unlock()
	if !markedStale {
		t.Fatal("a failed publish left the mirror healthy; the repair gate cannot see the loss")
	}
	if results := idx.Search("свежийщвост", 10, 0); !containsEntryID(results, id) {
		t.Fatal("repair reused the mirror's stale text after a failed publish")
	}
	if results := idx.Search("прежнийщвост", 10, 0); containsEntryID(results, id) {
		t.Fatal("search still answers text the failed publish should have replaced")
	}
}

// A startup rebuild publishes the full prompt its own scan decoded. MetaFor is
// the repair path's reread, so the loader it uses reports a different prompt:
// a startup that selected repair mode, or a writer that read metadata itself,
// would publish text the scan never saw. The prompt runs past the row's title
// projection, so the mirror keeps searching text the roster does not show.
func TestFTSRebuildPublishesTheScannedPromptWithoutMetaFor(t *testing.T) {
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "startup")
	prompt := strings.Repeat("filler words before the interesting part ", 40) + "needle-beyond-prefix"
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	var rereads atomic.Int32
	restore := SetSessionMetaLoaderForTest(func(_, sessionID string) (schema.SessionMeta, error) {
		rereads.Add(1)
		return schema.SessionMeta{ID: sessionID, OriginalPrompt: "prompt-from-a-second-decode"}, nil
	})
	t.Cleanup(restore)
	previousScanLoad := loadSessionMetaForRebuild
	var scanLoads atomic.Int32
	loadSessionMetaForRebuild = func(stateDir, sessionID string) (schema.SessionMeta, error) {
		scanLoads.Add(1)
		return previousScanLoad(stateDir, sessionID)
	}
	t.Cleanup(func() { loadSessionMetaForRebuild = previousScanLoad })
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got := scanLoads.Load(); got != 1 {
		t.Fatalf("startup decoded the session %d times, want 1 (the scan's own read; the feed must not decode again)", got)
	}
	if got := rereads.Load(); got != 0 {
		t.Fatalf("startup rebuild read %d prompts through MetaFor, want 0 (the scan already decoded the prompt)", got)
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != prompt {
		t.Fatalf("mirror prompt = %q, want the %d-byte prompt the startup scan decoded", got, len(prompt))
	}
}

// The resident scan answers every query the mirror cannot tokenize, so it must
// fold text the same way the mirror does: a short query still finds an accented
// title, and a decomposed syllable stays distinct from a longer one that
// contains it byte for byte.
func TestSearchFoldsTheResidentFallback(t *testing.T) {
	t.Run("short query and accented title", func(t *testing.T) {
		id := hubtest.SessionID(t)
		root := t.TempDir()
		project := hubtest.ProjectDir(t, root, "fold")
		writeMeta(t, project, schema.SessionMeta{
			ID: id, Name: "Réconciliation", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		})
		idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if results := idx.Search("re", 10, 0); !containsEntryID(results, id) {
			t.Fatal("a short query did not find an accented title")
		}
	})

	t.Run("decomposed hangul stays distinct", func(t *testing.T) {
		root := t.TempDir()
		project := hubtest.ProjectDir(t, root, "fold")
		doctor := hubtest.SessionID(t)
		costume := hubtest.SessionID(t)
		writeMeta(t, project, schema.SessionMeta{
			ID: doctor, OriginalPrompt: norm.NFD.String("의사"), UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		})
		writeMeta(t, project, schema.SessionMeta{
			ID: costume, OriginalPrompt: norm.NFD.String("의상"), UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
		})
		idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		results := idx.Search(norm.NFD.String("의사"), 10, 0)
		if !containsEntryID(results, doctor) {
			t.Fatal("the decomposed query did not find its own session")
		}
		if containsEntryID(results, costume) {
			t.Fatal("a decomposed 의사 matched 의상")
		}
	})

	t.Run("mixed short and long terms", func(t *testing.T) {
		id := hubtest.SessionID(t)
		root := t.TempDir()
		project := hubtest.ProjectDir(t, root, "fold")
		writeMeta(t, project, schema.SessionMeta{
			ID: id, Name: "UI rendering flicker", OriginalPrompt: "settle the accounts",
			UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		})
		idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if results := idx.Search("ui flicker", 10, 0); !containsEntryID(results, id) {
			t.Fatal("a short and a long term did not both match")
		}
		if results := idx.Search("ui-flicker", 10, 0); !containsEntryID(results, id) {
			t.Fatal("a hyphenated short and long term did not both match")
		}
		if results := idx.Search("UI - flicker", 10, 0); !containsEntryID(results, id) {
			t.Fatal("a standalone hyphen between words did not match")
		}
		if results := idx.Search("UI, settings", 10, 0); containsEntryID(results, id) {
			t.Fatal("a comma-separated term matched text that only holds its first word")
		}
		// The missing term is Cyrillic, so a generated base62 session ID can
		// never supply it and this assertion cannot depend on the ID.
		if results := idx.Search("ui щщщ", 10, 0); containsEntryID(results, id) {
			t.Fatal("a missing term still matched")
		}
	})

	t.Run("mark-only query", func(t *testing.T) {
		id := hubtest.SessionID(t)
		root := t.TempDir()
		project := hubtest.ProjectDir(t, root, "emoji")
		writeMeta(t, project, schema.SessionMeta{
			ID: id, Name: "☀️ Solar notes", OriginalPrompt: "warm light",
			UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		})
		idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if results := idx.Search("☀️", 10, 0); !containsEntryID(results, id) {
			t.Fatal("an emoji did not find the row it appears in")
		}
		if results := idx.Search("❤️‍🔥", 10, 0); containsEntryID(results, id) {
			t.Fatal("a variation selector matched a different emoji")
		}
	})

	t.Run("comma-separated words", func(t *testing.T) {
		id := hubtest.SessionID(t)
		root := t.TempDir()
		project := hubtest.ProjectDir(t, root, "comma")
		writeMeta(t, project, schema.SessionMeta{
			ID: id, Name: "UI settings", OriginalPrompt: "adjust the toggles",
			UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		})
		idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if results := idx.Search("UI, settings", 10, 0); !containsEntryID(results, id) {
			t.Fatal("a comma between words did not stay a word boundary")
		}
	})
}

// A Find probe decodes the row it later folds in. The mirror must publish that
// row's text rather than read the file again: a meta that changed between probe
// and publish would otherwise put text in the mirror that the installed row does
// not contain, and the two search paths would disagree.
func TestFTSMirrorPublishesTheFoldedRowText(t *testing.T) {
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "folded")
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: "probe body первый-щвост", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx.afterFindProbe = func() {
		writeMeta(t, project, schema.SessionMeta{
			ID: id, OriginalPrompt: "probe body второй-щвост",
			UpdatedAt: time.Unix(1_700_000_100, 0).UTC(), Revision: 1,
		})
	}
	defer func() { idx.afterFindProbe = nil }()
	if _, ok := idx.Find(id); !ok {
		t.Fatal("Find did not fold the probed session")
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != "probe body первый-щвост" {
		t.Fatalf("mirror prompt = %q, want the text the fold installed", got)
	}
	if results := idx.Search("второй-щвост", 10, 0); containsEntryID(results, id) {
		t.Fatal("the mirror answered text the installed row does not contain")
	}
}

// A mirror an earlier build created with the old tokenizer is replaced on the
// first write, so an upgraded install gets substring search without a manual
// step.
func TestFTSMirrorReplacesAForeignTokenizer(t *testing.T) {
	legacyDDLs := map[string]string{
		"unicode61": `CREATE VIRTUAL TABLE past_sessions_fts USING fts5(
id, name, original_prompt, working_dir, state_dir UNINDEXED, sort_rank UNINDEXED,
tokenize='unicode61 remove_diacritics 2')`,
		"trigram-without-diacritics": `CREATE VIRTUAL TABLE past_sessions_fts USING fts5(
id, name, original_prompt, working_dir, state_dir UNINDEXED, sort_rank UNINDEXED,
tokenize='trigram')`,
	}
	for name, ddl := range legacyDDLs {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			project := hubtest.ProjectDir(t, root, "foreign")
			id := hubtest.SessionID(t)
			writeMeta(t, project, schema.SessionMeta{
				ID: id, OriginalPrompt: "Réconciliation of authorization records", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
			})
			dbPath := filepath.Join(t.TempDir(), "index.db")
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatalf("open legacy mirror: %v", err)
			}
			if _, err := db.Exec(ddl); err != nil { //nolint:noctx
				_ = db.Close()
				t.Fatalf("create legacy mirror: %v", err)
			}
			if _, err := db.Exec(`INSERT INTO past_sessions_fts(id, name, original_prompt, working_dir, state_dir, sort_rank) VALUES (?, '', '', '', '', 0)`, id); err != nil { //nolint:noctx
				_ = db.Close()
				t.Fatalf("seed legacy mirror: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close legacy mirror: %v", err)
			}
			idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
			if _, err := idx.RebuildContext(context.Background()); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			results, ok := idx.searchFTS("reconciliation")
			if !ok || !containsEntryID(results, id) {
				t.Fatalf("legacy mirror was not replaced (ok=%v results=%d)", ok, len(results))
			}
			if results, ok := idx.searchFTS("thor"); !ok || !containsEntryID(results, id) {
				t.Fatalf("rebuilt mirror does not substring-match (ok=%v results=%d)", ok, len(results))
			}
		})
	}
}
