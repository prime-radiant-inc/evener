package hubcore

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// beyondTitlePrefix is a prompt whose distinguishing text sits well past the
// resident title projection, so only the full text stored in the FTS mirror can
// answer a search for it.
func beyondTitlePrefix() string {
	return strings.Repeat("filler words before the interesting part ", 40) + "needle-beyond-prefix"
}

// searchContractIndex writes one session under a fresh projects root and
// returns a rebuilt FTS-backed index and the session id.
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
	if _, err := idx.Rebuild(); err != nil {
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
	if err := db.QueryRow(`SELECT original_prompt FROM past_sessions_fts WHERE id = ?`, id).Scan(&prompt); err != nil {
		t.Fatalf("read mirrored prompt for %s: %v", id, err)
	}
	return prompt
}

// ftsQuery renders every word as a quoted trigram phrase: FTS5's trigram
// tokenizer indexes each 3-rune sequence, so a phrase finds its text as a
// substring anywhere in a field. A word shorter than a trigram has no token at
// all; the query must then leave the whole search to the resident-row scan
// instead of silently dropping that word from an AND.
func TestPastFTSQueryRendersWordsAsTrigramPhrases(t *testing.T) {
	cases := []struct {
		query string
		want  string
	}{
		{"foo", `"foo"`},
		{"Foo Bar", `"foo" AND "bar"`},
		{"auth-service", `"auth" AND "service"`},
		{" ui quick", ""},
		{"ui", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := pastFTSQuery(tc.query); got != tc.want {
			t.Errorf("pastFTSQuery(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}

// The trigram mirror matches a substring inside a word: "thor" finds
// "authorization", where the token-prefix query this replaced could not. This
// goes through searchFTS directly so the assertion cannot be satisfied by the
// resident-row fallback.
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

// The mirror folds Latin diacritics the way the unicode61 tokenizer did, so a
// saved title keeps its accent while a plain-ASCII search still finds it.
func TestFTSFoldsDiacritics(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "diacritics")
	id := "02wMz5Txv1C3Hut0M8GCeG"
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "Réconciliation", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	results, ok := idx.searchFTS("reconciliation")
	if !ok {
		t.Fatal("FTS unavailable for a diacritic query")
	}
	if !containsEntryID(results, id) {
		t.Fatalf("FTS did not fold the diacritic in %q (results: %d)", "Réconciliation", len(results))
	}
	if !containsEntryID(idx.Search("reconciliation", 10, 0), id) {
		t.Error("Search did not fold the diacritic in a saved title")
	}
}

// A query word shorter than a trigram stays with the resident fields, so their
// comparison must fold Latin diacritics the way the mirror does: "re" has to
// find "Réconciliation" in the title.
func TestShortResidentQueryFoldsDiacritics(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "short-fold")
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "Réconciliation", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !containsEntryID(idx.Search("re", 10, 0), id) {
		t.Error("Search did not fold the diacritic for a short query")
	}
	admitted := idx.SearchAdmitted("re", 10, func(PastEntry) bool { return true })
	if !containsEntryID(admitted, id) {
		t.Error("SearchAdmitted did not fold the diacritic for a short query")
	}
	if !idx.MatchIDs([]string{id}, "re")[id] {
		t.Error("MatchIDs did not fold the diacritic for a short query")
	}
}

// Combining marks belong to the letter they modify, so a Thai word is one
// query token, not fragments too short for the trigram mirror. Splitting at the
// marks would leave a word beyond the title prefix unreachable.
func TestFTSFindsACombiningMarkWordBeyondTheTitlePrefix(t *testing.T) {
	prompt := strings.Repeat("prefix words ", 20) + "ตั้งค่า"
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "thai")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !containsEntryID(idx.Search("ตั้งค่า", 10, 0), id) {
		t.Error("Search did not reach a combining-mark word beyond the title prefix")
	}
	admitted := idx.SearchAdmitted("ตั้งค่า", 10, func(PastEntry) bool { return true })
	if !containsEntryID(admitted, id) {
		t.Error("SearchAdmitted did not reach a combining-mark word beyond the title prefix")
	}
	if !idx.MatchIDs([]string{id}, "ตั้งค่า")[id] {
		t.Error("MatchIDs did not reach a combining-mark word beyond the title prefix")
	}
}

// Devanagari vowel signs are spacing marks, and they still belong to the word:
// a Hindi word must reach the mirror as one token, not one-rune fragments.
func TestFTSFindsASpacingMarkWordBeyondTheTitlePrefix(t *testing.T) {
	prompt := strings.Repeat("prefix words ", 20) + "किताब"
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "hindi")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !containsEntryID(idx.Search("किताब", 10, 0), id) {
		t.Error("Search did not reach a spacing-mark word beyond the title prefix")
	}
	admitted := idx.SearchAdmitted("किताब", 10, func(PastEntry) bool { return true })
	if !containsEntryID(admitted, id) {
		t.Error("SearchAdmitted did not reach a spacing-mark word beyond the title prefix")
	}
	if !idx.MatchIDs([]string{id}, "किताब")[id] {
		t.Error("MatchIDs did not reach a spacing-mark word beyond the title prefix")
	}
}

// Folding strips combining marks only after Latin letters: in kana they
// distinguish letters, so stripping them would make パン match ハンバーガー.
func TestShortResidentQueryKeepsNonLatinMarks(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "kana")
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "ハンバーガー", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got := idx.Search("パン", 10, 0); len(got) != 0 {
		t.Fatalf("a kana mark was stripped: %q matched %d rows", "パン", len(got))
	}
	if !containsEntryID(idx.Search("ハン", 10, 0), id) {
		t.Error("the resident fallback stopped matching the unmarked kana")
	}
}

