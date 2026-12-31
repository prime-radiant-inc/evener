package hub

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/llm"
)

func TestIdleSelectedPagesAndSearch(t *testing.T) {
	const query = "orchard"
	cfg, entry, path := seedIndexedPastSessionWithSystemPrompt(t, strings.Repeat("a", 128<<10),
		schema.NewTurn(schema.TurnUserInput, llm.User(query+" apple")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(query+" pear")))
	id := entry.Row().ID
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	search, err := hubcore.OpenMessageSearch(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, search)
	repairs := 0
	search.SetRepairAsker(func(path, build string) {
		repairs++
		if err := repairTranscriptIndex(path, build); err != nil {
			t.Fatal(err)
		}
	})
	no := false
	selection := appwire.ThreadContentParams{IncludeSystemMessages: &no}
	read := appwire.ThreadReadParams{ThreadContentParams: selection, Ref: "local:" + id, IncludeTurns: true, ItemLimit: 1}
	page := appwire.ThreadTurnsListParams{ThreadContentParams: selection, Ref: read.Ref, ItemLimit: 1}
	router := newHubAppServer(cfg, appsource.NewRegistry()).Router()
	backfill := func() (appwire.ThreadTurnsListResponse, error) {
		return dispatchAppwire[appwire.ThreadTurnsListResponse](t.Context(), t, router, appwire.MethodThreadTurnsList, mustPagingJSON(t, page))
	}
	var held *appwire.SnapshotIdentity
	var plain [2]appwire.ThreadItem
	check := func(wantRepairs int) {
		t.Helper()
		// The first refresh can refuse a stale sidecar and ask for repair.
		for range 2 {
			failures, err := search.Refresh(t.Context(), []hubcore.MessageSearchSession{{ID: id, TranscriptPath: path}})
			if err != nil || len(failures) != 0 {
				t.Fatalf("refresh: %v, %v", failures, err)
			}
		}
		if repairs != wantRepairs {
			t.Fatalf("got %d sidecar repairs, want %d", repairs, wantRepairs)
		}
		if held != nil {
			_, err := backfill()
			assertHubStaleCursor(t, "older page after replacement", err)
		}
		latest, err := dispatchAppwire[appwire.ThreadReadResponse](t.Context(), t, router, appwire.MethodThreadRead, mustPagingJSON(t, read))
		if err != nil || latest.Snapshot == nil || latest.OlderCursor == "" {
			t.Fatalf("latest selected page: %v", err)
		}
		if held != nil && (held.Incarnation == latest.Snapshot.Incarnation || held.Length != latest.Snapshot.Length) {
			t.Fatal("replacement must rebuild with the same logical length and a new incarnation")
		}
		held = latest.Snapshot
		page.Cursor = latest.OlderCursor
		older, err := backfill()
		if err != nil || older.Snapshot == nil || *older.Snapshot != *held {
			t.Fatalf("selected backfill: %v", err)
		}
		matches, err := search.Match(t.Context(), query, 10)
		hits := matches[id].Hits
		if err != nil || len(hits) != 2 {
			t.Fatalf("search: %d hits: %v", len(hits), err)
		}
		for i, turns := range [][]appwire.Turn{latest.Thread.Turns, older.Data} {
			items := flattenTestItems(turns)
			if len(items) != 1 || items[0].Position == nil || items[0].TranscriptKey != hits[i].TranscriptKey || *items[0].Position != hits[i].Position {
				t.Fatalf("page %d and its search hit disagree", i)
			}
			if wantRepairs == 0 {
				plain[i] = items[0]
			} else if items[0].Text != plain[i].Text || items[0].TranscriptKey != plain[i].TranscriptKey || *items[0].Position != *plain[i].Position {
				t.Fatalf("page %d changed across replacement", i)
			}
		}
	}
	check(0)
	transcripttest.Archive(t, path)
	cold, err := os.Stat(path)
	if err != nil || cold.Size() >= held.Length {
		t.Fatalf("expected a smaller archive: %v", err)
	}
	check(1)
	if info, err := os.Stat(path); err != nil || !os.SameFile(cold, info) {
		t.Fatalf("read replaced archive: %v", err)
	}
	appendTranscriptEntries(t, path)
	check(2)
}

func TestIdleArchiveSearchDamage(t *testing.T) {
	const query = "orchard"
	id := hubtest.SessionID(t)
	path, plain := transcripttest.SeedIdle(t, t.TempDir(), id,
		schema.NewTurn(schema.TurnUserInput, llm.User(query)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", 8192))))
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(good)
	damaged[len(damaged)-1] ^= 1
	search, err := hubcore.OpenMessageSearch(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeOnCleanup(t, search)
	search.SetRepairAsker(func(path, build string) {
		if err := repairTranscriptIndex(path, build); err != nil {
			t.Fatal(err)
		}
	})
	refresh := func(want error) {
		t.Helper()
		failures, err := search.Refresh(t.Context(), []hubcore.MessageSearchSession{{ID: id, TranscriptPath: path}})
		if err != nil || (want == nil && len(failures) != 0) || (want != nil && (len(failures) != 1 || failures[0].SessionID != id || !errors.Is(failures[0].Err, want))) {
			t.Errorf("refresh: %v, %v, want %v", failures, err, want)
		}
	}
	checkHits := func(term string, want int) {
		t.Helper()
		matches, err := search.Match(t.Context(), term, 10)
		if err != nil || len(matches[id].Hits) != want {
			t.Errorf("search hits for %q: %d, want %d: %v", term, len(matches[id].Hits), want, err)
		}
	}
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	refresh(transcript.ErrArchiveRead)
	refresh(transcript.ErrArchiveRead)
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	refresh(nil)
	refresh(nil)
	checkHits(query, 1)
	// Even with a warm sidecar, failure must preserve the last good hits.
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	refresh(transcript.ErrArchiveRead)
	checkHits(query, 1)
	// A valid archive can contain a header that is not v2 JSONL.
	transcripttest.OverwriteArchive(t, path, []byte("\n"))
	for range 2 {
		refresh(transcript.ErrArchiveRead)
		checkHits(query, 1)
	}
	// The four magic bytes identify a truncated archive even without its header.
	if err := os.Truncate(path, 4); err != nil {
		t.Fatal(err)
	}
	refresh(transcript.ErrArchiveRead)
	checkHits(query, 1)
	// A valid backup can share the original inode, length and final page.
	transcripttest.OverwriteArchive(t, path, bytes.Replace(plain, []byte(query), []byte("meadows"), 1))
	refresh(nil)
	refresh(nil)
	checkHits(query, 0)
	checkHits("meadows", 1)
	// An empty rewrite has no archive signature and clears the recovered hit.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		refresh(nil)
		checkHits("meadows", 0)
	}
}
