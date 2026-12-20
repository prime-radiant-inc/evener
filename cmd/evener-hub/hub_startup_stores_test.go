package hub

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func newStoreRuntime(durable string) *hubRuntime {
	root := filepath.Dir(durable)
	r := &hubRuntime{
		cfg: Config{
			RunDir:      filepath.Join(root, "run"),
			StateGlob:   filepath.Join(root, "states", "*"),
			PastIndexDB: durable,
		},
		hubStateRoot: filepath.Join(root, "hub"),
		stderr:       io.Discard,
		deps: mainDeps{
			newToken:      func() (string, error) { return "hub-token", nil },
			loadAuthToken: func(string) (string, error) { return "auth-token", nil },
		},
	}
	r.cfg.HubStateRoot = r.hubStateRoot
	return r
}

// The session-search writer must not share a database with the archive store:
// a full FTS rebuild holds an immediate write transaction for longer than the
// archive's busy timeout.
func TestOpenStoresIsolatesSessionSearchMirror(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// The durable file sits at the name a path-derived directory would reserve.
	durable := filepath.Join(root, "session-search")
	if err := os.WriteFile(durable, nil, 0o600); err != nil {
		t.Fatalf("create durable index: %v", err)
	}
	if err := os.Chmod(durable, 0o644); err != nil {
		t.Fatal(err)
	}
	mirror := durable + ".session-search.db"
	r := newStoreRuntime(durable)
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)

	info, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("existing durable index mode = %#o, want 0600", mode)
	}
	if sqliteHasTable(t, durable, "past_sessions_fts") {
		t.Fatalf("durable index %q contains a session-search FTS table", durable)
	}
	searchDB := sessionSearchDBPath(r.pastIndexDB)
	if searchDB != mirror {
		t.Fatalf("resolved session-search path = %q, want %q", searchDB, mirror)
	}
	if sqliteHasTable(t, searchDB, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q was written before the startup publish", searchDB)
	}
	if _, err := r.past.RebuildContext(context.Background()); err != nil {
		t.Fatalf("publish session-search mirror: %v", err)
	}
	if !sqliteHasTable(t, searchDB, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q has no FTS table after publish", searchDB)
	}

	holder, err := sql.Open("sqlite", "file:"+searchDB+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open session-search lock holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	tx, err := holder.Begin()
	if err != nil {
		t.Fatalf("begin session-search writer transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.Exec(`UPDATE past_sessions_fts_state SET seq = seq + 1`); err != nil {
		t.Fatalf("hold session-search write lock: %v", err)
	}

	key := hubcore.ArchiveKey{Kind: "session", ID: "during-rebuild"}
	if err := r.archive.Set("", key.Kind, key.ID, true, time.Unix(1, 0)); err != nil {
		t.Fatalf("archive Set while session search held %q: %v", searchDB, err)
	}
	web, closeWeb := r.buildWeb(nil, "test-host")
	t.Cleanup(closeWeb)
	overview := settingsHubOverview(web.cfg)
	if overview == nil || overview.PastIndex == nil ||
		overview.PastIndex.Path != tildeHome(mirror) || overview.PastIndex.Size == "" {
		t.Fatalf("settings past index = %+v, want path %q with a size", overview, tildeHome(mirror))
	}
	decisions, err := r.archive.Decisions()
	if err != nil {
		t.Fatalf("archive Decisions while session search held %q: %v", searchDB, err)
	}
	if !decisions[key] {
		t.Fatalf("archive decision %+v = false, want true", key)
	}
}

// Pad an unindexed field so the fixture occupies many pages without spending
// time tokenizing a huge prompt.
const legacySessionSearchFixture = `
CREATE VIRTUAL TABLE IF NOT EXISTS past_sessions_fts USING fts5(
id,
name,
original_prompt,
working_dir,
state_dir UNINDEXED,
sort_rank UNINDEXED,
tokenize='trigram remove_diacritics 1'
);
INSERT INTO past_sessions_fts(original_prompt, state_dir) VALUES ('obsolete', zeroblob(524288));
CREATE TABLE IF NOT EXISTS past_sessions_fts_state(
owner INTEGER NOT NULL,
seq INTEGER NOT NULL
);
INSERT INTO past_sessions_fts_state VALUES (7, 1);`

func TestOpenStoresReclaimsLegacySessionSearch(t *testing.T) {
	t.Parallel()
	durable := filepath.Join(t.TempDir(), "index.db")
	db, err := sql.Open("sqlite", durable)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), legacySessionSearchFixture); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	r := newStoreRuntime(durable)
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatal(err)
	}
	// Reclamation drops the legacy tables from the durable index; the sibling
	// mirror's tables exist once the deferred publish writes them.
	if _, err := r.past.RebuildContext(context.Background()); err != nil {
		t.Fatalf("publish session-search mirror: %v", err)
	}
	closeStores()
	after, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("durable index: %d -> %d bytes", before.Size(), after.Size())
	if after.Size() >= before.Size()/2 {
		t.Error("legacy pages not reclaimed")
	}
	for _, table := range []string{"past_sessions_fts", "past_sessions_fts_state"} {
		if sqliteHasTable(t, durable, table) {
			t.Errorf("durable index still contains %s", table)
		}
		if !sqliteHasTable(t, sessionSearchDBPath(durable), table) {
			t.Errorf("sibling mirror missing %s", table)
		}
	}
}

func TestOpenStoresResumesLegacySessionSearchCleanup(t *testing.T) {
	t.Parallel()
	durable := filepath.Join(t.TempDir(), "index.db")
	id, err := hubcore.NewHubIdentityStore(durable).HubID()
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", durable)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// A previous process exited between the committed DROP and VACUUM.
	if _, err := db.ExecContext(t.Context(), legacySessionSearchFixture+`DROP TABLE past_sessions_fts`); err != nil {
		t.Fatal(err)
	}
	start := func(wantWarning bool) {
		t.Helper()
		r := newStoreRuntime(durable)
		var logs bytes.Buffer
		r.stderr = &logs
		closeStores, err := r.openStores()
		if err != nil {
			t.Fatal(err)
		}
		closeStores()
		if r.sessionToolsHubID != id || (logs.Len() > 0) != wantWarning {
			t.Fatalf("hub ID = %q, want %q; want warning = %t, logs = %q", r.sessionToolsHubID, id, wantWarning, logs.String())
		}
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `UPDATE past_sessions_fts_state SET seq = 2`); err != nil {
		t.Fatal(err)
	}
	start(true)
	if !sqliteHasTable(t, durable, "past_sessions_fts_state") {
		t.Fatal("busy cleanup lost its retry signal")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	start(false)
	if sqliteHasTable(t, durable, "past_sessions_fts_state") {
		t.Fatal("cleanup did not finish after the writer released the index")
	}
	var free, version, next int
	if err := db.QueryRowContext(t.Context(), `SELECT freelist_count, data_version FROM pragma_freelist_count, pragma_data_version`).Scan(&free, &version); err != nil {
		t.Fatal(err)
	}
	if free > 1 { // the final DROP may free the marker's own page
		t.Fatalf("retry left %d free pages", free)
	}
	start(false)
	if err := db.QueryRowContext(t.Context(), `PRAGMA data_version`).Scan(&next); err != nil || next != version {
		t.Fatalf("clean restart wrote the durable index: data_version %d -> %d, err = %v", version, next, err)
	}
}

func sqliteHasTable(t *testing.T, dbPath, table string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatalf("read tables from %s: %v", dbPath, err)
	}
	return count > 0
}