// Folded text is recomposed before comparison: NFD leaves Hangul syllables
// decomposed, so the two-rune query 의사 would otherwise match a prefix of
// 의상.
func TestShortResidentQueryKeepsHangulSyllablesWhole(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "hangul")
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "의상 디자인", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got := idx.Search("의사", 10, 0); len(got) != 0 {
		t.Fatalf("a partial syllable matched: %q returned %d rows", "의사", len(got))
	}
	if !containsEntryID(idx.Search("의상", 10, 0), id) {
		t.Error("the resident fallback stopped matching the whole syllable")
	}
}

// Compaction can rewrite OriginalPrompt while the 200-rune title prefix stays
// identical, so a scan that decoded the new text must refresh the mirror row
// even though the row projection did not change.
func TestFTSDeltaRefreshesAPromptBeyondAnUnchangedPrefix(t *testing.T) {
	header := strings.Repeat("header ", 40)
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "refresh")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "first-tail", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("first Rebuild: %v", err)
	}
	if !containsEntryID(idx.Search("first-tail", 10, 0), id) {
		t.Fatal("setup: the first prompt never reached the mirror")
	}
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "second-tail", UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("second Rebuild: %v", err)
	}
	if !containsEntryID(idx.Search("second-tail", 10, 0), id) {
		t.Error("the mirror kept the prompt from before the rewrite")
	}
	if containsEntryID(idx.Search("first-tail", 10, 0), id) {
		t.Error("the mirror still answers text that was removed from the prompt")
	}
}

// A query made only of characters the word splitter discards yields no words,
// but the trigram mirror still indexes those characters. Three or more of them
// go to the mirror as an escaped literal so prompt text beyond the title
// prefix stays reachable; one or two keep the resident fallback.
func TestFTSMatchesAPunctuationOnlyQueryBeyondTheTitlePrefix(t *testing.T) {
	prompt := strings.Repeat("filler words before the interesting part ", 40) + ` !== "quoted"`
	idx, id := searchContractIndex(t, hubtest.SessionID(t), prompt)

	for _, q := range []string{"!=="} {
		results, ok := idx.searchFTS(q)
		if !ok {
			t.Fatalf("FTS unavailable for punctuation-only query %q", q)
		}
		if !containsEntryID(results, id) {
			t.Errorf("FTS did not find punctuation-only query %q in the prompt (results: %d)", q, len(results))
		}
	}
	if !containsEntryID(idx.Search("!==", 10, 0), id) {
		t.Error("Search did not find a punctuation-only query in the prompt")
	}
	if containsEntryID(idx.Search("!=", 10, 0), id) {
		t.Error("a two-rune punctuation query reached prompt text past the resident title")
	}
}

