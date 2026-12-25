package hubcore

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// mirrorRowCount reports how many rows the search mirror holds. A mirror that
// has never been written has no FTS table, which reads as zero.
func mirrorRowCount(t *testing.T, dbPath string) int {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		t.Fatalf("open search mirror: %v", err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM past_sessions_fts_docsize`).Scan(&n); err != nil {
		return 0
	}
	return n
}

// searchTimeout bounds how long a read may take when the search mirror is being
// written: the resident rows are already in memory, so a read has nothing to
// wait for.
const searchTimeout = 5 * time.Second

// oneSearchableSession builds an index over a project holding one session whose
// name and prompt a search can find, and returns it with its mirror path.
func oneSearchableSession(t *testing.T) (*PastIndex, string) {
	t.Helper()
	root, _ := searchableRoot(t)
	dbPath := filepath.Join(root, ".evener", "index.db")
	return closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath)), dbPath
}

// searchableRoot lays out a project holding one session whose name and prompt a
// search can find, and returns the root an index globs under with that
// project's directory.
func searchableRoot(t *testing.T) (root, proj string) {
	t.Helper()
	root = t.TempDir()
	proj = filepath.Join(root, "projects", "project-x-0123456789")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatalf("create project dir: %v", err)
	}
	writeMeta(t, proj, schema.SessionMeta{
		ID:             "02wMz5Txv47YP64RR3B9YJ",
		Name:           "Launch Config Cheap Model",
		OriginalPrompt: "unrelated original prompt",
		UpdatedAt:      time.Now(),
	})
	return root, proj
}

// searchWithin runs one search and fails if it has not answered by
// searchTimeout. It reports the matched session IDs.
func searchWithin(t *testing.T, idx *PastIndex, query string) []string {
	t.Helper()
	done := make(chan []string, 1)
	go func() {
		ids := make([]string, 0, 1)
		for _, entry := range idx.Search(query, 50, 0) {
			ids = append(ids, entry.Row().ID)
		}
		done <- ids
	}()
	select {
	case ids := <-done:
		return ids
	case <-time.After(searchTimeout):
		t.Fatalf("Search(%q) did not answer in %s: a read waited behind a mirror write", query, searchTimeout)
		return nil
	}
}

// matchIDsWithin runs one search-side membership check and fails if it has not
// answered by searchTimeout.
func matchIDsWithin(t *testing.T, idx *PastIndex, ids []string, query string) map[string]bool {
	t.Helper()
	done := make(chan map[string]bool, 1)
	go func() { done <- idx.MatchIDs(ids, query) }()
	select {
	case matched := <-done:
		return matched
	case <-time.After(searchTimeout):
		t.Fatalf("MatchIDs(%q) did not answer in %s: a read waited behind a mirror write", query, searchTimeout)
		return nil
	}
}

// TestSearchDoesNotWaitBehindInFlightMirrorPublish pins the read path against a
// mirror write in flight. publishFTS marks the mirror stale and holds ftsMu for
// the whole write, which on a large index takes minutes; every read in that
// window must answer from the resident rows instead of queueing on the lock.
func TestSearchDoesNotWaitBehindInFlightMirrorPublish(t *testing.T) {
	idx, _ := oneSearchableSession(t)
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	// The state publishFTS leaves behind for the duration of its write: the
	// mirror is marked stale while its writer holds ftsMu.
	idx.mu.Lock()
	idx.fts = false
	idx.mu.Unlock()
	idx.ftsMu.Lock()
	defer idx.ftsMu.Unlock()

	ids := searchWithin(t, idx, "cheap model")
	if len(ids) != 1 || ids[0] != "02wMz5Txv47YP64RR3B9YJ" {
		t.Fatalf("Search cheap model while the mirror is being written: got %v", ids)
	}
}

// TestMatchIDsDuringWarmupDoesNotWaitForTheMirror pins the search-side lookup
// against the same window: a session saved after the startup scan is folded on
// the read path, so the check answers instead of queueing behind the mirror
// writer for the whole rewrite.
func TestMatchIDsDuringWarmupDoesNotWaitForTheMirror(t *testing.T) {
	root, proj := searchableRoot(t)
	dbPath := filepath.Join(root, ".evener", "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath))
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}
	const lateID = "02wMz5Txv47YP64RR3B9YL"
	writeMeta(t, proj, schema.SessionMeta{
		ID:        lateID,
		Name:      "Late Saved Cheap Model",
		UpdatedAt: time.Now(),
	})

	idx.ftsMu.Lock()
	defer idx.ftsMu.Unlock()

	matched := matchIDsWithin(t, idx, []string{lateID}, "cheap")
	if !matched[lateID] {
		t.Fatalf("MatchIDs did not include the session saved after the scan: %v", matched)
	}
}

// TestRebuildResidentDefersTheMirrorToALaterRebuild pins the startup split: the
// resident rows are searchable the moment the scan lands, and neither the scan
// nor a read that follows it writes the mirror. The next publishing rebuild
// does, and search answers from it once it has.
func TestRebuildResidentDefersTheMirrorToALaterRebuild(t *testing.T) {
	idx, dbPath := oneSearchableSession(t)
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}

	ids := searchWithin(t, idx, "cheap model")
	if len(ids) != 1 || ids[0] != "02wMz5Txv47YP64RR3B9YJ" {
		t.Fatalf("Search cheap model from the resident rows: got %v", ids)
	}
	if n := mirrorRowCount(t, dbPath); n != 0 {
		t.Fatalf("startup rebuild wrote %d mirror rows; that write belongs to a later rebuild", n)
	}

	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if n := mirrorRowCount(t, dbPath); n != 1 {
		t.Fatalf("the publishing rebuild mirrored %d rows, want 1", n)
	}
	idx.mu.RLock()
	current := idx.ftsCurrentLocked()
	idx.mu.RUnlock()
	if !current {
		t.Fatal("the mirror is not current after Rebuild, so search would not read it")
	}
	ids = searchWithin(t, idx, "cheap model")
	if len(ids) != 1 || ids[0] != "02wMz5Txv47YP64RR3B9YJ" {
		t.Fatalf("Search cheap model from the published mirror: got %v", ids)
	}
}

// TestRebuildContextCancelsTheMirrorWrite pins the shutdown path: a rebuild
// whose lifetime ends reports that and leaves the mirror it started with alone,
// so a stop never waits for a whole-mirror write with the lock held.
func TestRebuildContextCancelsTheMirrorWrite(t *testing.T) {
	root, proj := searchableRoot(t)
	dbPath := filepath.Join(root, ".evener", "index.db")
	baseline := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath))
	if _, err := baseline.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	// Two sessions that appear after the baseline: an uncanceled rebuild would
	// mirror them as further rows.
	for i, id := range []string{"02wMz5Txv47YP64RR3B9YM", "02wMz5Txv47YP64RR3B9YN"} {
		writeMeta(t, proj, schema.SessionMeta{
			ID:        id,
			Name:      "Saved after the baseline " + id,
			UpdatedAt: time.Now().Add(time.Duration(i) * time.Second),
		})
	}
	// A fresh index has no published baseline, so this rebuild is the whole
	// rewrite a hub runs at startup.
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath))

	// End the write after its first row has landed inside the transaction: the
	// next row boundary is where a writer notices its lifetime is over.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pastAfterFTSRow = cancel
	t.Cleanup(func() { pastAfterFTSRow = nil })

	if _, err := idx.RebuildContext(ctx); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if n := mirrorRowCount(t, dbPath); n != 1 {
		t.Fatalf("canceled rebuild left %d mirror rows, want the 1 row it started with", n)
	}
	ids := searchWithin(t, idx, "cheap model")
	if len(ids) != 1 || ids[0] != "02wMz5Txv47YP64RR3B9YJ" {
		t.Fatalf("Search cheap model after a canceled rebuild: got %v", ids)
	}
	// The same rebuild with a live lifetime publishes every session it found.
	pastAfterFTSRow = nil
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if n := mirrorRowCount(t, dbPath); n != 3 {
		t.Fatalf("uncanceled rebuild left %d mirror rows, want 3", n)
	}
}

// TestCanceledMirrorWriteLeavesNoConnection pins what a hub's shutdown relies
// on: a mirror write whose lifetime ends returns with its connection closed, so
// no write-ahead log is left behind it.
func TestCanceledMirrorWriteLeavesNoConnection(t *testing.T) {
	idx, dbPath := oneSearchableSession(t)
	initLockedDriver()
	synctest.Test(t, func(t *testing.T) {
		var db *sql.DB
		idx.openDB = func(_, dataSourceName string) (_ *sql.DB, err error) {
			db, err = sql.Open(lockedDriverName, dataSourceName)
			return db, err
		}
		var began atomic.Bool
		letGo := make(chan struct{})
		lockedTxRollback = func() {
			began.Store(true)
			<-letGo
		}
		defer func() { lockedTxRollback = nil }()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var early bool
		err := idx.writeFTSTx(ctx, func(*sql.Tx) error {
			cancel()
			// A rollback that the end of ctx starts by itself is held from here
			// until the write has returned. The write's own rollback is not.
			synctest.Wait()
			if early = began.Load(); !early {
				close(letGo)
			}
			return ctx.Err()
		})
		open := db.Stats().OpenConnections
		_, walErr := os.Stat(dbPath + "-wal")
		if early {
			close(letGo)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("writeFTSTx = %v, want the canceled lifetime", err)
		}
		if open != 0 {
			t.Errorf("%d connections open after the write returned, want none", open)
		}
		if !errors.Is(walErr, fs.ErrNotExist) {
			t.Errorf("stat write-ahead log after the write returned: %v, want no such file", walErr)
		}
	})
}

// TestSearchInThePublishGapLeavesTheMirrorToTheWriter pins the gap between a
// publishing rebuild's swap and its write: a read landing there must answer
// from the resident rows and leave the write to the publisher, because running
// the whole-mirror rewrite on the read path is the stall startup avoids.
func TestSearchInThePublishGapLeavesTheMirrorToTheWriter(t *testing.T) {
	idx, dbPath := oneSearchableSession(t)
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}
	var rowsInGap int
	var answered bool
	fired := false
	pastBeforePublishFTS = func() {
		if fired {
			return
		}
		fired = true
		ids := searchWithin(t, idx, "cheap model")
		answered = len(ids) == 1 && ids[0] == "02wMz5Txv47YP64RR3B9YJ"
		rowsInGap = mirrorRowCount(t, dbPath)
	}
	t.Cleanup(func() { pastBeforePublishFTS = nil })

	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if !answered {
		t.Fatal("a search in the gap before the writer took its lock did not answer from the resident rows")
	}
	if rowsInGap != 0 {
		t.Fatalf("a search in the gap wrote %d mirror rows; the publisher owns that write", rowsInGap)
	}
	if !idx.SearchMirrorCurrent() {
		t.Fatal("the rebuild did not publish the mirror")
	}
}

// TestSupersededPublisherKeepsTheMirrorOwed pins that a publish which writes
// nothing, because a newer mutation superseded its snapshot, leaves the mirror
// owed. A fresh index has no committed baseline, so the next read must answer
// from the resident rows and leave the whole-mirror write to the publisher
// rather than running it itself.
func TestSupersededPublisherKeepsTheMirrorOwed(t *testing.T) {
	idx, dbPath := oneSearchableSession(t)
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}
	fired := false
	pastBeforePublishFTS = func() {
		if fired {
			return
		}
		fired = true
		idx.UpdateMeta("02wMz5Txv47YP64RR3B9YJ", schema.SessionMeta{
			ID:        "02wMz5Txv47YP64RR3B9YJ",
			Name:      "Superseded",
			UpdatedAt: time.Now(),
		})
	}
	t.Cleanup(func() { pastBeforePublishFTS = nil })

	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if idx.SearchMirrorCurrent() {
		t.Fatal("the superseded publish reported a mirror it never wrote as current")
	}
	searchWithin(t, idx, "Superseded")
	if n := mirrorRowCount(t, dbPath); n != 0 {
		t.Fatalf("a search wrote %d mirror rows for an index whose first write is still owed", n)
	}
}

// TestCancelingAfterTheLastInsertRollsBackTheDelta pins the end of a write: the
// transaction takes the caller's lifetime, so ending it after the final row has
// landed and before the commit rolls the whole delta back instead of leaving a
// mirror that holds neither snapshot.
func TestCancelingAfterTheLastInsertRollsBackTheDelta(t *testing.T) {
	root, proj := searchableRoot(t)
	dbPath := filepath.Join(root, ".evener", "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	const lateID = "02wMz5Txv47YP64RR3B9YP"
	writeMeta(t, proj, schema.SessionMeta{
		ID:             lateID,
		Name:           "Late Saved",
		OriginalPrompt: "late saved prompt",
		UpdatedAt:      time.Now(),
	})
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}
	all, gen := idx.installedSnapshot()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inserted := 0
	pastAfterFTSRow = func() {
		inserted++
		cancel()
	}
	t.Cleanup(func() { pastAfterFTSRow = nil })

	if err := idx.publishFTS(ctx, all, nil, gen); err == nil {
		t.Fatal("a delta whose lifetime ended before its commit reported success")
	}
	if inserted != 1 {
		t.Fatalf("the delta inserted %d rows, want the 1 session the baseline lacked", inserted)
	}
	if n := mirrorRowCount(t, dbPath); n != 1 {
		t.Fatalf("canceled delta left %d mirror rows, want the 1 row the baseline wrote", n)
	}
}

// TestCancelingADeleteOnlyDeltaRollsBack pins the write that has no insert to
// stop at: a delta that only deletes rows must still take the caller's
// lifetime, or a hub stopping mid-write commits a mirror it never finished.
func TestCancelingADeleteOnlyDeltaRollsBack(t *testing.T) {
	root, proj := searchableRoot(t)
	const removedID = "02wMz5Txv47YP64RR3B9YQ"
	writeMeta(t, proj, schema.SessionMeta{
		ID:             removedID,
		Name:           "Removed Later",
		OriginalPrompt: "removed later prompt",
		UpdatedAt:      time.Now(),
	})
	dbPath := filepath.Join(root, ".evener", "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if n := mirrorRowCount(t, dbPath); n != 2 {
		t.Fatalf("baseline holds %d mirror rows, want 2", n)
	}
	if err := os.Remove(schema.SessionMetaPath(proj, removedID)); err != nil {
		t.Fatalf("remove the session to delete from the mirror: %v", err)
	}
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}
	all, gen := idx.installedSnapshot()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	open := idx.openDB
	idx.openDB = func(driver, dsn string) (*sql.DB, error) {
		idx.openDB = open
		cancel()
		return open(driver, dsn)
	}
	t.Cleanup(func() { idx.openDB = open })

	if err := idx.publishFTS(ctx, all, nil, gen); err == nil {
		t.Fatal("a delete-only delta whose lifetime ended before its commit reported success")
	}
	if n := mirrorRowCount(t, dbPath); n != 2 {
		t.Fatalf("canceled delete-only delta left %d mirror rows, want the 2 the baseline wrote", n)
	}
}

// TestMutationDuringWarmupDoesNotWaitForTheMirror pins that a mutation on the
// startup path installs its row and answers instead of queueing behind the
// mirror write startup already owes: that write mirrors the rows this mutation
// installs, and a request waiting for it would outlast its own deadline.
func TestMutationDuringWarmupDoesNotWaitForTheMirror(t *testing.T) {
	idx, _ := oneSearchableSession(t)
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}

	idx.ftsMu.Lock()
	held := true
	t.Cleanup(func() {
		if held {
			idx.ftsMu.Unlock()
		}
	})

	meta := schema.SessionMeta{
		ID:        "02wMz5Txv47YP64RR3B9YJ",
		Name:      "Renamed While The Mirror Is Owed",
		UpdatedAt: time.Now().UTC(),
	}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		idx.UpdateMeta(meta.ID, meta)
	}()
	select {
	case <-returned:
	case <-time.After(searchTimeout):
		t.Fatal("a mutation waited for the startup mirror write: the request queued behind the whole-mirror rewrite")
	}
	idx.ftsMu.Unlock()
	held = false

	entry, ok := idx.Lookup(meta.ID)
	if !ok {
		t.Fatal("the mutation did not install its row")
	}
	if entry.Row().Name != meta.Name {
		t.Fatalf("the mutation installed name %q, want %q", entry.Row().Name, meta.Name)
	}
	if ids := searchWithin(t, idx, "Mirror Is Owed"); len(ids) != 1 || ids[0] != meta.ID {
		t.Fatalf("search during warmup returned %v, want the renamed session", ids)
	}
}

// TestRequestRebuildDuringWarmupDoesNotWaitForTheMirror pins that a rebuild a
// request triggers while startup's mirror write is owed installs its rows and
// answers, and that the publishing rebuild the sweep runs still settles the
// debt once the writer is free.
func TestRequestRebuildDuringWarmupDoesNotWaitForTheMirror(t *testing.T) {
	idx, dbPath := oneSearchableSession(t)
	if _, err := idx.RebuildResident(); err != nil {
		t.Fatalf("RebuildResident: %v", err)
	}

	idx.ftsMu.Lock()
	held := true
	t.Cleanup(func() {
		if held {
			idx.ftsMu.Unlock()
		}
	})

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, _ = idx.Rebuild()
	}()
	select {
	case <-returned:
	case <-time.After(searchTimeout):
		t.Fatal("a request-side rebuild waited for the startup mirror write: the request queued behind the whole-mirror rewrite")
	}
	idx.ftsMu.Unlock()
	held = false

	if n := mirrorRowCount(t, dbPath); n != 0 {
		t.Fatalf("a request-side rebuild wrote %d mirror rows while startup's write was owed, want 0", n)
	}
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("RebuildContext: %v", err)
	}
	if !idx.SearchMirrorCurrent() {
		t.Fatal("the publishing rebuild did not settle the owed mirror write")
	}
	if n := mirrorRowCount(t, dbPath); n != 1 {
		t.Fatalf("the publishing rebuild mirrored %d rows, want 1", n)
	}
}