// Search reaches a prompt whose only evidence sits beyond the resident title
// projection: the row keeps the title, the mirror keeps the whole prompt.
func TestSearchFindsAPromptBeyondTheRetainedTitlePrefix(t *testing.T) {
	prompt := beyondTitlePrefix()
	id := hubtest.SessionID(t)
	idx, _ := searchContractIndex(t, id, prompt)

	entry, ok := idx.Find(id)
	if !ok {
		t.Fatal("indexed session missing")
	}
	row := entry.Row()
	if strings.Contains(row.PromptPrefix, "needle-beyond-prefix") {
		t.Fatalf("resident row retained text beyond the title projection: %q", row.PromptPrefix)
	}
	if got, want := len([]rune(row.PromptPrefix)), maxTitleRunes; got > want {
		t.Fatalf("resident prompt prefix is %d runes, want at most the %d-rune title cap", got, want)
	}
	if !containsEntryID(idx.Search("needle", 10, 0), id) {
		t.Fatal("Search did not find the prompt text the mirror holds beyond the resident title")
	}
}

// A word shorter than a trigram cannot be matched by the mirror, so the whole
// search falls back to the resident fields. Prompt text past the title
// projection is then not searched; the title itself, the name, the id and the
// working directory still are.
func TestShortSearchWordSearchesResidentFieldsOnly(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "short")
	deepID := "02wMz5Txv1C3Hut0M8GCeB"
	namedID := "02wMz5Txv1C3Hut0M8GCeC"
	base := time.Unix(1_700_000_000, 0).UTC()
	writeMeta(t, project, schema.SessionMeta{
		ID: deepID, OriginalPrompt: strings.Repeat("filler words ", 40) + "zz", UpdatedAt: base,
	})
	writeMeta(t, project, schema.SessionMeta{
		ID: namedID, Name: "zz named session", UpdatedAt: base.Add(time.Minute),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	got := idx.Search("zz", 10, 0)
	if containsEntryID(got, deepID) {
		t.Fatal("a two-rune search found prompt text past the resident title projection")
	}
	if !containsEntryID(got, namedID) {
		t.Fatal("a two-rune search did not find the resident name that contains it")
	}
}

// A query word shorter than a trigram leaves the whole search to the resident
// fields, and that fallback still answers a multi-word query in any order: every
// query word must appear somewhere in the retained fields. Search, SearchAdmitted
// and MatchIDs share the fallback, so all three answer the same way.
func TestShortSearchWordMatchesEveryTermAcrossResidentFields(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "short-multi")
	id := "02wMz5Txv1C3Hut0M8GCeD"
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "Settings for UI", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	for _, q := range []string{"ui settings", "UI, settings", "UI,settings"} {
		foundBy := map[string]bool{
			"Search":         containsEntryID(idx.Search(q, 10, 0), id),
			"SearchAdmitted": containsEntryID(idx.SearchAdmitted(q, 10, nil), id),
			"MatchIDs":       idx.MatchIDs([]string{id}, q)[id],
		}
		for name, found := range foundBy {
			if !found {
				t.Errorf("%s did not match every word of short-word query %q across the resident fields", name, q)
			}
		}
	}
	if containsEntryID(idx.Search("ui absent", 10, 0), id) {
		t.Error("a short-word search matched a session missing one of its words")
	}
	if idx.MatchIDs([]string{id}, "ui absent")[id] {
		t.Error("MatchIDs matched a session missing one of the query's words")
	}
}

// A successful mirror answer is authoritative on every path, not just Search:
// SearchAdmitted and MatchIDs return exactly the mirror's rows instead of
// re-matching the resident fields. A decomposed name and a composed query
// separate the two matchers, because the trigram mirror indexes the raw text
// while the resident matcher recomposes it.
func TestSuccessfulFTSAnswerIsAuthoritativeOnEveryPath(t *testing.T) {
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "authoritative")
	id := hubtest.SessionID(t)
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: norm.NFD.String("의사들 선생님"), UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	query := norm.NFC.String("의사들")
	if got := idx.Search(query, 10, 0); len(got) != 0 {
		t.Fatalf("Search returned %d rows, want the mirror's answer to be authoritative", len(got))
	}
	if got := idx.SearchAdmitted(query, 10, nil); len(got) != 0 {
		t.Errorf("SearchAdmitted added %d resident-only rows after a successful mirror answer", len(got))
	}
	if idx.MatchIDs([]string{id}, query)[id] {
		t.Error("MatchIDs added a resident-only match after a successful mirror answer")
	}
}

// The resident row keeps exactly the title projection of the first prompt and
// nothing more: the title is unchanged, the stored row is bounded, and no
// stored entry carries the transient decode that fed the mirror.
func TestPastRowRetainsOnlyTheTitleProjectionOfThePrompt(t *testing.T) {
	prompts := []string{
		"short prompt",
		strings.Repeat("a", maxTitleRunes),
		strings.Repeat("b", maxTitleRunes+1),
		strings.Repeat("界", maxTitleRunes+40),
		"first line title\nsecond line body",
		beyondTitlePrefix(),
	}
	for _, prompt := range prompts {
		meta := schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeB", OriginalPrompt: prompt}
		row := rowFromMeta(meta)
		if got, want := row.PromptPrefix, truncateTitle(strings.TrimSpace(prompt)); got != want {
			t.Errorf("row prefix for %d-byte prompt = %q, want the title projection %q", len(prompt), got, want)
		}
		if got, want := nodeTitle(row.Meta(), nodeKind(meta)), nodeTitle(meta, nodeKind(meta)); got != want {
			t.Errorf("row title for %d-byte prompt = %q, want the full meta's title %q", len(prompt), got, want)
		}
	}

	rowType := reflect.TypeFor[PastRow]()
	if _, ok := rowType.FieldByName("OriginalPrompt"); ok {
		t.Fatal("PastRow still carries OriginalPrompt: the full prompt must live only in the mirror and meta.json")
	}
	if _, ok := rowType.FieldByName("PromptPrefix"); !ok {
		t.Fatal("PastRow lacks PromptPrefix: a prompt-titled session would need a detail load to render")
	}

	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "retained")
	const sessions = 30
	base := time.Unix(1_700_000_000, 0).UTC()
	long := strings.Repeat("prompt mass ", 300)
	for n := range sessions {
		writeMeta(t, project, schema.SessionMeta{
			ID: hubtest.SessionID(t), OriginalPrompt: long, UpdatedAt: base.Add(time.Duration(n) * time.Minute),
		})
	}
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	titleBytes := len(truncateTitle(strings.TrimSpace(long)))
	if _, ok := reflect.TypeFor[PastEntry]().FieldByName("prompt"); ok {
		t.Fatal("PastEntry carries a prompt field: staged prompt text must travel beside the entry, never inside it")
	}
	retained := 0
	for _, entry := range idx.All() {
		retained += len(entry.Row().PromptPrefix)
	}
	if limit := sessions * titleBytes; retained > limit {
		t.Fatalf("resident prompt prefixes hold %d bytes for %d sessions, want at most %d (one title projection each)", retained, sessions, limit)
	}
	if retained == 0 {
		t.Fatal("no prompt title was retained: prompt-titled sessions would fall back to their ids")
	}
	t.Logf("resident prompt bytes: %d for %d sessions (%d per session) against %d bytes of prompt text",
		retained, sessions, retained/sessions, sessions*len(long))
}

// A repair rebuild has no fresh decode for unchanged sessions, so it must keep
// the full prompt already in the mirror instead of rewriting it from the
// resident title prefix.
func TestFTSRepairKeepsTheFullMirroredPrompt(t *testing.T) {
	prompt := beyondTitlePrefix()
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "repair")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != prompt {
		t.Fatalf("mirror prompt = %q, want the full %d-byte prompt", got, len(prompt))
	}

	// Force the repair path Search takes for a stale mirror: a publish with no
	// fresh decode, so the rebuild must keep the text the mirror already holds.
	idx.mu.Lock()
	idx.fts = false
	idx.mu.Unlock()
	if !containsEntryID(idx.Search("needle", 10, 0), id) {
		t.Fatal("repair lost the beyond-title prompt")
	}
	if got := ftsStoredPrompt(t, dbPath, id); got != prompt {
		t.Fatalf("repair rebuild rewrote the mirrored prompt to %q, want the full %d-byte prompt", got, len(prompt))
	}
}

func containsEntryID(entries []PastEntry, id string) bool {
	for _, entry := range entries {
		if entry.Row().ID == id {
			return true
		}
	}
	return false
}

// A mirror an earlier build created with the old tokenizer is replaced on the
// first write, so an upgraded install gets substring search without a manual
// step, and the replacement rebuilds from the scan's own decode.
func TestFTSMirrorReplacesAForeignTokenizer(t *testing.T) {
	prompt := "authorization token refresh"
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "legacy")
	dbPath := filepath.Join(t.TempDir(), "index.db")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})

	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy index: %v", err)
	}
	if _, err := legacy.Exec(`CREATE VIRTUAL TABLE past_sessions_fts USING fts5(
id, name, original_prompt, working_dir, state_dir UNINDEXED, sort_rank UNINDEXED)`); err != nil {
		t.Fatalf("create legacy mirror: %v", err)
	}
	if _, err := legacy.Exec(`INSERT INTO past_sessions_fts(id, name, original_prompt, working_dir, state_dir, sort_rank) VALUES (?, '', ?, '', '', 0)`, id, prompt); err != nil {
		t.Fatalf("seed legacy mirror: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy index: %v", err)
	}

	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	results, ok := idx.searchFTS("thor")
	if !ok || !containsEntryID(results, id) {
		t.Fatalf("replaced mirror does not answer a substring query (ok=%v results=%d)", ok, len(results))
	}
}

// A trigram mirror built before diacritic folding must be replaced as well: the
// tokenizer clause changed, and keeping the old table would lose accented
// titles to a plain-ASCII search.
func TestFTSMirrorReplacesATrigramWithoutDiacriticFolding(t *testing.T) {
	id := "02wMz5Txv1C3Hut0M8GCeH"
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "legacy-trigram")
	dbPath := filepath.Join(t.TempDir(), "index.db")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, Name: "Réconciliation", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})

	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy index: %v", err)
	}
	if _, err := legacy.Exec(`CREATE VIRTUAL TABLE past_sessions_fts USING fts5(
id, name, original_prompt, working_dir, state_dir UNINDEXED, sort_rank UNINDEXED, tokenize='trigram')`); err != nil {
		t.Fatalf("create legacy mirror: %v", err)
	}
	if _, err := legacy.Exec(`INSERT INTO past_sessions_fts(id, name, original_prompt, working_dir, state_dir, sort_rank) VALUES (?, ?, '', '', '', 0)`, id, "Réconciliation"); err != nil {
		t.Fatalf("seed legacy mirror: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy index: %v", err)
	}

	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	results, ok := idx.searchFTS("reconciliation")
	if !ok || !containsEntryID(results, id) {
		t.Fatalf("unfolded trigram mirror was kept (ok=%v results=%d)", ok, len(results))
	}
}

// A publish that fails after a scan decoded a rewritten prompt must not lose
// that text: the scan memoized the meta's identity, so no later scan decodes it
// again and a repair publishing from the mirror's stored copy would pin the
// stale prompt.
func TestFTSRepairKeepsThePromptAFailedPublishRead(t *testing.T) {
	header := strings.Repeat("header words before the interesting part ", 10)
	id := hubtest.SessionID(t)
	root := t.TempDir()
	project := hubtest.ProjectDir(t, root, "failed-prompt")
	dbPath := filepath.Join(t.TempDir(), "index.db")
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "old-tail", UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	// Rewrite the prompt and break the db for the publish that reads it.
	origOpen := idx.openDB
	idx.mu.Lock()
	idx.openDB = func(_, _ string) (*sql.DB, error) { return nil, errors.New("db unavailable") }
	idx.mu.Unlock()
	writeMeta(t, project, schema.SessionMeta{
		ID: id, OriginalPrompt: header + "new-tail", UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild with failing db: %v", err)
	}
	idx.mu.Lock()
	idx.openDB = origOpen
	idx.mu.Unlock()

	if results := idx.Search("new-tail", 10, 0); !containsEntryID(results, id) {
		t.Error("the repair did not publish the prompt a failed publish read")
	}
	if results := idx.Search("old-tail", 10, 0); containsEntryID(results, id) {
		t.Error("the repair kept text that was removed from the prompt")
	}
}
